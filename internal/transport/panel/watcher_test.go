package panel

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"marzgo/internal/gen/panelpb"
)

type watcherBackend struct {
	lifecycleBackend
	exited   chan struct{}
	running  bool
	attempts atomic.Int32
	changed  bool
	reloads  int
}

func (b *watcherBackend) Running() bool             { return b.running }
func (b *watcherBackend) Exited() <-chan struct{}   { return b.exited }
func (b *watcherBackend) CertificatesChanged() bool { return b.changed }
func (b *watcherBackend) ReloadCertificates(_ context.Context, replay func([]string) error) error {
	b.reloads++
	b.changed = false
	return replay([]string{"one"})
}
func (b *watcherBackend) Recover(ctx context.Context, replay func([]string) error) error {
	if b.attempts.Add(1) == 1 {
		return errors.New("recovery failed")
	}
	b.running = true
	b.exited = make(chan struct{})
	return replay([]string{"one"})
}
func TestWatchBackendRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &watcherBackend{exited: make(chan struct{}), running: true}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var healthy atomic.Bool
		s.WatchBackend(true, time.Second, healthy.Store)
		synctest.Wait()
		if !healthy.Load() {
			t.Fatal("expected healthy on startup")
		}
		b.running = false
		close(b.exited)
		synctest.Wait()
		if healthy.Load() {
			t.Fatal("crash was reported healthy")
		}
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		if healthy.Load() || b.attempts.Load() != 1 {
			t.Fatalf("first attempt: healthy=%v attempts=%d", healthy.Load(), b.attempts.Load())
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if !healthy.Load() || b.attempts.Load() != 2 {
			t.Fatalf("after retry: healthy=%v attempts=%d", healthy.Load(), b.attempts.Load())
		}
	})
}

// crashWarnings counts crash reports in the default log output.
type crashWarnings struct{ atomic.Int32 }

func (w *crashWarnings) Write(line []byte) (int, error) {
	if bytes.Contains(line, []byte("Xray stopped running")) {
		w.Add(1)
	}
	return len(line), nil
}

func TestWatchBackendLogsOneWarningPerCrash(t *testing.T) {
	var logged crashWarnings
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	synctest.Test(t, func(t *testing.T) {
		b := &watcherBackend{exited: make(chan struct{}), running: true}
		b.restart = func(_ context.Context, _ string, replay func([]string) error) error {
			return replay([]string{"one"})
		}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.WatchBackend(true, time.Second, func(bool) {})
		synctest.Wait()
		warnings := func(want int32) {
			t.Helper()
			synctest.Wait()
			if got := logged.Load(); got != want {
				t.Fatalf("%d crash warnings, want %d", got, want)
			}
		}
		if _, err := s.RestartBackend(t.Context(), &panelpb.RestartBackendRequest{BackendName: "xray"}); err != nil {
			t.Fatal(err)
		}
		warnings(0)
		b.running = false
		close(b.exited)
		warnings(1)
		time.Sleep(10 * time.Second) // The first recovery fails and the second succeeds.
		if b.attempts.Load() != 2 {
			t.Fatalf("recovery attempts = %d", b.attempts.Load())
		}
		warnings(1)
		b.running = false
		close(b.exited)
		warnings(2)
	})
}

func TestWatchCertificates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &watcherBackend{running: true, changed: true}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.WatchCertificates(time.Minute)
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if b.reloads != 1 {
			t.Fatalf("reload calls = %d", b.reloads)
		}
	})
}

func TestWatchBackendManualRestartRestoresHealth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &watcherBackend{exited: make(chan struct{}), running: true}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var healthy atomic.Bool
		s.WatchBackend(false, time.Hour, healthy.Store)
		synctest.Wait()
		b.running = false
		close(b.exited)
		synctest.Wait()
		if healthy.Load() {
			t.Fatal("crashed backend reported serving")
		}
		b.restart = func(_ context.Context, _ string, replay func([]string) error) error {
			b.exited = make(chan struct{})
			b.running = true
			return replay([]string{"one"})
		}
		if _, err := s.RestartBackend(t.Context(), &panelpb.RestartBackendRequest{BackendName: "xray"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !healthy.Load() || b.attempts.Load() != 0 {
			t.Fatalf("health=%v, recovery attempts=%d", healthy.Load(), b.attempts.Load())
		}
	})
}

func TestRestartNotificationsPreserveRecoveryDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &watcherBackend{exited: make(chan struct{}), running: true}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var healthy atomic.Bool
		s.WatchBackend(true, 10*time.Second, healthy.Store)
		synctest.Wait()
		s.notifyRestart()
		synctest.Wait()
		if len(s.backendRestarted) != 0 {
			t.Fatal("healthy watcher left a restart notification pending")
		}
		b.running = false
		close(b.exited)
		synctest.Wait()
		for range 3 {
			time.Sleep(3 * time.Second)
			s.notifyRestart()
			synctest.Wait()
		}
		if b.attempts.Load() != 0 {
			t.Fatal("recovery started before configured interval")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if b.attempts.Load() != 1 {
			t.Fatal("restart notifications postponed the first recovery")
		}
		time.Sleep(19 * time.Second)
		s.notifyRestart()
		synctest.Wait()
		if b.attempts.Load() != 1 {
			t.Fatal("notification shortened retry backoff")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if b.attempts.Load() != 2 || !healthy.Load() {
			t.Fatal("retry did not restore health at its original deadline")
		}
	})
}
