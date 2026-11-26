// Package reconcile applies controller membership changes to one running backend.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"marzgo/internal/snapshot"
)

// Backends classify a lost reply as ErrUncertain and map duplicate/missing
// replies to these sentinels only when the reply identifies the requested user.
var (
	ErrUncertain = errors.New("backend mutation outcome is uncertain")
	ErrExists    = errors.New("backend account already exists")
	ErrNotFound  = errors.New("backend account does not exist")
)

type Backend interface {
	Add(context.Context, snapshot.Target, string) error
	Remove(context.Context, snapshot.Target, string) error
}

type membership struct {
	tag       string
	user      snapshot.Target
	uncertain bool
}

type userState struct {
	want    snapshot.Target
	members []membership
	dirty   bool
}

type Reconciler struct {
	backend  Backend
	known    map[string]struct{}
	gate     chan struct{}
	users    map[uint32]*userState
	deferred map[uint32]struct{}
	wake     chan struct{}
}

// New starts with no dynamically installed accounts.
func New(backend Backend, knownTags map[string]struct{}) *Reconciler {
	return &Reconciler{
		backend:  backend,
		known:    maps.Clone(knownTags),
		gate:     make(chan struct{}, 1),
		users:    make(map[uint32]*userState),
		deferred: make(map[uint32]struct{}),
		wake:     make(chan struct{}, 1),
	}
}

func (r *Reconciler) lock(ctx context.Context) error {
	select {
	case r.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			r.unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Reconciler) unlock() { <-r.gate }

// ApplySnapshot replaces controller intent after validating the entire input.
// Each user is attempted once, including omitted users with uncertain accounts.
func (r *Reconciler) ApplySnapshot(ctx context.Context, users []snapshot.Target) error {
	if err := r.lock(ctx); err != nil {
		return err
	}
	defer r.unlock()
	targets, err := snapshot.PlanCold(users, r.known)
	if err != nil {
		return err
	}

	seen := make(map[uint32]bool, len(targets))
	ids := make([]uint32, 0, len(targets))
	for _, target := range targets {
		r.setTarget(target)
		seen[target.ID] = true
		ids = append(ids, target.ID)
	}
	var omitted []uint32
	for id, state := range r.users {
		if !seen[id] {
			state.want.Tags = nil
			state.dirty = true
			omitted = append(omitted, id)
		}
	}
	slices.Sort(omitted)
	return r.apply(ctx, append(ids, omitted...))
}

// Update changes a single user's desired credentials and inbound tags.
// An empty tag list revokes every membership for that ID.
func (r *Reconciler) Update(ctx context.Context, user snapshot.Target) error {
	if err := r.lock(ctx); err != nil {
		return err
	}
	defer r.unlock()
	targets, err := snapshot.PlanCold([]snapshot.Target{user}, r.known)
	if err != nil {
		return err
	}
	r.setTarget(targets[0])
	return r.apply(ctx, []uint32{user.ID})
}

func (r *Reconciler) setTarget(user snapshot.Target) {
	state := r.users[user.ID]
	if state == nil {
		state = &userState{dirty: true}
		r.users[user.ID] = state
	}
	if state.want.Username != user.Username || state.want.Key != user.Key || !slices.Equal(state.want.Tags, user.Tags) {
		state.dirty = true
	}
	state.want = user
}

// Restart serializes process replacement with every user mutation and retry.
// The request controls admission. Once admitted, replacement and rollback
// run under the service lifetime even if the panel disconnects.
func (r *Reconciler) Restart(request, lifetime context.Context, running func() bool, replace func(context.Context, func([]string) error) error) error {
	if err := r.lock(request); err != nil {
		return err
	}
	defer r.unlock()
	// A rejected target (for example a malformed plain UUID) cannot be
	// restored on either process. Preserve the serving generation until
	// a corrected snapshot or retry resolves outstanding changes.
	if running() {
		for id, state := range r.users {
			if state.dirty {
				return fmt.Errorf("user %d has unresolved membership changes", id)
			}
		}
	}
	// Retire tags only once replacement commits. Rollback replays the original
	// intent even when a failed candidate removed every tag for a user.
	previous := r.users
	oldKnown := r.known
	err := replace(lifetime, func(tags []string) error {
		r.known = make(map[string]struct{}, len(tags))
		for _, tag := range tags {
			r.known[tag] = struct{}{}
		}
		r.users = make(map[uint32]*userState, len(previous))
		clear(r.deferred)
		var confirmed, unresolved []uint32
		for id, state := range previous {
			want := state.want
			want.Tags = slices.DeleteFunc(slices.Clone(want.Tags), func(tag string) bool {
				_, keep := r.known[tag]
				return !keep
			})
			if len(want.Tags) == 0 {
				continue
			}
			r.users[id] = &userState{want: want, dirty: true}
			if state.dirty {
				unresolved = append(unresolved, id)
			} else {
				confirmed = append(confirmed, id)
			}
		}
		slices.Sort(confirmed)
		if err := r.replay(lifetime, confirmed); err != nil {
			return err
		}
		// When recovering a dead core, an already-rejected credential must
		// not keep other users offline. Preserve its intent for correction.
		slices.Sort(unresolved)
		if err := r.apply(lifetime, unresolved); err != nil {
			slog.Warn("Unresolved user after Xray recovery", "error", err)
		}
		return lifetime.Err()
	})
	if err != nil && !running() {
		r.users, r.known = previous, oldKnown
		r.forgetInstalled()
	}
	return err
}

func (r *Reconciler) forgetInstalled() {
	clear(r.deferred)
	for id, state := range r.users {
		state.members = nil
		state.dirty = true
		if len(state.want.Tags) == 0 {
			delete(r.users, id)
		}
	}
}

// The caller owns the reconciler gate throughout replay. Workers change
// separate users and preserve each user's tag order. A failure cancels the
// outstanding calls and joins all workers before the process can roll back.
func (r *Reconciler) replay(ctx context.Context, ids []uint32) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var workers sync.WaitGroup
	// Small snapshots stay sequential. Limit concurrent management calls
	// on a large cold load so the panel's five-second save includes replay.
	const batchSize = 64
	count := min(8, (len(ids)+batchSize-1)/batchSize)
	for i := range count {
		workers.Go(func() {
			for _, id := range ids[i*len(ids)/count : (i+1)*len(ids)/count] {
				if ctx.Err() != nil {
					return
				}
				state := r.users[id]
				if err := r.applyUser(ctx, state); err != nil {
					cancel(fmt.Errorf("user %d: %w", id, err))
					return
				}
				state.dirty = false
			}
		})
	}
	workers.Wait()
	return context.Cause(ctx)
}

// Retry makes one pass over unfinished users using their latest intent.
func (r *Reconciler) Retry(ctx context.Context) error {
	if err := r.lock(ctx); err != nil {
		return err
	}
	defer r.unlock()
	var ids []uint32
	for id, state := range r.users {
		if state.dirty {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return r.apply(ctx, ids)
}

// RunRetries services uncertain backend mutations until ctx is canceled.
// Run one worker per backend lifetime. Every pass reads the latest intent
// under the same lock as panel updates, including revocations and rotations.
func (r *Reconciler) RunRetries(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		}
		for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			if r.lock(ctx) != nil {
				return
			}
			err := r.apply(ctx, slices.Sorted(maps.Keys(r.deferred)))
			pending := len(r.deferred) > 0
			// This pass accounted for every wake sent before releasing the lock.
			select {
			case <-r.wake:
			default:
			}
			r.unlock()
			if err != nil && ctx.Err() == nil {
				slog.Warn("Backend membership retry failed", "error", err)
			}
			if !pending {
				break
			}
		}
	}
}

func (r *Reconciler) deferUser(id uint32) {
	r.deferred[id] = struct{}{}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Reconciler) apply(ctx context.Context, ids []uint32) error {
	var firstErr error
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			// The entire snapshot's intent was published before applying it.
			// Finish unattempted changes, including revocations, after cancellation.
			for _, pending := range ids[i:] {
				if r.users[pending].dirty {
					r.deferUser(pending)
				}
			}
			return err
		}
		state := r.users[id]
		delete(r.deferred, id)
		if !state.dirty {
			continue
		}
		if err := r.applyUser(ctx, state); err != nil {
			if IsUncertain(err) {
				r.deferUser(id)
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("user %d: %w", id, err)
			}
			continue
		}
		state.dirty = false
		if len(state.want.Tags) == 0 {
			delete(r.users, id)
		}
	}
	return firstErr
}

// IsUncertain reports a backend call whose outcome needs reconciliation.
func IsUncertain(err error) bool {
	return errors.Is(err, ErrUncertain) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// remove forgets a membership only after the backend confirms its absence.
func (r *Reconciler) remove(ctx context.Context, state *userState, i int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m := &state.members[i]
	err := r.backend.Remove(ctx, m.user, m.tag)
	if err != nil && !(m.uncertain && errors.Is(err, ErrNotFound)) {
		if IsUncertain(err) {
			m.uncertain = true
		}
		return fmt.Errorf("remove from %q: %w", m.tag, err)
	}
	state.members = slices.Delete(state.members, i, i+1)
	return nil
}

func (r *Reconciler) applyUser(ctx context.Context, state *userState) error {
	want := state.want
	// Retire obsolete and uncertain memberships before adding. Shadowsocks
	// accepts duplicate adds for an email, then removes only one at a time.
	for i := 0; i < len(state.members); {
		m := state.members[i]
		if !m.uncertain && m.user.Username == want.Username && m.user.Key == want.Key && slices.Contains(want.Tags, m.tag) {
			i++
			continue
		}
		if err := r.remove(ctx, state, i); err != nil {
			return err
		}
	}

	for _, tag := range want.Tags {
		if slices.ContainsFunc(state.members, func(m membership) bool { return m.tag == tag }) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := r.backend.Add(ctx, want, tag)
		if err != nil && !IsUncertain(err) {
			return fmt.Errorf("add to %q: %w", tag, err)
		}
		m := membership{tag: tag, user: want, uncertain: err != nil}
		state.members = append(state.members, m)
		if err != nil {
			return fmt.Errorf("add to %q: %w", tag, err)
		}
	}
	return nil
}
