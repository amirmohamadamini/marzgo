package xray

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/gen/xraypb"
)

func TestManagedReadiness(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	binary := filepath.Join(dir, "xray")
	// Only the actual run stays alive. It consumes stdin but never serves
	// the API, so readiness must observe the deadline and stop the child.
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ncat >/dev/null\n[ \"$2\" = -test ] && exit 0\ntouch launched\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "core.json")
	if err := os.WriteFile(path, []byte(`{"inbounds":[{"protocol":"vless","tag":"vpn","port":50123,"settings":{"decryption":"none"}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	api := filepath.Join(dir, "api.sock")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if m, err := StartManaged(ctx, binary, path, api, "plain", ""); !errors.Is(err, context.DeadlineExceeded) {
		if m != nil {
			m.Close()
		}
		t.Fatalf("unready process: got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "launched")); err != nil {
		t.Fatal(err)
	}
}

// The reason for a failed start is only in Xray's own output. It belongs in
// the node log and must stay out of the error, which can reach an RPC.
func TestStartupExitLogsXrayOutput(t *testing.T) {
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	dir := t.TempDir()
	binary := filepath.Join(dir, "xray")
	script := `#!/bin/sh
cat >/dev/null
[ "$2" = -test ] && exit 0
exec >&2 # One pipe keeps the lines in order.
seq -f 'line %g.' 30
echo "address already in use"
exit 255
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "core.json")
	if err := os.WriteFile(path, []byte(`{"inbounds":[{"protocol":"vless","tag":"vpn","port":50123,"settings":{"decryption":"none"}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := StartManaged(t.Context(), binary, path, filepath.Join(dir, "api.sock"), "plain", "")
	if err == nil {
		m.Close()
		t.Fatal("started an Xray that exited")
	}
	if !strings.Contains(err.Error(), "exit status 255") || strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("startup error: %v", err)
	}
	logged := output.String()
	if !strings.Contains(logged, "address already in use") {
		t.Fatalf("node log lacks the exit reason: %q", logged)
	}
	if lines := strings.Count(logged, "\n"); lines != 20 || strings.Contains(logged, "line 10.") {
		t.Fatalf("logged %d lines, want the last 20: %q", lines, logged)
	}
}

// The log tail spans process replacements. A failed start must not report
// lines of the process before it, which can be client access logs.
func TestStartupExitLogsOnlyTheFailedProcess(t *testing.T) {
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	dir := t.TempDir()
	binary := filepath.Join(dir, "xray")
	script := `#!/bin/sh
exec >&2
if mkdir "$0.started"; then
	seq -f 'previous process line %g' 120
else
	echo "address already in use"
fi 2>/dev/null
exit 255
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	m := &Managed{binary: binary, address: filepath.Join(dir, "api.sock")}
	var err error
	if m.Client, err = New("unix://"+m.address, "plain", nil); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.launch(t.Context(), nil); err == nil || !strings.Contains(output.String(), "previous process line 120") {
		t.Fatalf("first process: err=%v log=%q", err, output.String())
	}
	output.Reset()
	if err := m.launch(t.Context(), nil); err == nil {
		t.Fatal("started an Xray that exited")
	}
	if logged := output.String(); !strings.Contains(logged, "address already in use") || strings.Contains(logged, "previous process") {
		t.Fatalf("want only the failed process's output: %q", logged)
	}
}

func TestStageSource(t *testing.T) {
	dir := t.TempDir()
	appFile := filepath.Join(dir, "core.json")
	if err := os.WriteFile(appFile, []byte("old"), 0640); err != nil {
		t.Fatal(err)
	}
	stage, err := stageSource(appFile, "new\n")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(stage); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("staging mode: %v %v", info, err)
	}
	for path, want := range map[string]string{appFile: "old", stage: "new\n"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("read %s: got %q, %v", path, got, err)
		}
	}
}

// The integration fixture covers panel saves and real traffic. These fault
// injections exercise failures after launch and before a config is committed.
func TestManagedReplayAndPersistenceRollback(t *testing.T) {
	bin := os.Getenv("XRAY_BIN")
	if bin == "" {
		t.Skip("set XRAY_BIN for process rollback tests")
	}
	listeners := make([]net.Listener, 2)
	for i := range listeners {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners[i] = l
		defer l.Close()
	}
	source := fmt.Sprintf(`{"inbounds":[{"protocol":"vless","tag":"vpn","listen":"127.0.0.1","port":%d,"settings":{"decryption":"none"}}],"outbounds":[{"protocol":"freedom"}]}`, listeners[1].Addr().(*net.TCPAddr).Port)
	path := filepath.Join(t.TempDir(), "core.json")
	if err := os.WriteFile(path, []byte(source), 0640); err != nil {
		t.Fatal(err)
	}
	api := filepath.Join(filepath.Dir(path), "api.sock")
	for _, l := range listeners {
		l.Close()
	}
	m, err := StartManaged(t.Context(), bin, path, api, "plain", "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for _, fault := range []string{"replay", "save"} {
		calls := 0
		err := m.Restart(t.Context(), source+"\n", func([]string) error {
			calls++
			if calls > 1 {
				return nil
			}
			if fault == "replay" {
				return errors.New("injected replay failure")
			}
			files, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".marzgo-config-*"))
			if err != nil || len(files) != 1 {
				t.Fatalf("staged files: %v, %v", files, err)
			}
			return os.Remove(files[0])
		})
		if err == nil || calls != 2 || !m.Running() || m.Config() != source {
			t.Fatalf("%s: err=%v replays=%d running=%v", fault, err, calls, m.Running())
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != source {
			t.Fatalf("%s modified saved source: %q %v", fault, got, err)
		}
	}
	if err := m.process.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-m.done
	if m.Running() {
		t.Fatal("crashed process reported running")
	}
	if err := m.Restart(t.Context(), source+"\n", func([]string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("changed saved permissions: %v %v", info, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != source+"\n" || !m.Running() {
		t.Fatalf("crash recovery: %q %v", got, err)
	}
	active := m.Config()
	if err := os.WriteFile(path, []byte("invalid"), 0640); err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"", source} {
		if err := m.Restart(t.Context(), next, func([]string) error { t.Fatal("replayed on invalid or conflicting source"); return nil }); err == nil || !m.Running() || m.Config() != active {
			t.Fatalf("accepted invalid or conflicting external edit: %v", err)
		}
	}
	if err := m.process.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-m.done
	replayed := false
	if err := m.Recover(t.Context(), func(tags []string) error {
		replayed = len(tags) == 1 && tags[0] == "vpn"
		return nil
	}); err != nil || !replayed || !m.Running() || m.Config() != active {
		t.Fatalf("recover frozen runtime: %v, replayed=%v", err, replayed)
	}
	if disk, err := m.ReadConfig(); err != nil || disk != "invalid" {
		t.Fatalf("editor should see external source: %q, %v", disk, err)
	}
	if err := m.Restart(t.Context(), source, func([]string) error { return nil }); err != nil || m.Config() != source {
		t.Fatalf("failed to repair external edit after fetch: %v", err)
	}
	edited := source + "\n\n"
	if err := os.WriteFile(path, []byte(edited), 0640); err != nil {
		t.Fatal(err)
	}
	replays := 0
	if err := m.Restart(t.Context(), "", func([]string) error { replays++; return nil }); err != nil || replays != 1 || m.Config() != edited {
		t.Fatalf("reload from disk: %v, replays=%d", err, replays)
	}
}

// A shell child consumes each generation while the fake management API
// accepts readiness probes and fails destructive counter reads.
func TestRecoverAfterSourceDisappears(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "core.json")
	source := `{"inbounds":[{"tag":"vpn","protocol":"vless","port":50123,"settings":{"decryption":"none"}}]}`
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "xray")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nif [ \"$2\" = -test ]; then cat >/dev/null; exit 0; fi\ncat >launched.json && exec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	m, err := PrepareManaged(t.Context(), binary, path, filepath.Join(dir, "api.sock"), "plain", "", "", 5566)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// The fake API answers only a child that runs this exact config, so every
	// replacement below must keep the panel port closed to proxy users.
	expectedRuntime := bytes.Clone(m.generation.runtime)
	if !bytes.Contains(expectedRuntime, []byte(`"rules":[{"network":"tcp,udp","outboundTag":"`+blockedTag+`","port":"5566"`)) {
		t.Fatalf("panel port is open to proxy users: %s", expectedRuntime)
	}
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		var req xraypb.QueryStatsRequest
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		if req.GetReset_() {
			return status.Error(codes.Unavailable, "injected traffic read failure")
		}
		runtime, err := os.ReadFile("launched.json")
		if err != nil || !bytes.Equal(runtime, expectedRuntime) {
			return status.Error(codes.Unavailable, "waiting for child to consume tested runtime")
		}
		return stream.SendMsg(&xraypb.QueryStatsResponse{})
	}))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	go server.Serve(l)
	m.Client.Close()
	m.Client, err = New(l.Addr().String(), "plain", m.generation.profiles)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := m.Restart(t.Context(), "", func([]string) error { return nil }); err != nil {
		t.Fatalf("restart with failed usage drain: %v", err)
	}
	if err := m.ReloadCertificates(t.Context(), func([]string) error { return nil }); err != nil {
		t.Fatalf("certificate reload: %v", err)
	}
	source += "\n"
	if err := m.Restart(t.Context(), source, func([]string) error { return nil }); err != nil {
		t.Fatalf("config save: %v", err)
	}
	if saved, err := m.ReadConfig(); err != nil || saved != source {
		t.Fatalf("panel reads back %q, %v; want %q", saved, err, source)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := m.process.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-m.done
	if err := os.Remove("launched.json"); err != nil {
		t.Fatal(err)
	}
	replayed := false
	if err := m.Recover(t.Context(), func(tags []string) error {
		replayed = len(tags) == 1 && tags[0] == "vpn"
		return nil
	}); err != nil || !replayed || !m.Running() {
		t.Fatalf("missing source recovery: %v, replayed=%v", err, replayed)
	}
}
