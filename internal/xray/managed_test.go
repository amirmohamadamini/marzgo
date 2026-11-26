package xray

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestManagedReadinessAndPortOwnership(t *testing.T) {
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
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	api := l.Addr().String()

	if m, err := StartManaged(t.Context(), binary, path, api, "plain", ""); err == nil {
		m.Close()
		t.Fatal("started on an occupied management address")
	}
	if _, err := os.Stat(filepath.Join(dir, "launched")); !os.IsNotExist(err) {
		t.Fatalf("unexpected launch on occupied address: %v", err)
	}
	l.Close()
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
	api := listeners[0].Addr().String()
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
