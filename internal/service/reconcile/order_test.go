package reconcile

import (
	"errors"
	"testing"

	"marzgo/internal/domain"
)

// The panel reads its users, starts to send them, and changes some of them
// before the upload is complete.
func TestSnapshotKeepsUsersUpdatedDuringUpload(t *testing.T) {
	ctx := t.Context()
	r, b, revoked := fixture()
	rotated := domain.User{ID: 6, Username: "rotated", Key: "old", Tags: []string{"one"}}
	stale := domain.User{ID: 7, Username: "stale", Key: "key", Tags: []string{"one"}}
	added := domain.User{ID: 8, Username: "added", Key: "key", Tags: []string{"one"}}
	all := []domain.User{revoked, rotated, stale}
	requireOK(t, r.ApplySnapshot(ctx, all))

	before := r.Received()
	upload := r.BeginSnapshot()
	requireOK(t, r.Update(ctx, domain.User{ID: revoked.ID, Username: revoked.Username}))
	newKey := rotated
	newKey.Key = "new"
	requireOK(t, r.Update(ctx, newKey))
	requireOK(t, r.Update(ctx, added))
	// This revocation arrived before the upload, so the snapshot is newer even
	// though the lock was free only afterwards.
	requireOK(t, r.UpdateAt(ctx, domain.User{ID: stale.ID, Username: stale.Username}, before))
	requireOK(t, upload.Apply(ctx, all))
	upload.End()

	want := map[account]string{{"one", "rotated", 6}: "new", {"one", "stale", 7}: "key", {"one", "added", 8}: "key"}
	requireAccounts := func() {
		t.Helper()
		if len(b.accounts) != len(want) {
			t.Fatalf("installed %v, want %v", b.accounts, want)
		}
		for a, key := range want {
			if b.accounts[a] != key {
				t.Fatalf("installed %v, want %v", b.accounts, want)
			}
		}
	}
	requireAccounts()

	// An update that waited for the lock while the newer snapshot was applied
	// must not undo it.
	requireOK(t, r.UpdateAt(ctx, revoked, before))
	requireAccounts()

	// The next snapshot is newer than all of them.
	if len(r.order.updated) != 0 || len(r.order.uploads) != 0 {
		t.Fatalf("markers left after the upload: %v", r.order.updated)
	}
	requireOK(t, r.ApplySnapshot(ctx, []domain.User{revoked}))
	want = map[account]string{{"one", "anna", 5}: "original", {"two", "anna", 5}: "original"}
	requireAccounts()
}

func TestOlderSnapshotCannotReplaceNewerOne(t *testing.T) {
	r, b, u := fixture()
	slow := r.BeginSnapshot()
	defer slow.End()
	requireOK(t, r.ApplySnapshot(t.Context(), nil))
	if err := slow.Apply(t.Context(), []domain.User{u}); !errors.Is(err, ErrSuperseded) || len(b.accounts) != 0 {
		t.Fatalf("older snapshot: err=%v accounts=%v", err, b.accounts)
	}
}

func TestUpdateMarkersAreBounded(t *testing.T) {
	r, _, u := fixture()
	stuck := r.BeginSnapshot()
	defer stuck.End()
	for id := range uint32(maxUpdated + 1) {
		if !r.order.admitUpdate(id, r.Received()) {
			t.Fatal("update refused")
		}
		if len(r.order.updated) > maxUpdated {
			t.Fatalf("%d markers", len(r.order.updated))
		}
	}
	// Without its markers the snapshot could restore a revoked user.
	if err := stuck.Apply(t.Context(), []domain.User{u}); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("snapshot without its markers: %v", err)
	}
	requireOK(t, r.ApplySnapshot(t.Context(), []domain.User{u}))
}

// An obsolete stream can still deliver updates while a newer upload runs. If
// they use up the markers, the newer snapshot has lost its markers as well.
func TestMarkerLimitRefusesEveryPendingSnapshot(t *testing.T) {
	r, b, u := fixture()
	older := r.BeginSnapshot()
	defer older.End()
	newer := r.BeginSnapshot()
	defer newer.End()
	requireOK(t, r.Update(t.Context(), domain.User{ID: u.ID, Username: u.Username}))
	for id := range uint32(maxUpdated + 1) {
		r.order.admitUpdate(u.ID+1+id, newer.Before())
	}
	if err := newer.Apply(t.Context(), []domain.User{u}); !errors.Is(err, ErrSuperseded) || len(b.accounts) != 0 {
		t.Fatalf("restored a revoked user: err=%v accounts=%v", err, b.accounts)
	}
}
