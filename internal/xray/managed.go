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
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"syscall"
	"time"

	"marzgo/internal/xray/wire"
)

// Managed owns one Xray process and its panel-editable source file. The panel
// serializes membership operations with Restart and replays its desired users.
type Managed struct {
	*Client
	mu                    sync.Mutex
	binary, path, address string
	source                string
	runtime               []byte
	process               *exec.Cmd
	done                  <-chan struct{}
	logs                  processLogs
	closed                bool
	retained              []map[uint32]uint64
}

// StartManaged tests and launches the saved source with a private control API.
func StartManaged(ctx context.Context, binary, configPath, address, algorithm string, flows map[string]string) (*Managed, error) {
	m, err := PrepareManaged(ctx, binary, configPath, address, algorithm, flows)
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
func PrepareManaged(ctx context.Context, binary, configPath, address, algorithm string, flows map[string]string) (*Managed, error) {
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
	client, err := New(address, algorithm, flows)
	if err != nil {
		return nil, err
	}
	m := &Managed{Client: client, binary: binary, path: path, address: address, source: string(source)}
	m.runtime, err = m.prepare(ctx, m.source)
	if err != nil {
		_ = m.Close()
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
	return m.launch(ctx, m.runtime)
}

// Wait returns when the core closes or its child exits outside a successful
// replacement. Restart holds mu across shutdown, launch, replay and rollback.
func (m *Managed) Wait() {
	for {
		m.mu.Lock()
		running, done := m.running(), m.done
		m.mu.Unlock()
		if !running {
			return
		}
		<-done
	}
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

func (m *Managed) Config() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.source
}

// Compare the effective source settings before loading certificate files. A
// valid same-path rotation only changes the private runtime PEM for this launch.
func (m *Managed) prepare(ctx context.Context, source string) ([]byte, error) {
	fields, err := runtimeConfig([]byte(source), m.address)
	if err != nil {
		return nil, err
	}
	if m.runtime != nil {
		old, err := runtimeConfig([]byte(m.source), m.address)
		if err != nil {
			return nil, err
		}
		for _, key := range []string{"inbounds", "api", "stats", "policy"} {
			if !reflect.DeepEqual(fields[key], old[key]) {
				return nil, fmt.Errorf("changing Xray %s is unsupported", key)
			}
		}
	} else {
		raw, err := json.Marshal(fields["inbounds"])
		if err != nil {
			return nil, err
		}
		if err := validateInventory(raw, m.flows); err != nil {
			return nil, err
		}
	}
	if err := snapshotTLS(fields); err != nil {
		return nil, err
	}
	cfg, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.binary, "run", "-test", "-config", "stdin:")
	cmd.Stdin, cmd.Dir = bytes.NewReader(cfg), filepath.Dir(m.path)
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("Xray config test: %w", err)
	}
	return cfg, nil
}

func validateInventory(raw json.RawMessage, flows map[string]string) error {
	var list []struct {
		Tag, Protocol string
		Settings      struct{ Clients, Users []json.RawMessage }
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("Xray inbounds: %w", err)
	}
	if len(list) == 0 || len(list) != len(flows) {
		return errors.New("Xray inbounds differ from the managed VLESS inventory")
	}
	seen := make(map[string]bool, len(list))
	for _, in := range list {
		_, ok := flows[in.Tag]
		if !ok || in.Tag == "" || seen[in.Tag] || in.Protocol != "vless" || len(in.Settings.Clients)+len(in.Settings.Users) > 0 {
			return errors.New("managed Xray requires unique VLESS inbounds with empty client lists matching its inventory")
		}
		seen[in.Tag] = true
	}
	return nil
}

func (m *Managed) launch(ctx context.Context, cfg []byte) error {
	// Prevent a ready response from an already running, separately owned core.
	listener, err := net.Listen("tcp", m.address)
	if err != nil {
		return fmt.Errorf("reserve Xray management address: %w", err)
	}
	if err := listener.Close(); err != nil {
		return err
	}
	cmd := exec.Command(m.binary, "run", "-config", "stdin:")
	cmd.Stdin, cmd.Dir = bytes.NewReader(cfg), filepath.Dir(m.path)
	done, err := m.logs.start(cmd)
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
		err := m.conn.Invoke(check, queryStats, &wire.QueryStatsRequest{Pattern: "marzgo-readiness"}, &wire.QueryStatsResponse{})
		cancelCheck()
		if err == nil && m.running() {
			return nil
		}
		select {
		case <-done:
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
func (m *Managed) Restart(ctx context.Context, config string, replay func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || replay == nil {
		return errors.New("restart requires an open managed core and a replay callback")
	}
	saved, err := os.ReadFile(m.path)
	if err != nil {
		return err
	}
	if config == "" {
		config = string(saved)
	} else if !bytes.Equal(saved, []byte(m.source)) {
		return errors.New("Xray source changed on disk; reload it before saving an edit")
	}
	next, err := m.prepare(ctx, config)
	if err != nil {
		return err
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
	if m.running() {
		if err := m.drain(ctx); err != nil {
			return fmt.Errorf("drain Xray before restart: %w", err)
		}
	}
	m.stop()
	err = m.launch(ctx, next)
	launched := err == nil
	if launched {
		err = replay()
	}
	if err == nil && !m.running() {
		err = errors.New("Xray exited during user replay")
	}
	if err == nil {
		current, readErr := os.ReadFile(m.path)
		if readErr != nil {
			err = readErr
		} else if !bytes.Equal(current, saved) {
			err = errors.New("Xray source changed on disk during restart")
		}
	}
	if err == nil && staged != "" {
		if err = os.Chmod(staged, mode); err == nil {
			err = os.Rename(staged, m.path)
		}
	}
	if err == nil {
		m.source, m.runtime = config, next
		return nil
	}

	// A partial replay or failed save still requires a fresh old generation.
	rollback := context.WithoutCancel(ctx)
	if launched && m.running() {
		if drainErr := m.drain(rollback); drainErr != nil {
			slog.Warn("failed to collect usage during Xray rollback", "error", drainErr)
		}
	}
	m.stop()
	restoreErr := m.launch(rollback, m.runtime)
	if restoreErr == nil {
		restoreErr = replay()
	}
	if restoreErr == nil && !m.running() {
		restoreErr = errors.New("restored Xray exited during replay")
	}
	if restoreErr != nil {
		m.stop()
		return errors.Join(err, fmt.Errorf("restore previous Xray: %w", restoreErr))
	}
	return err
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
