package reconcile

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"marzgo/internal/domain"
)

func up() bool   { return true }
func down() bool { return false }

func TestRecoveryKeepsHealthyUsersWhenOneCredentialIsInvalid(t *testing.T) {
	r, b, healthy := fixture()
	ctx := t.Context()
	invalid := domain.User{ID: 6, Username: "invalid", Tags: []string{"three"}}
	b.before = func(verb, tag string) error {
		if tag == "three" {
			return errors.New("invalid credential")
		}
		return nil
	}
	if err := r.ApplySnapshot(ctx, []domain.User{healthy, invalid}); err == nil {
		t.Fatal("accepted rejected credential")
	}
	clear(b.accounts)
	err := r.Restart(ctx, ctx, down, down, func(_ context.Context, replay func([]string) error) error {
		return replay([]string{"one", "two", "three"})
	})
	if err != nil || len(b.accounts) != 2 || !r.users[invalid.ID].dirty {
		t.Fatalf("crash recovery: accounts=%v err=%v", b.accounts, err)
	}
	b.before = nil
	requireOK(t, r.Update(ctx, invalid))
	if len(b.accounts) != 3 {
		t.Fatal("corrected account was not restored")
	}
}

func TestRestartPreservesWorkingTagsOfPartiallyRejectedUser(t *testing.T) {
	r, b, u := fixture()
	u.Tags = []string{"two"}
	requireOK(t, r.Update(t.Context(), u))
	u.Tags = []string{"one", "two"}
	b.before = func(_, tag string) error {
		if tag == "one" {
			return errors.New("credential rejected by one")
		}
		return nil
	}
	if err := r.Update(t.Context(), u); err == nil {
		t.Fatal("accepted rejected tag")
	}
	err := r.Restart(t.Context(), t.Context(), up, down, func(_ context.Context, replay func([]string) error) error {
		clear(b.accounts)
		return replay([]string{"one", "two"})
	})
	requireOK(t, err)
	if b.accounts[account{"two", u.Username, u.ID}] != u.Key || len(b.accounts) != 1 {
		t.Fatalf("lost working access: %v", b.accounts)
	}
	b.before = nil
	b.calls = nil
	requireOK(t, r.Retry(t.Context()))
	requireCalls(t, b, "add 5.anna one")
}

// slowBackend takes a fixed time for every call and accepts all of them.
type slowBackend struct{ delay time.Duration }

func (b slowBackend) Add(context.Context, domain.User, string) error {
	time.Sleep(b.delay)
	return nil
}
func (b slowBackend) Remove(context.Context, domain.User, string) error { return nil }

// A failed recovery leaves every user unresolved. The next attempt must
// restore them as fast as a first recovery does.
func TestRecoveryAfterFailedAttemptUsesAllWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		r := New(slowBackend{10 * time.Millisecond}, map[string]struct{}{"one": {}})
		users := make([]domain.User, 1600)
		for i := range users {
			users[i] = domain.User{ID: uint32(i + 1), Username: fmt.Sprint(i), Key: "key", Tags: []string{"one"}}
		}
		requireOK(t, r.ApplySnapshot(ctx, users))
		recover := func() time.Duration {
			start := time.Now()
			requireOK(t, r.Restart(ctx, ctx, down, down, func(_ context.Context, replay func([]string) error) error {
				return replay([]string{"one"})
			}))
			return time.Since(start)
		}
		first := recover()
		failed := errors.New("Xray did not start")
		if err := r.Restart(ctx, ctx, down, down, func(context.Context, func([]string) error) error { return failed }); err != failed {
			t.Fatal(err)
		}
		if second := recover(); second > first*11/10 {
			t.Fatalf("recovery after a failed attempt took %v, first recovery %v", second, first)
		}
		for id, state := range r.users {
			if state.dirty || len(state.members) != 1 {
				t.Fatalf("user %d was not restored: %+v", id, state)
			}
		}
	})
}

// A new process never held the accounts of an unconfirmed removal, so a plain
// restart completes the revocation.
func TestPlainRestartCompletesUncertainRemoval(t *testing.T) {
	r, b, u := fixture()
	ctx := t.Context()
	requireOK(t, r.Update(ctx, u))
	b.before = func(string, string) error { return ErrUncertain }
	if err := r.ApplySnapshot(ctx, nil); !IsUncertain(err) {
		t.Fatal(err)
	}
	b.before, b.calls = nil, nil
	replace := func(_ context.Context, replay func([]string) error) error {
		clear(b.accounts)
		return replay([]string{"one", "two", "three"})
	}
	if err := r.Restart(ctx, ctx, up, down, replace); err == nil {
		t.Fatal("config save replaced a backend with an unresolved removal")
	}
	requireOK(t, r.Restart(ctx, ctx, up, up, replace))
	requireCalls(t, b)
	if len(b.accounts) != 0 || len(r.users) != 0 || len(r.deferred) != 0 {
		t.Fatalf("revoked user survived: accounts=%v users=%v", b.accounts, r.users)
	}
}

// frozenBackend is an Xray that is alive but never answers its API.
type frozenBackend struct{}

func (frozenBackend) call(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	<-ctx.Done()
	return errors.Join(ErrUncertain, ctx.Err())
}
func (b frozenBackend) Add(ctx context.Context, _ domain.User, _ string) error    { return b.call(ctx) }
func (b frozenBackend) Remove(ctx context.Context, _ domain.User, _ string) error { return b.call(ctx) }

func TestFrozenBackendRetryReleasesLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 2000
		r := New(frozenBackend{}, map[string]struct{}{"one": {}})
		users := make([]domain.User, size)
		for i := range users {
			users[i] = domain.User{ID: uint32(i + 1), Tags: []string{"one"}}
		}
		snapshot, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := r.ApplySnapshot(snapshot, users); !IsUncertain(err) {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.RunRetries(ctx)
		time.Sleep(1500 * time.Millisecond) // The first pass starts after one second.
		for range 3 {
			synctest.Wait()
			start := time.Now()
			requireOK(t, r.lock(ctx))
			if waited := time.Since(start); waited > 5*time.Second {
				t.Fatalf("waited %v for the lock during a retry pass", waited)
			}
			if len(r.deferred) != size {
				t.Fatalf("%d users still scheduled, want %d", len(r.deferred), size)
			}
			r.unlock()
			time.Sleep(10 * time.Second)
		}
	})
}

// recoveringBackend answers after delay, or not at all while it is frozen.
type recoveringBackend struct {
	frozen    atomic.Bool
	delay     time.Duration
	installed atomic.Int32
}

func (b *recoveringBackend) Add(ctx context.Context, u domain.User, tag string) error {
	if b.frozen.Load() {
		return frozenBackend{}.call(ctx)
	}
	// Go 1.26 can crash under -race when several goroutines of a synctest
	// bubble poll timers that have already expired, as time.After(0) does.
	if b.delay == 0 {
		b.installed.Add(1)
		return nil
	}
	select {
	case <-time.After(b.delay):
		b.installed.Add(1)
		return nil
	case <-ctx.Done():
		return errors.Join(ErrUncertain, ctx.Err())
	}
}
func (b *recoveringBackend) Remove(context.Context, domain.User, string) error { return ErrNotFound }

func manyUsers(n int) []domain.User {
	users := make([]domain.User, n)
	for i := range users {
		users[i] = domain.User{ID: uint32(i + 1), Key: "key", Tags: []string{"one"}}
	}
	return users
}

// The new Xray can freeze too. Restoring users must release the lock, and the
// retry worker must finish the users that were not reached.
func TestRestoreReleasesLockWhenNewBackendFreezes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 2000
		b := new(recoveringBackend)
		b.frozen.Store(true)
		r := New(b, map[string]struct{}{"one": {}})
		snapshot, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := r.ApplySnapshot(snapshot, manyUsers(size)); !IsUncertain(err) {
			t.Fatal(err)
		}
		start := time.Now()
		requireOK(t, r.Restart(t.Context(), t.Context(), up, up, func(_ context.Context, replay func([]string) error) error {
			return replay([]string{"one"})
		}))
		if held := time.Since(start); held > restoreLimit {
			t.Fatalf("restoring users held the lock for %v", held)
		}
		if len(r.deferred) != size {
			t.Fatalf("%d users scheduled for retry, want %d", len(r.deferred), size)
		}

		b.frozen.Store(false)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.RunRetries(ctx)
		time.Sleep(time.Minute)
		synctest.Wait()
		if n := b.installed.Load(); n != size || len(r.deferred) != 0 {
			t.Fatalf("retries installed %d users and left %d, want all %d", n, len(r.deferred), size)
		}
	})
}

// Confirmed users that crawl through without a single timeout count against
// the same limit. The restart fails, and the next recovery restores them.
func TestRestoreLimitCoversConfirmedUsers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 2000
		b := new(recoveringBackend)
		r := New(b, map[string]struct{}{"one": {}})
		requireOK(t, r.ApplySnapshot(t.Context(), manyUsers(size)))
		restart := func() error {
			return r.Restart(t.Context(), t.Context(), down, down, func(_ context.Context, replay func([]string) error) error {
				b.installed.Store(0)
				return replay([]string{"one"})
			})
		}
		b.delay = 4 * time.Second
		start := time.Now()
		if err := restart(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want the restore limit", err)
		}
		if held := time.Since(start); held > restoreLimit {
			t.Fatalf("restoring users held the lock for %v", held)
		}
		b.delay = 0
		requireOK(t, restart())
		if n := b.installed.Load(); n != size || len(r.deferred) != 0 {
			t.Fatalf("recovery installed %d users and deferred %d, want all %d", n, len(r.deferred), size)
		}
	})
}
