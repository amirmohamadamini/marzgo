package reconcile

import (
	"context"
	"errors"
	"testing"

	"marzgo/internal/snapshot"
)

func TestRecoveryKeepsHealthyUsersWhenOneCredentialIsInvalid(t *testing.T) {
	r, b, healthy := fixture()
	ctx := t.Context()
	invalid := snapshot.Target{ID: 6, Username: "invalid", Tags: []string{"three"}}
	b.before = func(verb, tag string) error {
		if tag == "three" {
			return errors.New("invalid credential")
		}
		return nil
	}
	if err := r.ApplySnapshot(ctx, []snapshot.Target{healthy, invalid}); err == nil {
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
