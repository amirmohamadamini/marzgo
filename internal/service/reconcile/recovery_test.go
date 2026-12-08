package reconcile

import (
	"context"
	"errors"
	"testing"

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
