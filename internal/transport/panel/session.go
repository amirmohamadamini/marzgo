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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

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

// errOldConnection answers a call that arrives after the panel already sent a
// snapshot on a newer connection.
var errOldConnection = status.Error(codes.Unavailable, "panel connection is out of date; reconnect and resync")

type session struct {
	now   func() time.Time
	users *reconcile.Reconciler

	mu       sync.Mutex
	streams  map[grpc.ServerStream]userStream // open SyncUsers streams
	uploads  map[*upload]struct{}             // unfinished RepopulateUsers calls
	newest   uint64                           // connection that sent the newest snapshot
	detached bool                             // a SyncUsers stream ended without a resync since
	pollAt   time.Time                        // first usage poll since detaching
	until    time.Time                        // connections are refused until then
	accepted uint64                           // number of the last admitted connection
	conns    map[net.Conn]netip.Addr          // open connections by source
	perIP    map[netip.Addr]int
	warnedAt time.Time // last warning about a source over its limit
}

type userStream struct {
	conn   uint64 // panel connection
	opened uint64
	cancel context.CancelFunc
}

type upload struct {
	*reconcile.Upload
	conn    uint64 // panel connection
	applied bool
}

func newSession(users *reconcile.Reconciler) *session {
	return &session{
		now:     time.Now,
		users:   users,
		streams: make(map[grpc.ServerStream]userStream),
		uploads: make(map[*upload]struct{}),
		conns:   make(map[net.Conn]netip.Addr),
		perIP:   make(map[netip.Addr]int),
	}
}

// connAddr carries the number of a connection to its calls. Numbers follow
// the order of Accept, because TLS handshakes can finish in another order.
type connAddr struct {
	net.Addr
	number uint64
}

// connNumber identifies the panel connection that carries a call. It is zero
// for a connection that did not come through Listener.
func connNumber(ctx context.Context) uint64 {
	if p, ok := peer.FromContext(ctx); ok {
		if address, ok := p.Addr.(connAddr); ok {
			return address.number
		}
	}
	return 0
}

// openStream leaves a detached session detached. The grpclib panel can open a
// second stream late, and only a snapshot repairs what the first one lost.
func (s *session) openStream(stream grpc.ServerStream, cancel context.CancelFunc) error {
	conn := connNumber(stream.Context())
	s.mu.Lock()
	defer s.mu.Unlock()
	if conn < s.newest {
		return errOldConnection
	}
	s.streams[stream] = userStream{conn, s.users.Received(), cancel}
	return nil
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
		if open.conn == closed.conn {
			return
		}
	}
	// A stream on another connection does not show that nothing was lost here.
	s.detached, s.pollAt = true, time.Time{}
}

// supersedes reports whether the snapshot makes the stream obsolete. The panel
// gave up older connections before it read the snapshot.
func (u *upload) supersedes(stream userStream) bool {
	return stream.conn < u.conn && u.Follows(stream.opened)
}

// received returns the receive time of an update just read from the stream.
// What an obsolete stream still delivers is older than the snapshot that is
// being uploaded, even if it arrives later.
func (s *session) received(stream grpc.ServerStream) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	received := s.users.Received()
	for u := range s.uploads {
		if u.supersedes(s.streams[stream]) {
			received = min(received, u.Before())
		}
	}
	return received
}

// beginUpload returns nil if the panel already sent a snapshot on a newer
// connection. Only that connection counts: any client can open a newer one.
func (s *session) beginUpload(conn uint64) *upload {
	s.mu.Lock()
	defer s.mu.Unlock()
	if conn < s.newest {
		return nil
	}
	s.newest = conn
	u := &upload{Upload: s.users.BeginSnapshot(), conn: conn}
	s.uploads[u] = struct{}{}
	return u
}

func (s *session) endUpload(u *upload) {
	if u == nil {
		return // refused
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.uploads, u)
	u.End()
	if !u.applied {
		s.pollAt = time.Time{} // The panel gets a full grace period to try again.
	}
}

// resync records a snapshot attempt. The grpclib panel opens its next
// SyncUsers stream only with its first update, and a panel that keeps
// retrying a rejected snapshot already knows it is out of sync. Streams of
// older connections are obsolete: a lost connection can take 40 seconds to
// time out, and its end must not count against the resynced panel. Their
// updates that still wait must not run after the snapshot. A stream on the
// same connection stays in use.
//
// It returns false if a newer connection started a snapshot in the meantime.
func (s *session) resync(u *upload) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.conn < s.newest {
		return false
	}
	maps.DeleteFunc(s.streams, func(_ grpc.ServerStream, stream userStream) bool {
		if !u.supersedes(stream) {
			return false
		}
		stream.cancel()
		return true
	})
	s.detached, s.pollAt = false, time.Time{}
	return true
}

// poll reports whether a usage poll may proceed. It starts the quarantine
// when the panel keeps polling without a SyncUsers stream. A running snapshot
// upload is left to finish: closing its connection would only make the panel
// start over. On a dead connection the keepalive ends it.
func (s *session) poll() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Before(s.until) {
		return false
	}
	if !s.detached || len(s.uploads) > 0 {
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

// admit returns the number of the connection, or zero if it is refused.
func (s *session) admit(conn net.Conn) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Before(s.until) {
		return 0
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
		return 0
	}
	s.conns[conn] = ip
	s.perIP[ip]++
	s.accepted++
	return s.accepted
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
		if number := l.session.admit(conn); number != 0 {
			return &sessionConn{Conn: conn, session: l.session, number: number}, nil
		}
		conn.Close()
	}
}

type sessionConn struct {
	net.Conn
	session *session
	number  uint64
	once    sync.Once
}

func (c *sessionConn) RemoteAddr() net.Addr { return connAddr{c.Conn.RemoteAddr(), c.number} }

func (c *sessionConn) Close() error {
	c.once.Do(func() { c.session.forget(c.Conn) })
	return c.Conn.Close()
}
