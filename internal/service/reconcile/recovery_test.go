package reconcile

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"marzgo/internal/domain"
)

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
	err := r.Restart(ctx, ctx, func() bool { return false }, func(_ context.Context, replay func([]string) error) error {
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
	err := r.Restart(t.Context(), t.Context(), func() bool { return true }, func(_ context.Context, replay func([]string) error) error {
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
		down := func() bool { return false }
		recover := func() time.Duration {
			start := time.Now()
			requireOK(t, r.Restart(ctx, ctx, down, func(_ context.Context, replay func([]string) error) error {
				return replay([]string{"one"})
			}))
			return time.Since(start)
		}
		first := recover()
		failed := errors.New("Xray did not start")
		if err := r.Restart(ctx, ctx, down, func(context.Context, func([]string) error) error { return failed }); err != failed {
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
