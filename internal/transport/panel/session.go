package panel

import (
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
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

type session struct {
	now func() time.Time

	mu       sync.Mutex
	streams  int
	detached bool      // the last SyncUsers stream ended without a resync since
	pollAt   time.Time // first usage poll since detaching
	until    time.Time // connections are refused until then
	conns    map[net.Conn]struct{}
}

func newSession() *session {
	return &session{now: time.Now, conns: make(map[net.Conn]struct{})}
}

func (s *session) openStream() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams++
	s.detached, s.pollAt = false, time.Time{}
}

func (s *session) closeStream() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams--
	if s.streams == 0 {
		s.detached, s.pollAt = true, time.Time{}
	}
}

// resync records a snapshot attempt. The grpclib panel opens its next
// SyncUsers stream only with its first update, and a panel that keeps
// retrying a rejected snapshot already knows it is out of sync.
func (s *session) resync() {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	if s.now().Before(s.until) {
		return false
	}
	s.conns[conn] = struct{}{}
	return true
}

func (s *session) forget(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, conn)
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
