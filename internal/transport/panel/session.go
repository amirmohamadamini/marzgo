package panel

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"

	"marzgo/internal/service/reconcile"
)

// The grpcio panel pings every eight seconds, even without an open call.
// grpc-go's default policy answers that with a too_many_pings GOAWAY, which
// drops the panel's SyncUsers stream. Server pings expose a panel
// connection that disappeared without a TCP close, so its stream ends.
var keepaliveOptions = []grpc.ServerOption{
	grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
	grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
}

// The grpclib panel resyncs only after its ten-second monitor sees a failed
// two-second connect. A shorter outage leaves it writing user updates into
// the SyncUsers stream of the lost connection, where they disappear, while
// usage polls continue on a new connection. Once the node sees that state
// for longer than staleGrace without a RepopulateUsers call, it refuses every panel connection for
// quarantine, so the monitor observes a failure and calls RepopulateUsers.
const (
	staleGrace = 20 * time.Second
	quarantine = 13 * time.Second
)

// Anyone who reaches the panel port can open connections before logging in.
// The panel uses one connection, plus lost ones that take 40 seconds to time
// out. A total limit would let one attacker lock the panel out.
const (
	handshakeTimeout = 10 * time.Second
	maxConnsPerIP    = 64
)

type session struct {
	now   func() time.Time
	users *reconcile.Reconciler

	mu       sync.Mutex
	streams  map[grpc.ServerStream]userStream // open SyncUsers streams
	uploads  map[*reconcile.Upload]string     // unfinished RepopulateUsers calls by peer address
	detached bool                             // a SyncUsers stream ended without a resync since
	pollAt   time.Time                        // first usage poll since detaching
	until    time.Time                        // connections are refused until then
	conns    map[net.Conn]netip.Addr          // open connections by source
	perIP    map[netip.Addr]int
	warnedAt time.Time // last warning about a source over its limit
}

type userStream struct {
	address string // of the panel connection
	opened  uint64
	cancel  context.CancelFunc
}

func newSession(users *reconcile.Reconciler) *session {
	return &session{
		now:     time.Now,
		users:   users,
		streams: make(map[grpc.ServerStream]userStream),
		uploads: make(map[*reconcile.Upload]string),
		conns:   make(map[net.Conn]netip.Addr),
		perIP:   make(map[netip.Addr]int),
	}
}

// peerAddress identifies the panel connection that carries a call.
func peerAddress(ctx context.Context) string {
	if p, ok := peer.FromContext(ctx); ok {
		return p.Addr.String()
	}
	return ""
}

// openStream leaves a detached session detached. The grpclib panel can open a
// second stream late, and only a snapshot repairs what the first one lost.
func (s *session) openStream(stream grpc.ServerStream, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams[stream] = userStream{peerAddress(stream.Context()), s.users.Received(), cancel}
}

func (s *session) closeStream(stream grpc.ServerStream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	closed, ok := s.streams[stream]
	if !ok {
		return // The panel already resynced on another connection.
	}
	delete(s.streams, stream)
	for _, open := range s.streams {
		if open.address == closed.address {
			return
		}
	}
	// A stream on another connection does not show that nothing was lost here.
	s.detached, s.pollAt = true, time.Time{}
}

// supersedes reports whether a snapshot from another connection makes the
// stream obsolete. The panel gave up older connections before it read the
// snapshot. A stream that opened during the upload belongs to a newer one.
func supersedes(upload *reconcile.Upload, from string, stream userStream) bool {
	return stream.address != from && upload.Follows(stream.opened)
}

// received returns the receive time of an update just read from the stream.
// What an obsolete stream still delivers is older than the snapshot that is
// being uploaded, even if it arrives later.
func (s *session) received(stream grpc.ServerStream) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	received := s.users.Received()
	for upload, from := range s.uploads {
		if supersedes(upload, from, s.streams[stream]) {
			received = min(received, upload.Before())
		}
	}
	return received
}

func (s *session) beginUpload(from string) *reconcile.Upload {
	s.mu.Lock()
	defer s.mu.Unlock()
	upload := s.users.BeginSnapshot()
	s.uploads[upload] = from
	return upload
}

func (s *session) endUpload(upload *reconcile.Upload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.uploads, upload)
	upload.End()
}

// resync records a snapshot attempt. The grpclib panel opens its next
// SyncUsers stream only with its first update, and a panel that keeps
// retrying a rejected snapshot already knows it is out of sync. Streams of
// older connections are obsolete: a lost connection can take 40 seconds to
// time out, and its end must not count against the resynced panel. Their
// updates that still wait must not run after the snapshot. A stream on the
// same connection stays in use.
func (s *session) resync(upload *reconcile.Upload, from string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.streams, func(_ grpc.ServerStream, stream userStream) bool {
		if !supersedes(upload, from, stream) {
			return false
		}
		stream.cancel()
		return true
	})
	s.detached, s.pollAt = false, time.Time{}
}

// poll reports whether a usage poll may proceed. It starts the quarantine
// when the panel keeps polling without a SyncUsers stream.
func (s *session) poll() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Before(s.until) {
		return false
	}
	if !s.detached {
		return true
	}
	if s.pollAt.IsZero() {
		s.pollAt = now
		return true
	}
	if now.Sub(s.pollAt) < staleGrace {
		return true
	}
	// Stay detached, so a panel that misses the window is caught again.
	s.until, s.pollAt = now.Add(quarantine), time.Time{}
	for conn := range s.conns {
		conn.Close()
	}
	return false
}

func (s *session) admit(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Before(s.until) {
		return false
	}
	var ip netip.Addr
	if address, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		ip = address.AddrPort().Addr().Unmap()
	}
	if s.perIP[ip] >= maxConnsPerIP {
		if now.Sub(s.warnedAt) >= time.Minute {
			s.warnedAt = now
			slog.Warn("Refused a panel connection: too many open from this address", "address", ip, "limit", maxConnsPerIP)
		}
		return false
	}
	s.conns[conn] = ip
	s.perIP[ip]++
	return true
}

func (s *session) forget(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ip := s.conns[conn]
	delete(s.conns, conn)
	if s.perIP[ip]--; s.perIP[ip] == 0 {
		delete(s.perIP, ip)
	}
}

// Listener wraps the panel listener so the node can close panel
// connections and refuse new ones while it forces a panel resync.
func (s *Server) Listener(l net.Listener) net.Listener {
	return &sessionListener{Listener: l, session: s.session}
}

type sessionListener struct {
	net.Listener
	session *session
}

func (l *sessionListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.session.admit(conn) {
			return &sessionConn{Conn: conn, session: l.session}, nil
		}
		conn.Close()
	}
}

type sessionConn struct {
	net.Conn
	session *session
	once    sync.Once
}

func (c *sessionConn) Close() error {
	c.once.Do(func() { c.session.forget(c.Conn) })
	return c.Conn.Close()
}
