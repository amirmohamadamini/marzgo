package panel

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"marzgo/internal/domain"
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
	return newSessionPanelWith(t, &testBackend{})
}

func newSessionPanelWith(t *testing.T, backend Backend) *sessionPanel {
	t.Helper()
	s, err := New(backend)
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

func (p *sessionPanel) openStream(client panelpb.MarzServiceClient) panelpb.MarzService_SyncUsersClient {
	p.Helper()
	open := p.streams()
	stream, err := client.SyncUsers(p.ctx)
	if err != nil {
		p.Fatal(err)
	}
	p.send(stream, user(1, "one"))
	waitFor(p.T, func() bool { return p.streams() > open })
	return stream
}

func (p *sessionPanel) streams() int {
	p.s.session.mu.Lock()
	defer p.s.session.mu.Unlock()
	return len(p.s.session.streams)
}

func (p *sessionPanel) uploads() int {
	p.s.session.mu.Lock()
	defer p.s.session.mu.Unlock()
	return len(p.s.session.uploads)
}

func (p *sessionPanel) send(stream panelpb.MarzService_SyncUsersClient, data *panelpb.UserData) {
	p.Helper()
	if err := stream.Send(data); err != nil {
		p.Fatal(err)
	}
}

// memberBackend records which users are installed.
type memberBackend struct {
	testBackend
	mu    sync.Mutex
	users map[uint32]bool
}

func (b *memberBackend) set(id uint32, installed bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.users[id] = installed
	return nil
}

func (b *memberBackend) has(id uint32) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.users[id]
}

func (b *memberBackend) Add(_ context.Context, u domain.User, _ string) error {
	return b.set(u.ID, true)
}

func (b *memberBackend) Remove(_ context.Context, u domain.User, _ string) error {
	return b.set(u.ID, false)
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

// The grpclib panel can open a second stream after it reconnected silently.
// The updates it wrote to the first stream are still lost.
func TestSecondStreamDoesNotHideLostUpdates(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("opened after the loss=%t", late), func(t *testing.T) {
			p := newSessionPanel(t)
			conn, first := p.dial()
			p.snapshot(first)
			p.openStream(first)
			_, panel := p.dial()
			if late {
				p.drop(conn)
				p.openStream(panel)
			} else {
				p.openStream(panel)
				p.drop(conn)
			}
			p.poll(panel, codes.OK)
			p.clock.Add(staleGrace)
			p.poll(panel, codes.Unavailable)
		})
	}
}

// An update of a lost connection can still wait for the lock when the panel
// resyncs on a new connection. It is older than the snapshot.
func TestResyncCancelsWaitingUpdatesOfOlderConnection(t *testing.T) {
	b := &memberBackend{users: make(map[uint32]bool)}
	p := newSessionPanelWith(t, b)
	_, old := p.dial()
	stream := p.openStream(old)
	waitFor(t, func() bool { return b.has(1) })

	// A backend restart holds the lock.
	locked, release := make(chan struct{}), make(chan struct{})
	restarted := make(chan error, 1)
	yes := func() bool { return true }
	go func() {
		restarted <- p.s.users.Restart(p.ctx, p.ctx, yes, yes, func(context.Context, func([]string) error) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	p.send(stream, user(2, "one"))

	_, panel := p.dial()
	synced := make(chan error, 1)
	go func() {
		_, err := panel.RepopulateUsers(p.ctx, &panelpb.UsersData{UsersData: []*panelpb.UserData{user(3, "one")}})
		synced <- err
	}()
	waitFor(t, func() bool { return p.streams() == 0 })
	close(release)
	for _, done := range []chan error{restarted, synced} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	ended := false
	waitFor(t, func() bool {
		select {
		case <-p.ended:
			ended = true
		default:
		}
		return ended || b.has(2)
	})
	if b.has(1) || b.has(2) || !b.has(3) {
		t.Fatalf("installed after resync: %v", b.users)
	}

	// The stream of the snapshot's own connection stays in use.
	current := p.openStream(panel)
	if _, err := panel.RepopulateUsers(p.ctx, &panelpb.UsersData{}); err != nil {
		t.Fatal(err)
	}
	p.send(current, user(4, "one"))
	waitFor(t, func() bool { return b.has(4) })
}

// The panel read the snapshot before it changed the users, but the upload is
// complete only afterwards.
func TestSlowSnapshotDoesNotUndoNewerUpdates(t *testing.T) {
	b := &memberBackend{users: make(map[uint32]bool)}
	p := newSessionPanelWith(t, b)
	_, older := p.dial()
	lost := p.openStream(older)
	conn, panel := p.dial()
	stream := p.openStream(panel)
	waitFor(t, func() bool { return b.has(1) })

	upload, err := conn.NewStream(p.ctx, &grpc.StreamDesc{ClientStreams: true}, panelpb.MarzService_RepopulateUsers_FullMethodName)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return p.uploads() == 1 })
	p.send(stream, &panelpb.UserData{User: &panelpb.User{Id: 1}})
	p.send(stream, user(3, "one"))
	// A connection that the panel gave up delivers only old updates.
	p.send(lost, user(4, "one"))
	waitFor(t, func() bool { return !b.has(1) && b.has(3) && b.has(4) })

	if err := upload.SendMsg(&panelpb.UsersData{UsersData: []*panelpb.UserData{user(1, "one"), user(2, "one")}}); err != nil {
		t.Fatal(err)
	}
	if err := upload.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if err := upload.RecvMsg(new(panelpb.Empty)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[uint32]bool{1: false, 2: true, 3: true, 4: false} {
		if b.has(id) != want {
			t.Errorf("user %d installed=%t, want %t", id, !want, want)
		}
	}
	waitFor(t, func() bool { return p.uploads() == 0 })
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
