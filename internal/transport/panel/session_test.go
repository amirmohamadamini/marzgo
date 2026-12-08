package panel

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"marzgo/internal/gen/panelpb"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// A grpclib panel reconnects after a short outage without noticing it. It
// keeps polling usage on the new connection and writes user updates into
// the stream of the lost one. The node must force it to resync.
func TestStalePanelStreamForcesResync(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	s, err := New(&testBackend{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.session.now = clock.Now

	listen, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := s.GRPCServer()
	go rpc.Serve(s.Listener(listen))
	t.Cleanup(rpc.Stop)
	dial := func() (*grpc.ClientConn, panelpb.MarzServiceClient) {
		t.Helper()
		conn, err := grpc.NewClient(listen.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn, panelpb.NewMarzServiceClient(conn)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	poll := func(client panelpb.MarzServiceClient, want codes.Code) {
		t.Helper()
		_, err := client.FetchUsersStats(ctx, &panelpb.Empty{})
		if status.Code(err) != want {
			t.Fatalf("FetchUsersStats() = %v; want %v", err, want)
		}
	}
	snapshot := func(client panelpb.MarzServiceClient) {
		t.Helper()
		if _, err := client.RepopulateUsers(ctx, &panelpb.UsersData{}); err != nil {
			t.Fatal(err)
		}
	}
	openStream := func(client panelpb.MarzServiceClient) {
		t.Helper()
		stream, err := client.SyncUsers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&panelpb.UserData{User: &panelpb.User{Id: 1, Username: "u"}, Inbounds: []*panelpb.Inbound{{Tag: "one"}}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool {
			s.session.mu.Lock()
			defer s.session.mu.Unlock()
			return s.session.streams > 0
		})
	}
	waitDetached := func() {
		t.Helper()
		waitFor(t, func() bool {
			s.session.mu.Lock()
			defer s.session.mu.Unlock()
			return s.session.detached
		})
	}

	// Polls without any stream so far, as after a fresh node start.
	first, panel := dial()
	snapshot(panel)
	openStream(panel)
	clock.Add(time.Hour)
	poll(panel, codes.OK)

	// The connection carrying SyncUsers disappears.
	first.Close()
	waitDetached()

	// A panel that noticed the outage resyncs within the grace period.
	_, healthy := dial()
	poll(healthy, codes.OK)
	clock.Add(staleGrace / 2)
	snapshot(healthy)
	clock.Add(staleGrace)
	poll(healthy, codes.OK)
	poll(healthy, codes.OK)

	// After the next outage the panel only keeps polling.
	streamConn, streamer := dial()
	openStream(streamer)
	_, stale := dial()
	poll(stale, codes.OK)
	streamConn.Close()
	waitDetached()
	poll(stale, codes.OK)
	clock.Add(staleGrace - time.Second)
	poll(stale, codes.OK)
	clock.Add(time.Second)
	poll(stale, codes.Unavailable)

	// Its connection is closed and new connections fail during quarantine.
	waitFor(t, func() bool {
		s.session.mu.Lock()
		defer s.session.mu.Unlock()
		return len(s.session.conns) == 0
	})
	_, refused := dial()
	short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stop()
	if _, err := refused.FetchBackends(short, &panelpb.Empty{}, grpc.WaitForReady(true)); err == nil {
		t.Fatal("connection admitted during quarantine")
	}

	// The panel's monitor saw the failure, so it reconnects and resyncs.
	clock.Add(quarantine)
	_, resynced := dial()
	snapshot(resynced)
	clock.Add(time.Hour)
	poll(resynced, codes.OK)
	poll(resynced, codes.OK)
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
