package panel

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"marzgo/internal/panel/wire"
)

type watcherBackend struct {
	lifecycleBackend
	exited   chan struct{}
	running  bool
	attempts atomic.Int32
	changed  bool
}

func (b *watcherBackend) Running() bool             { return b.running }
func (b *watcherBackend) Exited() <-chan struct{}   { return b.exited }
func (b *watcherBackend) CertificatesChanged() bool { return b.changed }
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

func TestWatchCertificates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &watcherBackend{running: true, changed: true}
		calls := 0
		b.restart = func(_ context.Context, cfg string, replay func([]string) error) error {
			calls++
			if cfg != "" {
				t.Fatal("expected reload from disk")
			}
			b.changed = false
			return replay([]string{"one"})
		}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.WatchCertificates(time.Minute)
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("reload calls = %d", calls)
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
		if _, err := s.RestartBackend(t.Context(), &wire.RestartBackendRequest{BackendName: "xray"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !healthy.Load() || b.attempts.Load() != 0 {
			t.Fatalf("health=%v, recovery attempts=%d", healthy.Load(), b.attempts.Load())
		}
	})
}
