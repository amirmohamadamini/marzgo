package reconcile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"marzgo/internal/domain"
)

type account struct {
	tag, username string
	id            uint32
}

type memoryBackend struct {
	mu       sync.Mutex
	accounts map[account]string
	calls    []string
	before   func(verb, tag string) error
	after    func(verb, tag string) error
}

func (b *memoryBackend) mutate(verb string, user domain.User, tag string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, fmt.Sprintf("%s %d.%s %s", verb, user.ID, user.Username, tag))
	if b.before != nil {
		if err := b.before(verb, tag); err != nil {
			return err
		}
	}
	a := account{tag, user.Username, user.ID}
	_, exists := b.accounts[a]
	if verb == "add" {
		if exists {
			return errors.New("account already exists")
		}
		b.accounts[a] = user.Key
	} else {
		if !exists {
			return ErrNotFound
		}
		delete(b.accounts, a)
	}
	if b.after != nil {
		return b.after(verb, tag)
	}
	return nil
}

func (b *memoryBackend) Add(_ context.Context, user domain.User, tag string) error {
	return b.mutate("add", user, tag)
}

func (b *memoryBackend) Remove(_ context.Context, user domain.User, tag string) error {
	return b.mutate("remove", user, tag)
}

func fixture() (*Reconciler, *memoryBackend, domain.User) {
	b := &memoryBackend{accounts: map[account]string{}}
	r := New(b, map[string]struct{}{"one": {}, "two": {}, "three": {}})
	return r, b, domain.User{ID: 5, Username: "anna", Key: "original", Tags: []string{"one", "two"}}
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func requireCalls(t *testing.T, b *memoryBackend, want ...string) {
	t.Helper()
	if !slices.Equal(b.calls, want) {
		t.Fatalf("backend calls %v, want %v", b.calls, want)
	}
	b.calls = nil
}

func TestSnapshotAndIncrementalChanges(t *testing.T) {
	ctx := context.Background()
	r, b, u := fixture()
	requireOK(t, r.ApplySnapshot(ctx, []domain.User{u}))
	requireCalls(t, b, "add 5.anna one", "add 5.anna two")
	requireOK(t, r.Update(ctx, u))
	requireOK(t, r.ApplySnapshot(ctx, []domain.User{u}))
	requireCalls(t, b)

	u.Tags = []string{"three", "one", "three"}
	requireOK(t, r.Update(ctx, u))
	requireCalls(t, b, "remove 5.anna two", "add 5.anna three")
	u.Key = "rotated"
	requireOK(t, r.Update(ctx, u))
	requireCalls(t, b, "remove 5.anna one", "remove 5.anna three", "add 5.anna three", "add 5.anna one")
	if b.accounts[account{"one", "anna", 5}] != "rotated" {
		t.Fatal("rotation left stale credential")
	}
	u.Username = "renamed"
	requireOK(t, r.ApplySnapshot(ctx, []domain.User{u}))
	requireCalls(t, b, "remove 5.anna three", "remove 5.anna one", "add 5.renamed three", "add 5.renamed one")

	requireOK(t, r.ApplySnapshot(ctx, nil))
	requireOK(t, r.ApplySnapshot(ctx, nil))
	requireCalls(t, b, "remove 5.renamed three", "remove 5.renamed one")
	if len(b.accounts) != 0 || len(r.users) != 0 {
		t.Fatal("revocation left an account or retained state")
	}
	requireOK(t, r.Update(ctx, u))
	requireCalls(t, b, "add 5.renamed three", "add 5.renamed one")
}

func TestInvalidSnapshotPreservesStateAndIntent(t *testing.T) {
	ctx := context.Background()
	r, b, u := fixture()
	requireOK(t, r.Update(ctx, u))
	b.calls = nil
	duplicate := domain.User{ID: 12, Tags: []string{"bad"}}
	err := r.ApplySnapshot(ctx, []domain.User{duplicate, {ID: 12, Tags: []string{"one"}}})
	var missing domain.UnknownTagsError
	if !errors.As(err, &missing) {
		t.Fatalf("invalid snapshot: %v", err)
	}
	// An invalid replacement must not leave the original user scheduled for removal.
	requireOK(t, r.Retry(ctx))
	requireOK(t, r.Update(ctx, u))
	requireCalls(t, b)
	if len(b.accounts) != 2 {
		t.Fatal(b.accounts)
	}
}

// A retired tag in an update must not keep the access that the update revokes.
func TestUpdateWithUnknownTagAppliesTheRest(t *testing.T) {
	for _, test := range []struct {
		name  string
		key   string
		tags  []string
		calls []string
	}{
		{"key rotation", "rotated", []string{"one", "retired", "two"},
			[]string{"remove 5.anna one", "remove 5.anna two", "add 5.anna one", "add 5.anna two"}},
		{"inbound removal", "original", []string{"retired", "two"}, []string{"remove 5.anna one"}},
		{"only unknown tags", "original", []string{"retired", "gone"}, []string{"remove 5.anna one", "remove 5.anna two"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			log.SetOutput(&output)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			r, b, u := fixture()
			requireOK(t, r.ApplySnapshot(t.Context(), []domain.User{u}))
			b.calls = nil
			u.Key, u.Tags = test.key, test.tags
			requireOK(t, r.Update(t.Context(), u))
			requireCalls(t, b, test.calls...)
			for a, key := range b.accounts {
				if key != test.key {
					t.Errorf("old key still active on %q", a.tag)
				}
			}
			if !strings.Contains(output.String(), "retired") {
				t.Errorf("unknown tag was not logged: %q", output.String())
			}
			// A full snapshot stays strict and changes nothing.
			var missing domain.UnknownTagsError
			if err := r.ApplySnapshot(t.Context(), []domain.User{u}); !errors.As(err, &missing) {
				t.Fatalf("snapshot with an unknown tag: %v", err)
			}
			requireOK(t, r.Retry(t.Context()))
			requireCalls(t, b)
		})
	}
}

func TestLostAddReplyRetainsPartialProgressAndRetriesHealthyUsersIndependently(t *testing.T) {
	ctx := context.Background()
	r, b, u := fixture()
	other := domain.User{ID: 2, Username: "other", Key: "another", Tags: []string{"three"}}
	b.after = func(verb, tag string) error {
		if tag == "two" {
			return fmt.Errorf("reply lost: %w", ErrUncertain)
		}
		return nil
	}
	err := r.ApplySnapshot(ctx, []domain.User{u, other})
	if !errors.Is(err, ErrUncertain) {
		t.Fatalf("lost reply returned %v", err)
	}
	requireCalls(t, b, "add 5.anna one", "add 5.anna two", "add 2.other three")
	b.after = nil
	requireOK(t, r.Retry(ctx))
	requireOK(t, r.Retry(ctx))
	requireCalls(t, b, "remove 5.anna two", "add 5.anna two")
}

func TestUncertainFirstAddRevokedOrReplaced(t *testing.T) {
	for _, next := range []string{"omit", "rename", "rotate"} {
		for _, applied := range []bool{false, true} {
			run := func(t *testing.T) {
				ctx := context.Background()
				r, b, u := fixture()
				u.Tags = []string{"one"}
				// An add that Xray does not know yet needs a second removal.
				settle := func(err error, calls ...string) {
					t.Helper()
					if !applied {
						if !errors.Is(err, ErrUncertain) {
							t.Fatalf("forgot a lost add after one reply: %v", err)
						}
						requireCalls(t, b, calls[0])
						time.Sleep(settleDelay)
						err = r.Retry(ctx)
					}
					requireOK(t, err)
					requireCalls(t, b, calls...)
				}
				lost := func(verb, tag string) error { return ErrUncertain }
				if applied {
					b.after = lost
				} else {
					b.before = lost
				}
				if !errors.Is(r.Update(ctx, u), ErrUncertain) {
					t.Fatal("failure was swallowed")
				}
				b.before, b.after = nil, nil
				b.calls = nil
				switch next {
				case "omit":
					settle(r.ApplySnapshot(ctx, nil), "remove 5.anna one")
					if len(b.accounts) != 0 || len(r.users) != 0 {
						t.Fatal(b.accounts, r.users)
					}
				case "rename", "rotate":
					if next == "rename" {
						u.Username = "renamed"
					} else {
						u.Key = "rotated"
					}
					settle(r.Update(ctx, u), "remove 5.anna one", "add 5."+u.Username+" one")
					if want := (map[account]string{{"one", u.Username, u.ID}: u.Key}); !reflect.DeepEqual(b.accounts, want) {
						t.Fatalf("installed %v, want %v", b.accounts, want)
					}
				}
			}
			t.Run(fmt.Sprintf("%s/applied=%t", next, applied), func(t *testing.T) { synctest.Test(t, run) })
		}
	}
}

// Xray can answer "not found" to a Remove and still run the timed-out Add
// before it. The revoked user must not stay installed.
func TestLostAddThatRunsAfterRemoveIsRevoked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, b, u := fixture()
		u.Tags = []string{"one"}
		worker, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.RunRetries(worker)
		}()
		defer func() { stop(); <-done }()

		b.before = func(string, string) error { return ErrUncertain }
		if err := r.Update(t.Context(), u); !errors.Is(err, ErrUncertain) {
			t.Fatal(err)
		}
		b.before = nil
		revoked := domain.User{ID: u.ID, Username: u.Username}
		if err := r.Update(t.Context(), revoked); !errors.Is(err, ErrUncertain) {
			t.Errorf("revocation confirmed after one reply: %v", err)
		}
		// Another revocation right away is too early to settle it.
		if err := r.Update(t.Context(), revoked); !errors.Is(err, ErrUncertain) {
			t.Errorf("revocation confirmed without a delay: %v", err)
		}
		requireCalls(t, b, "add 5.anna one", "remove 5.anna one")
		b.mu.Lock()
		b.accounts[account{"one", u.Username, u.ID}] = u.Key // The lost add runs now.
		b.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(b.accounts) != 0 || len(r.users) != 0 {
			t.Fatalf("revoked user is still installed: %v", b.accounts)
		}
	})
}

// A long outage stretches the retry delay to 30 seconds. Once Xray answers, the
// second Remove must follow soon, because the user is offline until then.
func TestLostAddSettlesSoonAfterOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, b, u := fixture()
		u.Tags = []string{"one"}
		b.before = func(string, string) error { return ErrUncertain }
		if err := r.Update(t.Context(), u); !errors.Is(err, ErrUncertain) {
			t.Fatal(err)
		}
		worker, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.RunRetries(worker)
		}()
		defer func() { stop(); <-done }()
		time.Sleep(5 * time.Minute)
		var answered time.Time
		b.mu.Lock()
		b.before = func(verb, _ string) error {
			if answered.IsZero() {
				answered = time.Now()
			}
			if verb == "add" && time.Since(answered) > 2*settleDelay {
				t.Errorf("user restored %v after Xray answered", time.Since(answered))
			}
			return nil
		}
		b.mu.Unlock()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if len(b.accounts) != 1 {
			t.Fatalf("user was not restored: %v", b.accounts)
		}
	})
}

// Waiting for a lost add on one inbound must not delay the others.
func TestLostAddDoesNotDelayOtherTags(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, b, u := fixture()
		b.before = func(string, string) error { return ErrUncertain }
		if err := r.Update(t.Context(), u); !errors.Is(err, ErrUncertain) {
			t.Fatal(err)
		}
		b.before, b.calls = nil, nil
		if err := r.Retry(t.Context()); !errors.Is(err, ErrUncertain) {
			t.Fatal(err)
		}
		requireCalls(t, b, "remove 5.anna one", "add 5.anna two")
		time.Sleep(settleDelay)
		requireOK(t, r.Retry(t.Context()))
		requireCalls(t, b, "remove 5.anna one", "add 5.anna one")
	})
}

func TestLostRemoveReplyThenReenable(t *testing.T) {
	ctx := context.Background()
	r, b, u := fixture()
	requireOK(t, r.Update(ctx, u))
	b.after = func(verb, tag string) error { return context.DeadlineExceeded }
	if !errors.Is(r.ApplySnapshot(ctx, nil), context.DeadlineExceeded) {
		t.Fatal("lost removal reply was swallowed")
	}
	b.calls = nil
	b.after = nil
	requireOK(t, r.ApplySnapshot(ctx, []domain.User{u}))
	requireCalls(t, b, "remove 5.anna one", "add 5.anna one")
	if len(b.accounts) != 2 {
		t.Fatal(b.accounts)
	}
}

func TestPermanentAddErrorDoesNotAuthorizeRemoval(t *testing.T) {
	ctx := context.Background()
	for _, err := range []error{errors.New("validation failed"), errors.New("duplicate for other email")} {
		t.Run(err.Error(), func(t *testing.T) {
			r, b, u := fixture()
			b.before = func(verb, tag string) error { return err }
			for _, got := range []error{r.Update(ctx, u), r.Retry(ctx)} {
				if !errors.Is(got, err) {
					t.Fatalf("got %v, want %v", got, err)
				}
			}
			requireOK(t, r.ApplySnapshot(ctx, nil))
			requireCalls(t, b, "add 5.anna one", "add 5.anna two", "add 5.anna one", "add 5.anna two")
		})
	}
}

func TestRejectedTagDoesNotBlockOtherTags(t *testing.T) {
	ctx := t.Context()
	for _, tags := range [][]string{{"one", "two"}, {"two", "one"}} {
		t.Run(fmt.Sprint(tags), func(t *testing.T) {
			r, b, u := fixture()
			u.Tags = tags
			rejected := errors.New("rejected by one")
			b.before = func(_, tag string) error {
				if tag == "one" {
					return rejected
				}
				return nil
			}
			if err := r.Update(ctx, u); !errors.Is(err, rejected) {
				t.Fatalf("got %v, want %v", err, rejected)
			}
			if _, ok := b.accounts[account{"two", "anna", 5}]; !ok || len(b.accounts) != 1 {
				t.Fatalf("installed %v, want only two", b.accounts)
			}
			if !r.users[u.ID].dirty {
				t.Fatal("rejected tag was marked as applied")
			}
			// Correcting the inbound installs just the missing tag.
			b.before, b.calls = nil, nil
			requireOK(t, r.Retry(ctx))
			requireCalls(t, b, "add 5.anna one")
		})
	}
}

// A rejection must not hide a lost reply for a later tag from the retry worker.
func TestLostReplyAfterRejectedTagIsRetried(t *testing.T) {
	r, b, u := fixture()
	b.before = func(_, tag string) error {
		if tag == "one" {
			return errors.New("rejected by one")
		}
		return ErrUncertain
	}
	u.Tags = []string{"one", "two", "three"}
	if err := r.Update(t.Context(), u); !IsUncertain(err) {
		t.Fatalf("got %v, want an uncertain error", err)
	}
	requireCalls(t, b, "add 5.anna one", "add 5.anna two")
	if _, ok := r.deferred[u.ID]; !ok {
		t.Fatal("lost reply was not scheduled for retry")
	}
}

func TestWrongAccountReplyDuringRepair(t *testing.T) {
	ctx := context.Background()
	r, b, u := fixture()
	u.Tags = []string{"one"}
	b.after = func(verb, tag string) error { return ErrUncertain }
	if !errors.Is(r.Update(ctx, u), ErrUncertain) {
		t.Fatal("expected uncertain outcome")
	}
	b.after = nil
	wrongAccount := errors.New("backend error for another email")
	b.before = func(verb, tag string) error { return wrongAccount }
	if !errors.Is(r.Retry(ctx), wrongAccount) {
		t.Fatal("cleanup error for another account was accepted")
	}
	requireCalls(t, b, "add 5.anna one", "remove 5.anna one")
	if !errors.Is(r.ApplySnapshot(ctx, nil), wrongAccount) {
		t.Fatal("wrong missing reply accepted")
	}
	b.before = nil
	requireOK(t, r.Retry(ctx))
	requireCalls(t, b, "remove 5.anna one", "remove 5.anna one")
}

func TestColdSnapshotSerializesIncrementalUpdateAndHonorsCancellation(t *testing.T) {
	ctx := context.Background()
	r, b, u := fixture()
	started, release := make(chan struct{}), make(chan struct{})
	b.before = func(verb, tag string) error {
		if verb == "add" && tag == "one" {
			close(started)
			<-release
		}
		return nil
	}
	cold := make(chan error, 1)
	go func() { cold <- r.ApplySnapshot(ctx, []domain.User{u}) }()
	<-started
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := r.ApplySnapshot(canceled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked canceled snapshot returned %v", err)
	}
	revoked := make(chan error, 1)
	go func() { revoked <- r.Update(ctx, domain.User{ID: u.ID}) }()
	close(release)
	requireOK(t, <-cold)
	requireOK(t, <-revoked)
	requireCalls(t, b, "add 5.anna one", "add 5.anna two", "remove 5.anna one", "remove 5.anna two")
}

func TestCanceledInFlightMutationRetainsUnattemptedSnapshotIntent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, b, u := fixture()
	other := domain.User{ID: 1, Username: "other", Tags: []string{"three"}}
	b.after = func(verb, tag string) error {
		cancel()
		return ctx.Err()
	}
	if err := r.ApplySnapshot(ctx, []domain.User{u, other}); !errors.Is(err, context.Canceled) {
		t.Fatalf("snapshot returned %v", err)
	}
	requireCalls(t, b, "add 5.anna one")
	b.after = nil
	requireOK(t, r.Retry(context.Background()))
	requireCalls(t, b, "add 1.other three", "remove 5.anna one", "add 5.anna one", "add 5.anna two")
}

func TestPermanentRejectionAfterUncertainCleanupForgetsRemovedAccount(t *testing.T) {
	ctx := context.Background()
	r, b, u := fixture()
	u.Tags = []string{"one"}
	b.after = func(verb, tag string) error { return ErrUncertain }
	if !errors.Is(r.Update(ctx, u), ErrUncertain) {
		t.Fatal("lost first reply was swallowed")
	}
	b.after = nil
	rejected := errors.New("new credential rejected")
	b.before = func(verb, tag string) error {
		if verb == "remove" {
			b.before = func(verb, tag string) error { return rejected }
		}
		return nil
	}
	if !errors.Is(r.Retry(ctx), rejected) {
		t.Fatal("rejected replacement was confirmed")
	}
	requireCalls(t, b, "add 5.anna one", "remove 5.anna one", "add 5.anna one")
	requireOK(t, r.ApplySnapshot(ctx, nil))
	requireCalls(t, b)
}

func TestCanceledSnapshotWorkerFinishesRemainingRevocations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, b, u := fixture()
		added := []domain.User{u, {ID: 6, Username: "another", Tags: []string{"one"}}}
		requireOK(t, r.ApplySnapshot(context.Background(), added))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.after = func(string, string) error {
			b.after = nil
			cancel()
			return ctx.Err()
		}
		if err := r.ApplySnapshot(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled snapshot returned %v", err)
		}
		if _, ok := b.accounts[account{"one", "another", 6}]; !ok {
			t.Fatal("second user's removal should still be pending")
		}
		worker, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.RunRetries(worker)
		}()
		defer func() { stop(); <-done }()

		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		if len(b.accounts) != 0 || len(r.users) != 0 {
			t.Fatalf("accounts remaining after retry: %v", b.accounts)
		}
	})
}

type snapshotProbe struct {
	Backend
	entered chan uint32
	release chan struct{}
}

func (b *snapshotProbe) Add(ctx context.Context, u domain.User, _ string) error {
	b.entered <- u.ID
	select {
	case <-b.release:
		if u.ID == 0 {
			return errors.New("credential rejected")
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestLargeSnapshotWorkers(t *testing.T) {
	for _, cancelInFlight := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelInFlight), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const size = 1024
				b := &snapshotProbe{entered: make(chan uint32, size), release: make(chan struct{})}
				r := New(b, map[string]struct{}{"one": {}})
				users := make([]domain.User, size)
				for i := range users {
					users[i] = domain.User{ID: uint32(i), Tags: []string{"one"}}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- r.ApplySnapshot(ctx, users) }()
				synctest.Wait()
				if n := len(b.entered); n != 8 {
					t.Fatalf("concurrent calls = %d, want 8", n)
				}
				if cancelInFlight {
					cancel()
				} else {
					close(b.release)
				}
				err := <-done
				if cancelInFlight {
					if !errors.Is(err, context.Canceled) || len(b.entered) != 8 || len(r.deferred) != size {
						t.Fatalf("canceled snapshot: err=%v attempted=%d deferred=%d", err, len(b.entered), len(r.deferred))
					}
					return
				}
				if err == nil || len(b.entered) != size || len(r.deferred) != 0 {
					t.Fatalf("rejected snapshot: err=%v attempted=%d deferred=%d", err, len(b.entered), len(r.deferred))
				}
				for id, state := range r.users {
					if state.dirty != (id == 0) {
						t.Fatalf("user %d dirty=%v", id, state.dirty)
					}
				}
			})
		})
	}
}
