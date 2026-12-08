package panel

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"marzgo/internal/domain"
	"marzgo/internal/gen/panelpb"
	"marzgo/internal/service/reconcile"
)

type testBackend struct {
	Backend
	item *panelpb.Backend
	adds []uint32
	fail map[uint32]error
}

func (b *testBackend) Inventory() *panelpb.Backend {
	if b.item == nil {
		return inventory()[0]
	}
	return proto.CloneOf(b.item)
}

func (b *testBackend) Add(_ context.Context, u domain.User, _ string) error {
	b.adds = append(b.adds, u.ID)
	err := b.fail[u.ID]
	if errors.Is(err, reconcile.ErrUncertain) {
		delete(b.fail, u.ID)
	}
	return err
}

func (*testBackend) Remove(context.Context, domain.User, string) error { return nil }

func (*testBackend) Usage(context.Context) (map[uint32]uint64, error) { return nil, nil }

type shutdownBackend struct {
	testBackend
	retryStarted chan struct{}
	releaseRetry chan struct{}
}

func (b *shutdownBackend) Add(ctx context.Context, u domain.User, tag string) error {
	if err := b.testBackend.Add(ctx, u, tag); err != nil {
		return err
	}
	close(b.retryStarted)
	<-b.releaseRetry
	return ctx.Err()
}

func inventory() []*panelpb.Backend {
	return []*panelpb.Backend{{
		Name: "xray", Type: proto.String("xray"), Version: proto.String(""),
		Inbounds: []*panelpb.Inbound{{Tag: "one", Config: proto.String(`{ "protocol": "vless" }`)}},
	}}
}

func TestInventoryIsImmutableAndPreservesPresence(t *testing.T) {
	items := inventory()
	want := proto.CloneOf(&panelpb.BackendsResponse{Backends: items})
	s, err := New(&testBackend{item: items[0]})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for range 2 {
		got, err := s.FetchBackends(context.Background(), &panelpb.Empty{})
		if err != nil || !proto.Equal(got, want) {
			t.Fatalf("FetchBackends() = %v, %v; want %v", got, err, want)
		}
		got.Backends[0].Inbounds[0].Config = nil
	}
}

func TestInvalidInventory(t *testing.T) {
	for _, item := range []*panelpb.Backend{
		{}, {Name: "x", Inbounds: []*panelpb.Inbound{nil}}, {Name: "x", Inbounds: append(inventory()[0].Inbounds, inventory()[0].Inbounds...)},
	} {
		if s, err := New(&testBackend{item: item}); err == nil {
			s.Close()
			t.Fatalf("accepted inventory %v", item)
		}
	}
	for _, cfg := range []string{"", "{}", `{"protocol":false}`, `{"Protocol":"vless"}`, `{"protocol":""}`} {
		items := inventory()
		items[0].Inbounds[0].Config = &cfg
		if s, err := New(&testBackend{item: items[0]}); err == nil {
			s.Close()
			t.Fatalf("accepted config %q", cfg)
		}
	}
}

type testStream struct {
	grpc.ClientStreamingServer[panelpb.UserData, panelpb.Empty]
	items  []*panelpb.UserData
	closed bool
}

func (*testStream) Context() context.Context { return context.Background() }

func (s *testStream) Recv() (*panelpb.UserData, error) {
	if len(s.items) == 0 {
		return nil, io.EOF
	}
	item := s.items[0]
	s.items = s.items[1:]
	return item, nil
}

func (s *testStream) SendAndClose(*panelpb.Empty) error {
	s.closed = true
	return nil
}

func user(id uint32, tag string) *panelpb.UserData {
	return &panelpb.UserData{User: &panelpb.User{Id: id}, Inbounds: []*panelpb.Inbound{{Tag: tag}}}
}

func TestStreamDefersLostReplyAndReadsThroughHalfClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &testBackend{fail: map[uint32]error{1: reconcile.ErrUncertain}}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		stream := &testStream{items: []*panelpb.UserData{user(1, "one"), user(2, "one")}}
		if err := s.SyncUsers(stream); err != nil || !stream.closed {
			t.Fatalf("SyncUsers returned %v, closed %v", err, stream.closed)
		}
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		s.Close()
		if !slices.Equal(b.adds, []uint32{1, 2, 1}) {
			t.Fatal(b.adds)
		}
	})
}

func TestStreamKeepsApplyingUpdatesAfterRejectedUser(t *testing.T) {
	b := &testBackend{fail: map[uint32]error{2: errors.New("invalid account")}}
	s, err := New(b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stream := &testStream{items: []*panelpb.UserData{
		user(1, "retired-tag"), user(2, "one"), user(3, "one"), user(2, "one"),
	}}
	if err := s.SyncUsers(stream); err != nil || !stream.closed {
		t.Fatalf("SyncUsers returned %v, closed %v", err, stream.closed)
	}
	if !slices.Equal(b.adds, []uint32{2, 3, 2}) {
		t.Fatalf("backend add attempts: %v", b.adds)
	}
}

func TestSnapshotRetriesOnlyUncertainUsersAfterMixedFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &testBackend{fail: map[uint32]error{1: errors.New("invalid credential"), 2: reconcile.ErrUncertain}}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_, err = s.RepopulateUsers(context.Background(), &panelpb.UsersData{UsersData: []*panelpb.UserData{user(1, "one"), user(2, "one")}})
		if status.Code(err) != codes.Unknown || status.Convert(err).Message() != "Internal Server Error" {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		s.Close()
		if !slices.Equal(b.adds, []uint32{1, 2, 2}) {
			t.Fatal(b.adds)
		}
	})
}

func TestConcurrentCloseJoinsInFlightRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &shutdownBackend{
			testBackend:  testBackend{fail: map[uint32]error{1: reconcile.ErrUncertain}},
			retryStarted: make(chan struct{}),
			releaseRetry: make(chan struct{}),
		}
		s, err := New(b)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.SyncUsers(&testStream{items: []*panelpb.UserData{user(1, "one")}}); err != nil {
			t.Fatal(err)
		}
		<-b.retryStarted

		closed := make(chan struct{}, 2)
		for range cap(closed) {
			go func() {
				s.Close()
				closed <- struct{}{}
			}()
		}
		<-s.ctx.Done()
		synctest.Wait()
		if len(closed) != 0 {
			t.Error("Close returned before the retry finished")
		}
		close(b.releaseRetry)
		for range cap(closed) {
			<-closed
		}
	})
}

func TestInvalidSnapshotLeavesBackendUntouched(t *testing.T) {
	b := &testBackend{}
	s, err := New(b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.RepopulateUsers(context.Background(), &panelpb.UsersData{UsersData: []*panelpb.UserData{user(1, "one"), user(2, "z"), user(3, "x'\n")}})
	if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != `Unknown inbound tags: ["x'\n", 'z']` || len(b.adds) != 0 {
		t.Fatalf("got %v after calls %v", err, b.adds)
	}
}

// A panel user snapshot can grow past grpc-go's default 4 MiB receive limit.
func TestLargePanelSnapshot(t *testing.T) {
	b := &testBackend{}
	s, err := New(b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	client := statsClient(t, s)
	data := user(1, "one")
	data.User.Key = strings.Repeat("x", 4<<20)
	if _, err := client.RepopulateUsers(t.Context(), &panelpb.UsersData{UsersData: []*panelpb.UserData{data}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(b.adds, []uint32{1}) {
		t.Fatalf("large snapshot was not applied: %v", b.adds)
	}
}
