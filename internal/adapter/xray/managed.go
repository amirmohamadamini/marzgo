package xray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	"marzgo/internal/domain"
	"marzgo/internal/gen/panelpb"
	"marzgo/internal/gen/xraypb"
	"marzgo/internal/service/discovery"
)

// Managed owns one Xray process and its panel-editable source file. The panel
// serializes membership operations with Restart and replays its desired users.
type Managed struct {
	*Client
	mu                    sync.Mutex
	binary, path, address string
	source, observed      string
	generation            generation
	version, realityFlow  string
	blockedPort           uint16
	process               *exec.Cmd
	done                  <-chan struct{}
	logs                  processLogs
	closed                bool
	retained              []map[uint32]uint64
}

// StartManaged tests and launches the saved source with a private control API.
func StartManaged(ctx context.Context, binary, configPath, address, algorithm, version string) (*Managed, error) {
	m, err := PrepareManaged(ctx, binary, configPath, address, algorithm, version, "xtls-rprx-vision", 0)
	if err != nil {
		return nil, err
	}
	if err := m.Start(ctx); err != nil {
		_ = m.Close()
		return nil, err
	}
	return m, nil
}

// PrepareManaged reads and tests the source without starting an Xray server.
// The caller must close the result, including after a preflight-only check.
// A nonzero blockedPort is unreachable through the proxy in every generation.
func PrepareManaged(ctx context.Context, binary, configPath, address, algorithm, version, realityFlow string, blockedPort uint16) (*Managed, error) {
	path, err := filepath.EvalSymlinks(configPath)
	if err != nil {
		return nil, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	source, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	binary, err = exec.LookPath(binary)
	if err != nil {
		return nil, err
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return nil, err
	}
	m := &Managed{binary: binary, path: path, address: address, version: version, realityFlow: realityFlow, blockedPort: blockedPort, source: string(source), observed: string(source)}
	m.generation, err = m.prepare(ctx, m.source)
	if err != nil {
		return nil, err
	}
	m.Client, err = New("unix://"+address, algorithm, m.generation.profiles)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// Start launches the tested source and waits for management API readiness.
func (m *Managed) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.process != nil {
		return errors.New("Xray start requires an open, unstarted core")
	}
	return m.launch(ctx, m.generation.runtime)
}

// Exited closes when the observed generation exits, including during replacement.
func (m *Managed) Exited() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.done
}

func (m *Managed) Inventory() *panelpb.Backend {
	m.mu.Lock()
	defer m.mu.Unlock()
	return proto.CloneOf(m.generation.inventory)
}

func (m *Managed) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running()
}

func (m *Managed) running() bool {
	if m.process == nil {
		return false
	}
	select {
	case <-m.done:
		return false
	default:
		return true
	}
}

// ReadConfig returns the editable file, including external edits that have not
// been reloaded yet. Discovery continues to describe the committed generation.
func (m *Managed) ReadConfig() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := os.ReadFile(m.path)
	if err != nil {
		return "", err
	}
	m.observed = string(data)
	return m.observed, nil
}

func (m *Managed) Config() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.source
}

type generation struct {
	certFiles map[string]tlsFileState
	runtime   []byte
	inventory *panelpb.Backend
	profiles  map[string]domain.AccountProfile
}

// Each generation keeps both its process input and the derived panel metadata.
func (m *Managed) prepare(ctx context.Context, source string) (generation, error) {
	fields, err := discovery.DecodeSource([]byte(source))
	if err != nil {
		return generation{}, err
	}
	inventory, profiles, err := discovery.Xray(fields, m.version, m.realityFlow)
	if err != nil {
		return generation{}, err
	}
	if err := validateProfiles(profiles); err != nil {
		return generation{}, err
	}
	if err := configureRuntime(fields, m.address, m.blockedPort); err != nil {
		return generation{}, err
	}
	certFiles := make(map[string]tlsFileState)
	if err := snapshotTLS(fields, profiles, certFiles); err != nil {
		return generation{}, err
	}
	cfg, err := json.Marshal(fields)
	if err != nil {
		return generation{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.binary, "run", "-test", "-config", "stdin:")
	cmd.Stdin = bytes.NewReader(cfg)
	if err := cmd.Run(); err != nil {
		return generation{}, fmt.Errorf("Xray config test: %w", err)
	}
	return generation{runtime: cfg, inventory: inventory, profiles: profiles, certFiles: certFiles}, nil
}

func (m *Managed) launch(ctx context.Context, cfg []byte) error {
	// A killed child can leave a stale socket. This private directory
	// belongs to this supervisor, and the previous child has exited.
	if err := os.Remove(m.address); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cmd := exec.Command(m.binary, "run", "-config", "stdin:")
	cmd.Stdin = bytes.NewReader(cfg)
	// The previous child's pipes are drained, so every later line is this one's.
	previous := m.logs.count()
	done, err := m.logs.startManaged(cmd)
	if err != nil {
		return err
	}
	m.process, m.done = cmd, done

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	for {
		m.conn.ResetConnectBackoff()
		check, cancelCheck := context.WithTimeout(ctx, 150*time.Millisecond)
		err := m.conn.Invoke(check, queryStats, &xraypb.QueryStatsRequest{Pattern: "marzgo-readiness"}, &xraypb.QueryStatsResponse{})
		cancelCheck()
		if err == nil && m.running() {
			return nil
		}
		select {
		case <-done:
			// The reason is only in Xray's output. Keep it in the node log:
			// the returned error can reach the panel.
			for _, line := range m.logs.last(20, previous) {
				slog.Error("Xray output before startup exit", "line", line)
			}
			return fmt.Errorf("Xray exited before API readiness (%v)", cmd.ProcessState)
		case <-ctx.Done():
			return fmt.Errorf("Xray API readiness: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func (m *Managed) stop() {
	if m.running() {
		_ = m.process.Process.Signal(syscall.SIGTERM)
		select {
		case <-m.done:
		case <-time.After(2 * time.Second):
			_ = m.process.Process.Kill()
			<-m.done
		}
	}
	m.process = nil
}

// Restart calls replay after each fresh launch. The callback may use Add and
// Remove and must replace the reconciler's view of installed memberships.
func (m *Managed) Restart(ctx context.Context, config string, replay func([]string) error) error {
	return m.restart(ctx, config, replay, false)
}

// Recover first tries the saved source. A failed preflight leaves the last
// tested runtime available, including its snapshotted TLS credentials.
func (m *Managed) Recover(ctx context.Context, replay func([]string) error) error {
	return m.restart(ctx, "", replay, true)
}

func (m *Managed) restart(ctx context.Context, config string, replay func([]string) error, recovery bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || replay == nil {
		return errors.New("restart requires an open managed core and a replay callback")
	}
	saved, err := os.ReadFile(m.path)
	if recovery && m.running() {
		return nil
	}
	var next generation
	if err == nil {
		if config == "" {
			config = string(saved)
		} else if string(saved) != m.source && string(saved) != m.observed {
			return errors.New("Xray source changed on disk; fetch it before saving an edit")
		}
		next, err = m.prepare(ctx, config)
	}
	if err != nil {
		if !recovery || ctx.Err() != nil {
			return err
		}
		slog.Warn("Xray recovery preflight failed, restoring previous generation", "error", err)
		m.stop()
		return m.restore(ctx, replay)
	}
	var staged string
	var mode os.FileMode
	if !bytes.Equal(saved, []byte(config)) {
		info, err := os.Stat(m.path)
		if err != nil {
			return err
		}
		mode = info.Mode().Perm()
		staged, err = stageSource(m.path, config)
		if err != nil {
			return err
		}
		defer os.Remove(staged)
	}
	return m.replace(ctx, next, replay, func() error {
		current, err := os.ReadFile(m.path)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, saved) {
			return errors.New("Xray source changed on disk during restart")
		}
		if staged != "" {
			if err := os.Chmod(staged, mode); err != nil {
				return err
			}
			if err := os.Rename(staged, m.path); err != nil {
				if errors.Is(err, syscall.EBUSY) {
					return fmt.Errorf("cannot replace mounted Xray config file (EBUSY); mount its parent directory instead: %w", err)
				}
				return err
			}
		}
		m.source, m.observed = config, config
		return nil
	})
}

// ReloadCertificates prepares the active source with the current PEM files.
// A pending external config edit remains available for the panel to fetch.
func (m *Managed) ReloadCertificates(ctx context.Context, replay func([]string) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || replay == nil {
		return errors.New("certificate reload requires an open managed core and a replay callback")
	}
	if !m.running() {
		return nil
	}
	next, err := m.prepare(ctx, m.source)
	if err != nil {
		return err
	}
	return m.replace(ctx, next, replay, nil)
}

// replace runs under m.mu. A panel config edit must also commit its source
// before the new runtime becomes the rollback generation.
func (m *Managed) replace(ctx context.Context, next generation, replay func([]string) error, commitSource func() error) error {
	if m.running() {
		if err := m.drain(ctx); err != nil {
			slog.Warn("failed to collect usage before Xray restart", "error", err)
		}
	}
	m.stop()
	err := m.launch(ctx, next.runtime)
	launched := err == nil
	if launched {
		m.profiles = next.profiles
		err = replay(slices.Collect(maps.Keys(next.profiles)))
	}
	if err == nil && !m.running() {
		err = errors.New("Xray exited during user replay")
	}
	if err == nil && commitSource != nil {
		err = commitSource()
	}
	if err == nil {
		m.generation = next
		return nil
	}

	// A partial replay or failed save still requires a fresh old generation.
	if launched && m.running() {
		if drainErr := m.drain(ctx); drainErr != nil {
			slog.Warn("failed to collect usage during Xray rollback", "error", drainErr)
		}
	}
	m.stop()
	if restoreErr := m.restore(ctx, replay); restoreErr != nil {
		return errors.Join(err, fmt.Errorf("restore previous Xray: %w", restoreErr))
	}
	return err
}

func (m *Managed) restore(ctx context.Context, replay func([]string) error) error {
	m.profiles = m.generation.profiles
	if err := ctx.Err(); err != nil {
		return err
	}
	restoreErr := m.launch(ctx, m.generation.runtime)
	if restoreErr == nil {
		restoreErr = replay(slices.Collect(maps.Keys(m.profiles)))
	}
	if restoreErr == nil && !m.running() {
		restoreErr = errors.New("restored Xray exited during replay")
	}
	if restoreErr != nil {
		m.stop()
	}
	return restoreErr
}

func stageSource(path, source string) (string, error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".marzgo-config-*")
	if err != nil {
		return "", err
	}
	_, err = file.WriteString(source)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func (m *Managed) drain(ctx context.Context) error {
	batch, err := m.Client.Usage(ctx)
	if err != nil {
		return err
	}
	maps.DeleteFunc(batch, func(_ uint32, n uint64) bool { return n == 0 })
	// Keep separate batches only if a user would overflow the wire total.
	if len(m.retained) > 0 {
		last := m.retained[len(m.retained)-1]
		for id, n := range batch {
			if n <= math.MaxUint64-last[id] {
				last[id] += n
				delete(batch, id)
			}
		}
	}
	if len(batch) > 0 {
		m.retained = append(m.retained, batch)
	}
	return nil
}

func (m *Managed) Usage(ctx context.Context) (map[uint32]uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.retained) > 0 {
		batch := m.retained[0]
		m.retained[0] = nil
		m.retained = m.retained[1:]
		return batch, nil
	}
	return m.Client.Usage(ctx)
}

func (m *Managed) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	m.stop()
	m.logs.close()
	return m.Client.Close()
}
