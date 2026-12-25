package reconcile

import (
	"context"
	"errors"
	"sync"

	"marzgo/internal/domain"
)

// ErrSuperseded reports a snapshot that is older than state already applied.
var ErrSuperseded = errors.New("user snapshot is out of date")

// maxUpdated bounds the memory for users updated during one snapshot upload.
const maxUpdated = 1 << 17

// order decides which of two overlapping panel messages is newer. The panel
// reads its database before it starts to send a snapshot, so an update that
// arrives during the upload is newer than the snapshot. All values come from
// one counter and record when a message was received, not when it was applied.
type order struct {
	mu      sync.Mutex
	clock   uint64
	uploads map[*Upload]struct{}
	updated map[uint32]uint64 // users updated during an upload, including revoked ones
	applied uint64            // start of the newest applied snapshot
	refused uint64            // snapshots that started earlier can no longer be applied
}

// Upload is a snapshot that the panel has started to send.
type Upload struct {
	r     *Reconciler
	began uint64
}

// BeginSnapshot records the start of a snapshot, before its users are known.
// The caller must call End.
func (r *Reconciler) BeginSnapshot() *Upload {
	r.order.mu.Lock()
	defer r.order.mu.Unlock()
	r.order.clock += 2 // Keep the value before this one free for Before.
	u := &Upload{r: r, began: r.order.clock}
	if r.order.uploads == nil {
		r.order.uploads = make(map[*Upload]struct{})
	}
	r.order.uploads[u] = struct{}{}
	return u
}

// End forgets the updates that only this snapshot had to respect.
func (u *Upload) End() {
	o := &u.r.order
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.uploads, u)
	for id, received := range o.updated {
		if !o.uploading(received) {
			delete(o.updated, id)
		}
	}
}

// Before returns a receive time just before the start of the snapshot.
func (u *Upload) Before() uint64 { return u.began - 1 }

// Follows reports whether the snapshot started after the given receive time.
func (u *Upload) Follows(received uint64) bool { return u.began > received }

// Received returns the receive time of an update that just arrived.
func (r *Reconciler) Received() uint64 {
	r.order.mu.Lock()
	defer r.order.mu.Unlock()
	r.order.clock++
	return r.order.clock
}

// uploading reports whether a snapshot that started before the given time can
// still be applied. The caller holds mu.
func (o *order) uploading(received uint64) bool {
	for u := range o.uploads {
		if u.began < received {
			return true
		}
	}
	return false
}

// admitUpdate reports whether no newer snapshot was applied, and protects the
// user from older snapshots that are still being uploaded.
func (o *order) admitUpdate(id uint32, received uint64) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if received < o.applied {
		return false
	}
	if !o.uploading(received) {
		return true
	}
	if o.updated == nil {
		o.updated = make(map[uint32]uint64)
	}
	o.updated[id] = max(o.updated[id], received)
	if len(o.updated) > maxUpdated {
		// Refuse the pending snapshots instead. The panel sends a new one.
		clear(o.updated)
		o.refused = o.clock
	}
	return true
}

// admitSnapshot reports whether the snapshot is newer than the last one.
func (o *order) admitSnapshot(u *Upload) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if u.began < max(o.applied, o.refused) {
		return false
	}
	o.applied = u.began
	return true
}

func (o *order) updatedAfter(u *Upload, id uint32) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.updated[id] > u.began
}

// ApplySnapshot applies a snapshot that was received at once.
func (r *Reconciler) ApplySnapshot(ctx context.Context, users []domain.User) error {
	upload := r.BeginSnapshot()
	defer upload.End()
	return upload.Apply(ctx, users)
}

// Update applies an update that was received just now.
func (r *Reconciler) Update(ctx context.Context, user domain.User) error {
	return r.UpdateAt(ctx, user, r.Received())
}
