package panel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// restartBackend accepts every config save.
type restartBackend struct{ memberBackend }

func (*restartBackend) Running() bool  { return true }
func (*restartBackend) Config() string { return "{}" }
func (*restartBackend) Restart(_ context.Context, config string, replay func([]string) error) error {
	if config == "bad" {
		return errors.New("rejected config")
	}
	return replay([]string{"one"})
}

func newSavingPanel(t *testing.T) (*sessionPanel, *restartBackend) {
	t.Helper()
	b := &restartBackend{memberBackend{users: make(map[uint32]bool)}}
	return newSessionPanelWith(t, b), b
}

func (p *sessionPanel) restart(client panelpb.MarzServiceClient, config string, want codes.Code) {
	p.Helper()
	_, err := client.RestartBackend(p.ctx, &panelpb.RestartBackendRequest{
		BackendName: "xray", Config: &panelpb.BackendConfig{Configuration: config},
	})
	if status.Code(err) != want {
		p.Fatalf("RestartBackend(%q) = %v; want %v", config, err, want)
	}
}

func (p *sessionPanel) fetch(client panelpb.MarzServiceClient) {
	p.Helper()
	if _, err := client.FetchBackends(p.ctx, &panelpb.Empty{}); err != nil {
		p.Fatal(err)
	}
}

// resync makes the calls of the panel's monitor.
func (p *sessionPanel) resync(client panelpb.MarzServiceClient, users ...*panelpb.UserData) {
	p.Helper()
	p.fetch(client)
	if _, err := client.RepopulateUsers(p.ctx, &panelpb.UsersData{UsersData: users}); err != nil {
		p.Fatal(err)
	}
}

func (p *sessionPanel) save(client panelpb.MarzServiceClient, users ...*panelpb.UserData) {
	p.Helper()
	p.restart(client, "{}", codes.OK)
	p.resync(client, users...)
}

// pollThrough polls usage twice, longer apart than the grace period. It
// expects the second poll to be refused if the panel must resync.
func (p *sessionPanel) pollThrough(client panelpb.MarzServiceClient, want codes.Code) {
	p.Helper()
	p.poll(client, codes.OK)
	p.clock.Add(staleGrace)
	p.poll(client, want)
}

// upload starts a snapshot call and leaves its body unfinished.
func (p *sessionPanel) upload(conn *grpc.ClientConn) grpc.ClientStream {
	p.Helper()
	open := p.uploads()
	stream, err := conn.NewStream(p.ctx, &grpc.StreamDesc{ClientStreams: true}, panelpb.MarzService_RepopulateUsers_FullMethodName)
	if err != nil {
		p.Fatal(err)
	}
	waitFor(p.T, func() bool { return p.uploads() == open+1 })
	return stream
}

func (p *sessionPanel) finish(upload grpc.ClientStream, want codes.Code, users ...*panelpb.UserData) {
	p.Helper()
	// A refused call can end before its body is sent.
	if err := upload.SendMsg(&panelpb.UsersData{UsersData: users}); err != nil && err != io.EOF {
		p.Fatal(err)
	}
	if err := upload.CloseSend(); err != nil {
		p.Fatal(err)
	}
	if err := upload.RecvMsg(new(panelpb.Empty)); status.Code(err) != want {
		p.Fatalf("RepopulateUsers = %v; want %v", err, want)
	}
	waitFor(p.T, func() bool { return p.uploads() == 0 })
}

// The panel does not open a new SyncUsers stream after a config save, so the
// snapshot of the save must not hide that the stream was lost.
func TestConfigSaveDoesNotHideLostStream(t *testing.T) {
	for _, seen := range []bool{true, false} {
		t.Run(fmt.Sprintf("node saw the loss=%t", seen), func(t *testing.T) {
			p, _ := newSavingPanel(t)
			conn, first := p.dial()
			p.resync(first)
			p.openStream(first)
			if seen {
				p.drop(conn)
			}
			_, panel := p.dial()
			p.poll(panel, codes.OK)
			p.save(panel)
			p.save(panel)
			p.pollThrough(panel, codes.Unavailable)

			// The monitor saw the refusal and resyncs.
			p.clock.Add(quarantine)
			_, panel = p.dial()
			p.resync(panel)
			p.pollThrough(panel, codes.OK)
			p.pollThrough(panel, codes.OK)
		})
	}
}

// After a node restart, a save can come before the monitor's resync. The panel
// then considers itself in sync and never opens a stream to the new process.
func TestConfigSaveIsNotFirstResync(t *testing.T) {
	p, _ := newSavingPanel(t)
	_, panel := p.dial()
	p.save(panel)
	p.pollThrough(panel, codes.Unavailable)
}

func TestConfigSaveKeepsHealthySession(t *testing.T) {
	for _, streaming := range []bool{true, false} { // grpclib opens the stream with its first update.
		t.Run(fmt.Sprintf("stream open=%t", streaming), func(t *testing.T) {
			p, b := newSavingPanel(t)
			_, old := p.dial()
			p.resync(old)
			p.openStream(old)
			// The monitor resyncs before the node sees the old connection end.
			_, panel := p.dial()
			p.resync(panel)
			var stream panelpb.MarzService_SyncUsersClient
			if streaming {
				stream = p.openStream(panel)
			}
			p.save(panel)
			p.pollThrough(panel, codes.OK)
			p.restart(panel, "bad", codes.Unknown)
			p.save(panel)
			p.pollThrough(panel, codes.OK)
			if !streaming {
				stream = p.openStream(panel)
			}
			p.send(stream, user(5, "one"))
			waitFor(t, func() bool { return b.has(5) })
			p.pollThrough(panel, codes.OK)
		})
	}
}

// Newer versions of the Marzneshin fork end their stream between the restart
// and the snapshot of a save, and open a new one afterwards.
func TestConfigSaveThatReopensStream(t *testing.T) {
	setup := func(t *testing.T) (*sessionPanel, *grpc.ClientConn, panelpb.MarzServiceClient) {
		p, _ := newSavingPanel(t)
		conn, panel := p.dial()
		p.resync(panel)
		return p, conn, panel
	}
	open := func(p *sessionPanel, panel panelpb.MarzServiceClient) context.CancelFunc {
		before := p.streams()
		ctx, cancel := context.WithCancel(p.ctx)
		stream, err := panel.SyncUsers(ctx)
		if err != nil {
			p.Fatal(err)
		}
		p.send(stream, user(1, "one"))
		waitFor(p.T, func() bool { return p.streams() > before })
		return cancel
	}
	save := func(p *sessionPanel, panel panelpb.MarzServiceClient, end context.CancelFunc) {
		p.restart(panel, "{}", codes.OK)
		end() // The next calls do not wait for the node to see this.
		p.resync(panel)
	}
	t.Run("healthy", func(t *testing.T) {
		p, _, panel := setup(t)
		for range 3 {
			save(p, panel, open(p, panel))
			<-p.ended
			p.pollThrough(panel, codes.OK)
		}
	})
	t.Run("connection lost afterwards", func(t *testing.T) {
		p, conn, panel := setup(t)
		save(p, panel, open(p, panel))
		<-p.ended
		p.openStream(panel)
		p.drop(conn)
		_, panel = p.dial()
		p.save(panel)
		p.pollThrough(panel, codes.Unavailable)
	})
	t.Run("connection lost before", func(t *testing.T) {
		p, conn, panel := setup(t)
		p.openStream(panel)
		p.drop(conn)
		_, panel = p.dial()
		save(p, panel, open(p, panel))
		<-p.ended
		p.pollThrough(panel, codes.Unavailable)
	})
	t.Run("stream ended before the save", func(t *testing.T) {
		p, _, panel := setup(t)
		open(p, panel)()
		<-p.ended
		p.save(panel)
		p.pollThrough(panel, codes.Unavailable)
	})
}

// After a failed save, the monitor resyncs on the same connection and opens a
// new stream. No trace of the save may turn that resync into a save.
func TestResyncAfterFailedConfigSave(t *testing.T) {
	for name, fail := range map[string]func(*sessionPanel, *grpc.ClientConn, panelpb.MarzServiceClient){
		"rejected": func(p *sessionPanel, _ *grpc.ClientConn, panel panelpb.MarzServiceClient) {
			p.restart(panel, "bad", codes.Unknown)
		},
		"timed out in the reply": func(p *sessionPanel, _ *grpc.ClientConn, panel panelpb.MarzServiceClient) {
			p.restart(panel, "{}", codes.OK)
			p.clock.Add(saveDeadline)
		},
		"failed after FetchBackends": func(p *sessionPanel, _ *grpc.ClientConn, panel panelpb.MarzServiceClient) {
			p.restart(panel, "{}", codes.OK)
			p.fetch(panel)
		},
		"timed out in the snapshot": func(p *sessionPanel, conn *grpc.ClientConn, panel panelpb.MarzServiceClient) {
			p.restart(panel, "{}", codes.OK)
			p.fetch(panel)
			ctx, cancel := context.WithCancel(p.ctx)
			if _, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true}, panelpb.MarzService_RepopulateUsers_FullMethodName); err != nil {
				p.Fatal(err)
			}
			waitFor(p.T, func() bool { return p.uploads() == 1 })
			cancel()
			waitFor(p.T, func() bool { return p.uploads() == 0 })
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := newSavingPanel(t)
			lost, first := p.dial()
			p.resync(first)
			p.openStream(first)
			p.drop(lost)
			conn, panel := p.dial()
			fail(p, conn, panel)
			p.resync(panel)
			p.pollThrough(panel, codes.OK)
		})
	}
}

// Two admins can save at the same time.
func TestOverlappingConfigSaves(t *testing.T) {
	p, _ := newSavingPanel(t)
	lost, first := p.dial()
	p.resync(first)
	p.openStream(first)
	p.drop(lost)
	_, panel := p.dial()
	p.restart(panel, "{}", codes.OK)
	p.fetch(panel)
	p.restart(panel, "{}", codes.OK)
	p.snapshot(panel)
	p.fetch(panel)
	p.snapshot(panel)
	p.pollThrough(panel, codes.Unavailable)
}

// A save that lost its connection must not turn the resync on the next one
// into a save.
func TestResyncAfterSaveOnLostConnection(t *testing.T) {
	p, _ := newSavingPanel(t)
	conn, first := p.dial()
	p.resync(first)
	p.openStream(first)
	p.restart(first, "{}", codes.OK)
	p.drop(conn)
	_, panel := p.dial()
	p.resync(panel)
	p.pollThrough(panel, codes.OK)
}

// A RestartBackend call that arrives late on an older connection must not hide
// that the current connection is saving a config.
func TestLateRestartDoesNotHideConfigSave(t *testing.T) {
	p, _ := newSavingPanel(t)
	_, old := p.dial()
	p.resync(old)
	_, panel := p.dial()
	p.resync(panel)
	if _, err := p.openStream(panel).CloseAndRecv(); err != nil { // The stream is lost, the connection is not.
		t.Fatal(err)
	}
	p.restart(panel, "{}", codes.OK)
	p.restart(old, "{}", codes.OK)
	p.resync(panel)
	p.pollThrough(panel, codes.Unavailable)
}

// A network outage can deliver calls of a connection long after the panel
// replaced it.
func TestLateCallOfOldConnection(t *testing.T) {
	revoked := user(7, "one")
	for name, send := range map[string]func(*sessionPanel, panelpb.MarzServiceClient) error{
		"snapshot": func(p *sessionPanel, old panelpb.MarzServiceClient) error {
			_, err := old.RepopulateUsers(p.ctx, &panelpb.UsersData{UsersData: []*panelpb.UserData{revoked}})
			return err
		},
		"stream": func(p *sessionPanel, old panelpb.MarzServiceClient) error {
			stream, err := old.SyncUsers(p.ctx)
			if err != nil {
				p.Fatal(err)
			}
			if err := stream.Send(revoked); err != nil && err != io.EOF {
				p.Fatal(err)
			}
			_, err = stream.CloseAndRecv()
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, b := newSavingPanel(t)
			oldConn, old := p.dial()
			p.resync(old, revoked)
			_, panel := p.dial()
			p.resync(panel) // The user was revoked in between.
			stream := p.openStream(panel)

			if err := send(p, old); status.Code(err) != codes.Unavailable {
				t.Errorf("late call returned %v", err)
			}
			if b.has(7) {
				t.Fatal("restored a revoked user")
			}
			// The end of the old connection does not detach the panel.
			oldConn.Close()
			p.pollThrough(panel, codes.OK)

			// The live stream and later snapshots of its connection keep working.
			p.send(stream, user(3, "one"))
			waitFor(t, func() bool { return b.has(3) })
			p.resync(panel, user(1, "one"))
			p.send(stream, user(4, "one"))
			waitFor(t, func() bool { return b.has(1) && !b.has(3) && b.has(4) })
		})
	}
}

// A refused call leaves a detached session detached.
func TestLateCallDoesNotRepairLostStream(t *testing.T) {
	p, _ := newSavingPanel(t)
	_, old := p.dial()
	p.resync(old)
	conn, panel := p.dial()
	p.resync(panel)
	p.openStream(panel)
	p.drop(conn)
	_, panel = p.dial()
	p.poll(panel, codes.OK)
	if _, err := old.RepopulateUsers(p.ctx, &panelpb.UsersData{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("late snapshot = %v", err)
	}
	p.clock.Add(staleGrace)
	p.poll(panel, codes.Unavailable)
}

// The panel already gave up the old connection when it starts to send, so an
// older snapshot must not overtake a slow one. An upload that the old
// connection began earlier is refused too.
func TestLateSnapshotDuringUpload(t *testing.T) {
	p, b := newSavingPanel(t)
	oldConn, old := p.dial()
	p.resync(old, user(7, "one"))
	p.openStream(old)
	unfinished := p.upload(oldConn)
	conn, panel := p.dial()
	p.fetch(panel)
	upload := p.upload(conn)
	if _, err := old.RepopulateUsers(p.ctx, &panelpb.UsersData{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("late snapshot = %v", err)
	}
	if n := p.streams(); n != 1 {
		t.Fatalf("refused snapshot changed the streams: %d open", n)
	}
	go func() {
		unfinished.SendMsg(&panelpb.UsersData{UsersData: []*panelpb.UserData{user(8, "one")}})
		unfinished.CloseSend()
	}()
	if err := unfinished.RecvMsg(new(panelpb.Empty)); status.Code(err) != codes.Unavailable {
		t.Fatalf("older upload = %v", err)
	}
	p.finish(upload, codes.OK, user(2, "one"))
	if b.has(1) || b.has(7) || b.has(8) || !b.has(2) {
		t.Fatalf("installed after resync: %v", b.users)
	}
}

// Any client can open a connection. Only one that sent a snapshot makes the
// others old.
func TestOtherConnectionDoesNotReplacePanel(t *testing.T) {
	p, b := newSavingPanel(t)
	_, panel := p.dial()
	p.resync(panel)
	_, check := p.dial()
	p.poll(check, codes.OK)
	p.resync(panel, user(2, "one"))
	p.send(p.openStream(panel), user(3, "one"))
	waitFor(t, func() bool { return b.has(2) && b.has(3) })
	p.pollThrough(panel, codes.OK)
}

// Closing the connection of a slow upload would only make the panel repeat it.
func TestQuarantineWaitsForUpload(t *testing.T) {
	detached := func(t *testing.T) (*sessionPanel, *grpc.ClientConn, panelpb.MarzServiceClient) {
		p, _ := newSavingPanel(t)
		lost, first := p.dial()
		p.resync(first)
		p.openStream(first)
		p.drop(lost)
		conn, panel := p.dial()
		p.poll(panel, codes.OK)
		p.fetch(panel)
		return p, conn, panel
	}
	t.Run("finished", func(t *testing.T) {
		p, conn, panel := detached(t)
		upload := p.upload(conn)
		for range 5 {
			p.pollThrough(panel, codes.OK)
		}
		p.finish(upload, codes.OK)
		p.pollThrough(panel, codes.OK)
	})
	t.Run("failed", func(t *testing.T) {
		p, conn, panel := detached(t)
		ctx, cancel := context.WithCancel(p.ctx)
		if _, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true}, panelpb.MarzService_RepopulateUsers_FullMethodName); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return p.uploads() == 1 })
		p.pollThrough(panel, codes.OK)
		cancel()
		waitFor(t, func() bool { return p.uploads() == 0 })
		p.poll(panel, codes.OK) // The grace period starts again.
		p.clock.Add(staleGrace - time.Second)
		p.poll(panel, codes.OK)
		p.clock.Add(time.Second)
		p.poll(panel, codes.Unavailable)
	})
}

// silentConn stops carrying data in either direction, without an error, like a
// connection whose peer lost its network.
type silentConn struct {
	net.Conn
	silent atomic.Bool
}

func (c *silentConn) Write(b []byte) (int, error) {
	if c.silent.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func (c *silentConn) Read(b []byte) (int, error) {
	for {
		n, err := c.Conn.Read(b)
		if err != nil || !c.silent.Load() {
			return n, err
		}
	}
}

func TestDeadUploadDoesNotBlockQuarantine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(&testBackend{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.session.detached = true
		listen := &memoryListener{conns: make(chan net.Conn), done: make(chan struct{})}
		rpc := s.GRPCServer()
		go rpc.Serve(s.Listener(listen))
		defer rpc.Stop()
		dial := func() (*silentConn, *grpc.ClientConn) {
			link := &silentConn{}
			conn, err := grpc.NewClient("passthrough:node", grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					client, node := net.Pipe()
					link.Conn = client
					listen.conns <- node
					return link, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			return link, conn
		}
		poll := func(conn *grpc.ClientConn) codes.Code {
			_, err := panelpb.NewMarzServiceClient(conn).FetchUsersStats(t.Context(), &panelpb.Empty{})
			return status.Code(err)
		}
		link, dead := dial()
		defer dead.Close()
		if _, err := dead.NewStream(t.Context(), &grpc.StreamDesc{ClientStreams: true}, panelpb.MarzService_RepopulateUsers_FullMethodName); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(s.session.uploads) != 1 {
			t.Fatal("upload did not start")
		}
		link.silent.Store(true)
		_, panel := dial()
		defer panel.Close()
		start := time.Now()
		for poll(panel) == codes.OK {
			time.Sleep(time.Second)
			if time.Since(start) > 2*time.Minute {
				t.Fatal("a dead upload blocks the forced resync")
			}
		}
		// 40 seconds until the keepalive gives up, then a new grace period.
		if waited := time.Since(start); waited < 40*time.Second+staleGrace || waited > 45*time.Second+staleGrace {
			t.Fatalf("refused the panel after %v", waited)
		}
	})
}

// A drop, a config save with a slow snapshot, and a late snapshot from the
// connection that was dropped.
func TestDropSaveAndLateSnapshot(t *testing.T) {
	p, b := newSavingPanel(t)
	_, old := p.dial() // the node does not see this connection end
	p.resync(old, user(7, "one"))
	p.openStream(old)

	conn, panel := p.dial()
	p.restart(panel, "{}", codes.OK)
	p.fetch(panel)
	upload := p.upload(conn)
	p.pollThrough(panel, codes.OK)
	p.pollThrough(panel, codes.OK)
	p.finish(upload, codes.OK, user(2, "one"))

	if _, err := old.RepopulateUsers(p.ctx, &panelpb.UsersData{UsersData: []*panelpb.UserData{user(7, "one")}}); status.Code(err) != codes.Unavailable {
		t.Fatalf("late snapshot = %v", err)
	}
	if b.has(7) || !b.has(2) {
		t.Fatalf("installed after the save: %v", b.users)
	}
	// Neither snapshot repaired the stream.
	p.pollThrough(panel, codes.Unavailable)
	p.clock.Add(quarantine)
	_, panel = p.dial()
	p.resync(panel, user(2, "one"))
	p.pollThrough(panel, codes.OK)
}

// memoryListener hands out connections that work with a fake clock.
type memoryListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *memoryListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *memoryListener) Close() error { close(l.done); return nil }

func (*memoryListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestSilentConnectionIsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(&testBackend{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		listen := &memoryListener{conns: make(chan net.Conn), done: make(chan struct{})}
		rpc := s.GRPCServer()
		go rpc.Serve(s.Listener(listen))
		defer rpc.Stop()
		silent, node := net.Pipe()
		defer silent.Close()
		start := time.Now()
		listen.conns <- node
		if _, err := io.Copy(io.Discard, silent); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != handshakeTimeout {
			t.Fatalf("closed after %v, want %v", waited, handshakeTimeout)
		}
		synctest.Wait()
		if len(s.session.conns) != 0 || len(s.session.perIP) != 0 {
			t.Fatal("closed connection keeps its slot")
		}
	})
}

type remoteConn struct {
	net.Conn
	remote string
}

func (c remoteConn) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(c.remote))
}

func TestConnectionLimitPerAddress(t *testing.T) {
	s := newSession(nil)
	listen := &memoryListener{conns: make(chan net.Conn, 1), done: make(chan struct{})}
	defer listen.Close()
	limited := (&Server{session: s}).Listener(listen)
	accepted := make(chan net.Conn)
	go func() {
		for {
			conn, err := limited.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	// open returns nil if the node refused the connection.
	open := func(remote string) net.Conn {
		t.Helper()
		client, node := net.Pipe()
		t.Cleanup(func() { client.Close() })
		listen.conns <- remoteConn{node, remote}
		refused := make(chan struct{})
		go func() {
			client.Read(make([]byte, 1))
			close(refused)
		}()
		select {
		case conn := <-accepted:
			return conn
		case <-refused:
			return nil
		}
	}
	var conns []net.Conn
	for i := range maxConnsPerIP {
		conn := open(fmt.Sprintf("192.0.2.1:%d", 1000+i))
		if conn == nil {
			t.Fatalf("refused connection %d", i+1)
		}
		conns = append(conns, conn)
	}
	// The same address in its IPv6 form does not get a second allowance.
	for _, remote := range []string{"192.0.2.1:2000", "[::ffff:192.0.2.1]:2000"} {
		if open(remote) != nil {
			t.Fatalf("accepted %s over the limit", remote)
		}
	}
	if open("192.0.2.2:1000") == nil || open("[::ffff:192.0.2.3]:1000") == nil {
		t.Fatal("one address blocked another")
	}
	// Closing twice, as grpc-go can, frees one slot.
	conns[0].Close()
	conns[0].Close()
	if open("192.0.2.1:3000") == nil {
		t.Fatal("slot was not released")
	}
	if open("192.0.2.1:3001") != nil {
		t.Fatal("slot was released twice")
	}

	// One IPv6 client can use every address of its /64.
	conns = nil
	for i := range maxConnsPerIP {
		conn := open(fmt.Sprintf("[2001:db8:0:1:%x::1]:1000", i))
		if conn == nil {
			t.Fatalf("refused IPv6 connection %d", i+1)
		}
		conns = append(conns, conn)
	}
	if open("[2001:db8:0:1:ffff::2]:1000") != nil {
		t.Fatal("another address of the same /64 got its own allowance")
	}
	if open("[2001:db8:0:2::1]:1000") == nil {
		t.Fatal("one /64 blocked another")
	}
	conns[0].Close()
	if open("[2001:db8:0:1:ffff::2]:1000") == nil {
		t.Fatal("slot of the /64 was not released")
	}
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
