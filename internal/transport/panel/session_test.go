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

// sessionPanel drives the node over real connections, as the panel does.
type sessionPanel struct {
	*testing.T
	s     *Server
	clock *fakeClock
	ctx   context.Context
	addr  string
	ended chan struct{} // receives after each SyncUsers handler returns
}

func newSessionPanel(t *testing.T) *sessionPanel {
	t.Helper()
	s, err := New(&testBackend{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	p := &sessionPanel{T: t, s: s, clock: &fakeClock{now: time.Unix(1_000_000, 0)}, ended: make(chan struct{}, 10)}
	s.session.now = p.clock.Now
	listen, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.addr = listen.Addr().String()
	rpc := s.GRPCServer(grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		defer func() { p.ended <- struct{}{} }()
		return handler(srv, stream)
	}))
	go rpc.Serve(s.Listener(listen))
	t.Cleanup(rpc.Stop)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	p.ctx = ctx
	return p
}

func (p *sessionPanel) dial() (*grpc.ClientConn, panelpb.MarzServiceClient) {
	p.Helper()
	conn, err := grpc.NewClient(p.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		p.Fatal(err)
	}
	p.Cleanup(func() { conn.Close() })
	return conn, panelpb.NewMarzServiceClient(conn)
}

func (p *sessionPanel) poll(client panelpb.MarzServiceClient, want codes.Code) {
	p.Helper()
	if _, err := client.FetchUsersStats(p.ctx, &panelpb.Empty{}); status.Code(err) != want {
		p.Fatalf("FetchUsersStats() = %v; want %v", err, want)
	}
}

func (p *sessionPanel) snapshot(client panelpb.MarzServiceClient) {
	p.Helper()
	if _, err := client.RepopulateUsers(p.ctx, &panelpb.UsersData{}); err != nil {
		p.Fatal(err)
	}
}

func (p *sessionPanel) openStream(client panelpb.MarzServiceClient) {
	p.Helper()
	stream, err := client.SyncUsers(p.ctx)
	if err != nil {
		p.Fatal(err)
	}
	if err := stream.Send(&panelpb.UserData{User: &panelpb.User{Id: 1, Username: "u"}, Inbounds: []*panelpb.Inbound{{Tag: "one"}}}); err != nil {
		p.Fatal(err)
	}
	waitFor(p.T, func() bool {
		p.s.session.mu.Lock()
		defer p.s.session.mu.Unlock()
		return len(p.s.session.streams) > 0
	})
}

// drop closes a connection and waits until the node ends its SyncUsers stream.
func (p *sessionPanel) drop(conn *grpc.ClientConn) {
	p.Helper()
	conn.Close()
	select {
	case <-p.ended:
	case <-p.ctx.Done():
		p.Fatal("SyncUsers did not end")
	}
}

// The network can drop without closing the old connection. The panel then
// resyncs on a new one long before the keepalive ends the old stream.
func TestResyncedPanelSurvivesLateStreamClose(t *testing.T) {
	p := newSessionPanel(t)
	first, old := p.dial()
	p.snapshot(old)
	p.openStream(old)

	_, panel := p.dial()
	p.snapshot(panel)
	p.drop(first)
	p.poll(panel, codes.OK)
	p.clock.Add(staleGrace)
	p.poll(panel, codes.OK)
}

// A snapshot on the stream's own connection leaves that stream in use, so
// losing it afterwards still means lost updates.
func TestStreamLostAfterResyncOnSameConnection(t *testing.T) {
	p := newSessionPanel(t)
	conn, panel := p.dial()
	p.openStream(panel)
	p.snapshot(panel)
	p.drop(conn)

	_, stale := p.dial()
	p.poll(stale, codes.OK)
	p.clock.Add(staleGrace)
	p.poll(stale, codes.Unavailable)
}

// A grpclib panel reconnects after a short outage without noticing it. It
// keeps polling usage on the new connection and writes user updates into
// the stream of the lost one. The node must force it to resync.
func TestStalePanelStreamForcesResync(t *testing.T) {
	p := newSessionPanel(t)
	s, clock, ctx := p.s, p.clock, p.ctx
	dial, poll, snapshot, openStream := p.dial, p.poll, p.snapshot, p.openStream

	// Polls without any stream so far, as after a fresh node start.
	first, panel := dial()
	snapshot(panel)
	openStream(panel)
	clock.Add(time.Hour)
	poll(panel, codes.OK)

	// The connection carrying SyncUsers disappears.
	p.drop(first)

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
	p.drop(streamConn)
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
