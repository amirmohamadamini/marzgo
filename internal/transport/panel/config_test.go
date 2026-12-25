package panel

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/gen/panelpb"
	"marzgo/internal/service/reconcile"
)

type lifecycleBackend struct {
	testBackend
	restart func(context.Context, string, func([]string) error) error
	logs    func(context.Context, bool, func(string) error) error
}

func (b *lifecycleBackend) StreamLogs(ctx context.Context, include bool, send func(string) error) error {
	return b.logs(ctx, include, send)
}

func (*lifecycleBackend) Inventory() *panelpb.Backend { return inventory()[0] }
func (*lifecycleBackend) ReadConfig() (string, error) { return "{\n}\n", nil }
func (*lifecycleBackend) Config() string              { return "{\"log\": {}, // comment\n\"inbounds\": []}" }
func (*lifecycleBackend) Running() bool               { return true }
func (b *lifecycleBackend) Restart(ctx context.Context, cfg string, replay func([]string) error) error {
	return b.restart(ctx, cfg, replay)
}

func TestNamedBackendLifecycle(t *testing.T) {
	s, err := New(&lifecycleBackend{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	req := &panelpb.Backend{Name: "xray"}
	config, err := s.FetchBackendConfig(ctx, req)
	if err != nil || config.GetConfiguration() != "{\n}\n" || config.GetConfigFormat() != panelpb.ConfigFormat_JSON {
		t.Fatalf("FetchBackendConfig = %v, %v", config, err)
	}
	stats, err := s.GetBackendStats(ctx, req)
	if err != nil || !stats.GetRunning() {
		t.Fatalf("GetBackendStats = %v, %v", stats, err)
	}
	absent := &panelpb.Backend{Name: "absent"}
	_, configErr := s.FetchBackendConfig(ctx, absent)
	_, statsErr := s.GetBackendStats(ctx, absent)
	_, restartErr := s.RestartBackend(ctx, &panelpb.RestartBackendRequest{BackendName: "absent"})
	for _, err := range []error{configErr, statsErr, restartErr} {
		if s := status.Convert(err); s.Code() != codes.NotFound || s.Message() != "Unknown backend 'absent'" {
			t.Fatal(err)
		}
	}
}

func TestCanceledRestartFinishesReplayBeforeSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &lifecycleBackend{}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		users := &panelpb.UsersData{UsersData: []*panelpb.UserData{user(1, "one")}}
		if _, err := s.RepopulateUsers(t.Context(), users); err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{})
		allowReplay := make(chan struct{})
		b.restart = func(ctx context.Context, config string, replay func([]string) error) error {
			close(entered)
			<-allowReplay
			if err := ctx.Err(); err != nil {
				return err
			}
			return replay([]string{"one"})
		}
		ctx, cancel := context.WithCancel(t.Context())
		restarted := make(chan error, 1)
		go func() {
			_, err := s.RestartBackend(ctx, &panelpb.RestartBackendRequest{BackendName: "xray"})
			restarted <- err
		}()
		<-entered
		cancel()
		users.UsersData = append(users.UsersData, user(2, "one"))
		applied := make(chan error, 1)
		go func() {
			_, err := s.RepopulateUsers(t.Context(), users)
			applied <- err
		}()
		synctest.Wait()
		select {
		case <-applied:
			t.Fatal("snapshot completed before replay")
		default:
		}
		close(allowReplay)
		if err := <-restarted; status.Code(err) != codes.Canceled {
			t.Fatalf("restart = %v", err)
		}
		if err := <-applied; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(b.adds, []uint32{1, 1, 2}) {
			t.Fatalf("initial, replay, then new account expected; got %v", b.adds)
		}
	})
}

func TestFailedCandidateReplaysDesiredUsersOnRollback(t *testing.T) {
	b := &lifecycleBackend{}
	s, err := New(b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	users := &panelpb.UsersData{UsersData: []*panelpb.UserData{user(1, "one"), user(2, "one")}}
	if _, err := s.RepopulateUsers(ctx, users); err != nil {
		t.Fatal(err)
	}
	b.restart = func(_ context.Context, config string, replay func([]string) error) error {
		if config != "candidate" {
			t.Fatalf("unexpected config %q", config)
		}
		b.fail = map[uint32]error{2: errors.New("credential rejected")}
		candidateErr := replay([]string{"one"})
		delete(b.fail, 2)
		if candidateErr == nil {
			t.Fatal("acknowledged failed candidate replay")
		}
		if err := replay([]string{"one"}); err != nil {
			t.Fatal(err)
		}
		return candidateErr
	}
	req := &panelpb.RestartBackendRequest{BackendName: "xray", Config: &panelpb.BackendConfig{Configuration: "candidate"}}
	if response, err := s.RestartBackend(ctx, req); response != nil || status.Code(err) != codes.Unknown {
		t.Fatalf("failed candidate returned %v, %v", response, err)
	}
	if _, err := s.RepopulateUsers(ctx, users); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(b.adds, []uint32{1, 2, 1, 2, 1, 2}) {
		t.Fatalf("expected initial, candidate and rollback adds; got %v", b.adds)
	}
}

func TestUncertainUserKeepsServingGeneration(t *testing.T) {
	b := &lifecycleBackend{testBackend: testBackend{fail: map[uint32]error{2: reconcile.ErrUncertain}}}
	s, err := New(b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	healthy := user(1, "one")
	if _, err := s.RepopulateUsers(ctx, &panelpb.UsersData{UsersData: []*panelpb.UserData{healthy, user(2, "one")}}); err == nil {
		t.Fatal("lost acknowledgement was swallowed")
	}
	calls := 0
	b.restart = func(_ context.Context, config string, replay func([]string) error) error {
		calls++
		return replay([]string{"one"})
	}
	req := &panelpb.RestartBackendRequest{BackendName: "xray", Config: &panelpb.BackendConfig{Configuration: "candidate"}}
	if response, err := s.RestartBackend(ctx, req); response != nil || status.Code(err) != codes.Unknown || calls != 0 {
		t.Fatalf("unresolved user permitted replacing serving backend: response=%v err=%v calls=%d", response, err, calls)
	}
	// An authoritative snapshot withdraws the bad user. The healthy account
	// stays installed, and the next restart can replay it normally.
	if _, err := s.RepopulateUsers(ctx, &panelpb.UsersData{UsersData: []*panelpb.UserData{healthy}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestartBackend(ctx, req); err != nil || calls != 1 || !slices.Equal(b.adds, []uint32{1, 2, 1}) {
		t.Fatalf("corrected snapshot restart err=%v calls=%d adds=%v", err, calls, b.adds)
	}
}

// The restart button must work when Xray is alive but no longer answers.
// The dashboard has no such button: it can only save the full config, which it
// reformats first.
func TestPlainRestartResolvesUncertainUsers(t *testing.T) {
	for _, config := range []string{"", "{\n    \"inbounds\": [],\n    \"log\": {}\n}"} {
		t.Run(config, func(t *testing.T) { testPlainRestart(t, config) })
	}
}

func testPlainRestart(t *testing.T, unchanged string) {
	b := &lifecycleBackend{testBackend: testBackend{fail: map[uint32]error{2: reconcile.ErrUncertain, 3: reconcile.ErrUncertain}}}
	s, err := New(b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	users := []*panelpb.UserData{user(1, "one"), user(2, "one"), user(3, "one")}
	if _, err := s.RepopulateUsers(ctx, &panelpb.UsersData{UsersData: users}); err == nil {
		t.Fatal("lost acknowledgement was swallowed")
	}
	b.restart = func(_ context.Context, config string, replay func([]string) error) error {
		if config != unchanged {
			t.Fatalf("unexpected config %q", config)
		}
		b.adds, b.fail = nil, nil // A new process answers and has no dynamic accounts.
		return replay([]string{"one"})
	}
	edited := &panelpb.RestartBackendRequest{BackendName: "xray", Config: &panelpb.BackendConfig{Configuration: `{"log": {}, "inbounds": [{}]}`}}
	if _, err := s.RestartBackend(ctx, edited); status.Code(err) != codes.Unknown || len(b.adds) != 3 {
		t.Fatalf("an edited config skipped the unresolved check: err=%v adds=%v", err, b.adds)
	}
	same := &panelpb.RestartBackendRequest{BackendName: "xray", Config: &panelpb.BackendConfig{Configuration: unchanged}}
	if _, err := s.RestartBackend(ctx, same); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(b.adds, []uint32{1, 2, 3}) {
		t.Fatalf("restored users %v, want all of them from saved intent", b.adds)
	}
	// Every user is settled, so a config save is allowed again.
	b.restart = func(_ context.Context, _ string, replay func([]string) error) error { return replay([]string{"one"}) }
	req := &panelpb.RestartBackendRequest{BackendName: "xray", Config: &panelpb.BackendConfig{Configuration: "candidate"}}
	if _, err := s.RestartBackend(ctx, req); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedUserAllowsConfigSave(t *testing.T) {
	b := &lifecycleBackend{testBackend: testBackend{fail: map[uint32]error{2: errors.New("invalid credential")}}}
	s, err := New(b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	users := &panelpb.UsersData{UsersData: []*panelpb.UserData{user(2, "one"), user(1, "one")}}
	if _, err := s.RepopulateUsers(t.Context(), users); err == nil {
		t.Fatal("accepted invalid credential")
	}
	b.restart = func(_ context.Context, _ string, replay func([]string) error) error {
		return replay([]string{"one"})
	}
	req := &panelpb.RestartBackendRequest{BackendName: "xray", Config: &panelpb.BackendConfig{Configuration: "candidate"}}
	if _, err := s.RestartBackend(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(b.adds, []uint32{2, 1, 1, 2}) {
		t.Fatalf("expected both users to be attempted on both generations, got %v", b.adds)
	}
}

func TestFailedReplayStopsBeforeNextUser(t *testing.T) {
	b := &lifecycleBackend{}
	s, err := New(b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if _, err := s.RepopulateUsers(ctx, &panelpb.UsersData{UsersData: []*panelpb.UserData{user(1, "one"), user(2, "one")}}); err != nil {
		t.Fatal(err)
	}
	b.restart = func(_ context.Context, config string, replay func([]string) error) error {
		b.fail = map[uint32]error{1: errors.New("backend unavailable")}
		err := replay([]string{"one"})
		delete(b.fail, 1)
		if restore := replay([]string{"one"}); restore != nil {
			t.Fatal(restore)
		}
		return err
	}
	_, err = s.RestartBackend(ctx, &panelpb.RestartBackendRequest{BackendName: "xray"})
	if status.Code(err) != codes.Unknown || !slices.Equal(b.adds, []uint32{1, 2, 1, 1, 2}) {
		t.Fatalf("failed candidate must stop before second user: err=%v adds=%v", err, b.adds)
	}
}
