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

	"marzgo/internal/domain"
)

// Backends classify lost replies as ErrUncertain and confirmed missing accounts as ErrNotFound.
var (
	ErrUncertain = errors.New("backend mutation outcome is uncertain")
	ErrNotFound  = errors.New("backend account does not exist")
)

// restoreLimit bounds how long one user restore after a process replacement
// holds the lock. A working Xray restores 10,000 users in a few seconds.
const restoreLimit = 30 * time.Second

// Xray runs every call in its own goroutine, and a timed-out Add never checks
// its deadline. It can still install the account after Xray answered a later
// Remove with "not found", so a second Remove follows after settleDelay.
const settleDelay = time.Second

var errAddUnsettled = fmt.Errorf("%w: a lost add may still take effect", ErrUncertain)

type Backend interface {
	Add(context.Context, domain.User, string) error
	Remove(context.Context, domain.User, string) error
}

type membership struct {
	tag       string
	user      domain.User
	uncertain bool
	lostAdd   bool      // the reply to Add was lost
	missingAt time.Time // when the backend first denied having a lost Add
}

func (m membership) matches(want domain.User) bool {
	return !m.uncertain && m.user.Username == want.Username && m.user.Key == want.Key && slices.Contains(want.Tags, m.tag)
}

type userState struct {
	want    domain.User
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
	order    order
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

// Apply replaces controller intent after validating the entire input.
// Each user is attempted once, including omitted users with uncertain accounts.
// Users updated since the upload began keep that newer state.
func (u *Upload) Apply(ctx context.Context, users []domain.User) error {
	r := u.r
	if err := r.lock(ctx); err != nil {
		return err
	}
	defer r.unlock()
	targets, err := Plan(users, r.known)
	if err != nil {
		return err
	}
	if !r.order.admitSnapshot(u) {
		return ErrSuperseded
	}

	seen := make(map[uint32]bool, len(targets))
	ids := make([]uint32, 0, len(targets))
	var fresh []uint32
	for _, target := range targets {
		if r.order.updatedAfter(u, target.ID) {
			continue
		}
		r.setTarget(target)
		seen[target.ID] = true
		state := r.users[target.ID]
		if state.dirty && len(state.members) == 0 && len(target.Tags) > 0 {
			fresh = append(fresh, target.ID)
		} else {
			ids = append(ids, target.ID)
		}
	}
	var omitted []uint32
	for id, state := range r.users {
		if !seen[id] && !r.order.updatedAfter(u, id) {
			state.want.Tags = nil
			state.dirty = true
			omitted = append(omitted, id)
		}
	}
	slices.Sort(omitted)
	existingErr := r.apply(ctx, append(ids, omitted...))
	freshErr := r.replay(ctx, fresh, false)
	return errors.Join(existingErr, freshErr)
}

// UpdateAt changes a single user's desired credentials and inbound tags.
// received orders the update against snapshots. One that waited here while a
// newer snapshot was applied is already part of that snapshot.
// An empty tag list revokes every membership for that ID. Unknown tags are
// dropped, as Restart drops retired ones, so that they cannot hold back the
// rest of the update: it may revoke a key or an inbound.
func (r *Reconciler) UpdateAt(ctx context.Context, user domain.User, received uint64) error {
	if err := r.lock(ctx); err != nil {
		return err
	}
	defer r.unlock()
	if !r.order.admitUpdate(user.ID, received) {
		return nil
	}
	var unknown []string
	user.Tags = slices.DeleteFunc(slices.Clone(user.Tags), func(tag string) bool {
		_, keep := r.known[tag]
		if !keep {
			unknown = append(unknown, tag)
		}
		return !keep
	})
	if len(unknown) > 0 {
		slog.Warn("Ignored unknown inbound tags in a user update", "user_id", user.ID, "tags", unknown)
	}
	targets, err := Plan([]domain.User{user}, r.known)
	if err != nil {
		return err
	}
	r.setTarget(targets[0])
	return r.apply(ctx, []uint32{user.ID})
}

func (r *Reconciler) setTarget(user domain.User) {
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
// plain reports whether the restart keeps the running config. Unresolved
// changes must not block such a restart, because a frozen backend can never
// settle them. The new process has no dynamic accounts, and replay restores
// users from their saved intent.
func (r *Reconciler) Restart(request, lifetime context.Context, running, plain func() bool, replace func(context.Context, func([]string) error) error) error {
	if err := r.lock(request); err != nil {
		return err
	}
	defer r.unlock()
	// A lost reply or a deferred change must settle before a new config
	// replaces a live backend.
	if running() && !plain() {
		for id, state := range r.users {
			_, pending := r.deferred[id]
			if pending || slices.ContainsFunc(state.members, func(m membership) bool { return m.uncertain }) {
				return fmt.Errorf("user %d has unresolved membership changes", id)
			}
		}
	}
	// Retire tags only once replacement commits. Rollback replays the original
	// intent even when a failed candidate removed every tag for a user.
	previous := r.users
	oldKnown := r.known
	err := replace(lifetime, func(tags []string) error {
		// Users that are still unresolved at the limit go to the retry worker.
		// Reaching it with confirmed users left fails the replacement.
		restore, cancel := context.WithTimeout(lifetime, restoreLimit)
		defer cancel()
		r.known = make(map[string]struct{}, len(tags))
		for _, tag := range tags {
			r.known[tag] = struct{}{}
		}
		r.users = make(map[uint32]*userState, len(previous))
		clear(r.deferred)
		var confirmed, unresolved []uint32
		partial := make(map[uint32]domain.User)
		for id, state := range previous {
			want := state.want
			want.Tags = slices.DeleteFunc(slices.Clone(want.Tags), func(tag string) bool {
				_, keep := r.known[tag]
				return !keep
			})
			if len(want.Tags) == 0 {
				continue
			}
			next := &userState{want: want, dirty: true}
			r.users[id] = next
			if state.dirty {
				unresolved = append(unresolved, id)
				// A different tag may reject this user. Restore the still-desired,
				// previously confirmed subset before attempting rejected additions.
				var installed []string
				for _, member := range state.members {
					if member.matches(want) {
						installed = append(installed, member.tag)
					}
				}
				if len(installed) == 0 {
					continue
				}
				partial[id] = want
				next.want.Tags = installed
			}
			confirmed = append(confirmed, id)
		}
		slices.Sort(confirmed)
		if err := r.replay(restore, confirmed, true); err != nil {
			return err
		}
		for _, want := range partial {
			r.setTarget(want)
		}
		// During replacement, an already-rejected credential must
		// not keep other users offline. Preserve its intent for correction.
		slices.Sort(unresolved)
		if err := r.replay(restore, unresolved, false); err != nil {
			slog.Warn("Unresolved user after Xray replacement", "error", err)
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
// separate users and preserve each user's tag order. Confirmed users must all
// succeed during restart, while snapshot failures leave other users eligible.
func (r *Reconciler) replay(ctx context.Context, ids []uint32, failFast bool) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var workers sync.WaitGroup
	results := make([]error, len(ids))
	// Small snapshots stay sequential. Limit concurrent management calls
	// on a large cold load so the panel's five-second save includes replay.
	const batchSize = 64
	count := min(8, (len(ids)+batchSize-1)/batchSize)
	for i := range count {
		workers.Go(func() {
			for j := i * len(ids) / count; j < (i+1)*len(ids)/count; j++ {
				id := ids[j]
				if ctx.Err() != nil {
					return
				}
				state := r.users[id]
				if err := r.applyUser(ctx, state); err != nil {
					results[j] = fmt.Errorf("user %d: %w", id, err)
					if failFast {
						cancel(results[j])
						return
					}
					slog.Warn("Snapshot membership failed", "error", results[j])
					continue
				}
				state.dirty = false
			}
		})
	}
	workers.Wait()
	if failFast {
		return context.Cause(ctx)
	}
	var firstErr error
	for i, id := range ids {
		delete(r.deferred, id)
		err := results[i]
		if IsUncertain(err) || (err == nil && r.users[id].dirty) {
			r.deferUser(id)
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return errors.Join(firstErr, ctx.Err())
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
			// Every call to a frozen backend times out. Release the lock after
			// a while so panel updates and restarts can run between passes.
			pass, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := r.apply(pass, slices.Sorted(maps.Keys(r.deferred)))
			cancel()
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
			if errors.Is(err, errAddUnsettled) {
				delay = settleDelay / 2 // Xray answers again, so retry after settleDelay.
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
// It returns errAddUnsettled while a lost Add still needs a later Remove.
func (r *Reconciler) remove(ctx context.Context, state *userState, i int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m := &state.members[i]
	if !m.missingAt.IsZero() && time.Since(m.missingAt) < settleDelay {
		return errAddUnsettled
	}
	err := r.backend.Remove(ctx, m.user, m.tag)
	if m.lostAdd && m.missingAt.IsZero() && errors.Is(err, ErrNotFound) {
		m.missingAt = time.Now()
		return errAddUnsettled
	}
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
	// One inbound's unsettled or rejected add must not cost the user the others.
	var rejected error
	for i := 0; i < len(state.members); {
		m := state.members[i]
		if m.matches(want) {
			i++
			continue
		}
		if err := r.remove(ctx, state, i); errors.Is(err, errAddUnsettled) {
			rejected = err
			i++
		} else if err != nil {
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
		if err != nil {
			rejected = errors.Join(rejected, fmt.Errorf("add to %q: %w", tag, err))
			if !IsUncertain(err) {
				continue
			}
		}
		m := membership{tag: tag, user: want, uncertain: err != nil, lostAdd: err != nil}
		state.members = append(state.members, m)
		if err != nil {
			return rejected
		}
	}
	return rejected
}
