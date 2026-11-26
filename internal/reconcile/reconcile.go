// Package reconcile applies controller membership changes to one running backend.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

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
	backend Backend
	known   map[string]struct{}
	gate    chan struct{}
	users   map[uint32]*userState
}

// New starts with no dynamically installed accounts. A reconciler belongs to
// the lifetime of its backend process.
func New(backend Backend, knownTags map[string]struct{}) *Reconciler {
	return &Reconciler{
		backend: backend,
		known:   maps.Clone(knownTags),
		gate:    make(chan struct{}, 1),
		users:   make(map[uint32]*userState),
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
	targets, err := snapshot.PlanCold(users, r.known)
	if err != nil {
		return err
	}
	if err := r.lock(ctx); err != nil {
		return err
	}
	defer r.unlock()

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
	targets, err := snapshot.PlanCold([]snapshot.Target{user}, r.known)
	if err != nil {
		return err
	}
	if err := r.lock(ctx); err != nil {
		return err
	}
	defer r.unlock()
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

func (r *Reconciler) apply(ctx context.Context, ids []uint32) error {
	var firstErr error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		state := r.users[id]
		if !state.dirty {
			continue
		}
		if err := r.applyUser(ctx, state); err != nil {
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

func uncertain(err error) bool {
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
		if uncertain(err) {
			m.uncertain = true
		}
		return fmt.Errorf("remove from %q: %w", m.tag, err)
	}
	state.members = slices.Delete(state.members, i, i+1)
	return nil
}

func (r *Reconciler) applyUser(ctx context.Context, state *userState) error {
	want := state.want
	// Retire all obsolete identities before installing any new credential.
	for i := 0; i < len(state.members); {
		m := state.members[i]
		if m.user.Username == want.Username && m.user.Key == want.Key && slices.Contains(want.Tags, m.tag) {
			i++
			continue
		}
		if err := r.remove(ctx, state, i); err != nil {
			return err
		}
	}

	for _, tag := range want.Tags {
		i := slices.IndexFunc(state.members, func(m membership) bool { return m.tag == tag })
		if i >= 0 && !state.members[i].uncertain {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := r.backend.Add(ctx, want, tag)
		if i >= 0 && errors.Is(err, ErrExists) {
			// A duplicate after a lost reply confirms the email only. Replace
			// it before confirming the desired key.
			if err := r.remove(ctx, state, i); err != nil {
				return err
			}
			i = -1
			if err := ctx.Err(); err != nil {
				return err
			}
			err = r.backend.Add(ctx, want, tag)
		}
		if err != nil && !uncertain(err) {
			return fmt.Errorf("add to %q: %w", tag, err)
		}
		m := membership{tag: tag, user: want, uncertain: err != nil}
		if i < 0 {
			state.members = append(state.members, m)
		} else {
			state.members[i] = m
		}
		if err != nil {
			return fmt.Errorf("add to %q: %w", tag, err)
		}
	}
	return nil
}
