// Package panel serves the inherited MarzService protocol.
package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/domain"
	"marzgo/internal/gen/panelpb"
	"marzgo/internal/service/reconcile"
)

// Server serves the current inventory and user state of its running backend.
type Server struct {
	panelpb.UnimplementedMarzServiceServer
	name             string
	users            *reconcile.Reconciler
	backend          Backend
	ctx              context.Context
	backendRestarted chan struct{}
	usageGate        chan struct{}
	pending          *panelpb.UsersStats // protected by usageGate through the response write
	cancel           context.CancelFunc
	retries          sync.WaitGroup
	session          *session
}

type Backend interface {
	reconcile.Backend
	Usage(context.Context) (map[uint32]uint64, error)
	// Inventory returns a caller-owned snapshot of the active generation.
	Inventory() *panelpb.Backend
	ReadConfig() (string, error)
	// Config returns the source of the active generation.
	Config() string
	Running() bool
	StreamLogs(context.Context, bool, func(string) error) error
	Restart(context.Context, string, func([]string) error) error
	Recover(context.Context, func([]string) error) error
	CertificatesChanged() bool
	ReloadCertificates(context.Context, func([]string) error) error
	Exited() <-chan struct{}
}

func New(backend Backend) (*Server, error) {
	if backend == nil {
		return nil, errors.New("panel requires a backend")
	}
	item := backend.Inventory()
	if item.GetName() == "" {
		return nil, errors.New("panel requires a named backend")
	}
	tags := make(map[string]struct{})
	for _, inbound := range item.Inbounds {
		tag := inbound.GetTag()
		if _, exists := tags[tag]; tag == "" || exists {
			return nil, fmt.Errorf("empty or duplicate inbound tag %q", tag)
		}
		// The panel indexes the exact, case-sensitive "protocol" key
		// when it creates or updates the tag in its database.
		var fields map[string]json.RawMessage
		var protocol string
		if json.Unmarshal([]byte(inbound.GetConfig()), &fields) != nil ||
			json.Unmarshal(fields["protocol"], &protocol) != nil || protocol == "" {
			return nil, fmt.Errorf("inbound %q requires a JSON config with a protocol", tag)
		}
		tags[tag] = struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	users := reconcile.New(backend, tags)
	s := &Server{
		name:             item.GetName(),
		users:            users,
		backend:          backend,
		ctx:              ctx,
		usageGate:        make(chan struct{}, 1),
		backendRestarted: make(chan struct{}, 1),
		cancel:           cancel,
		session:          newSession(users),
	}
	s.retries.Go(func() {
		s.users.RunRetries(ctx)
	})
	return s, nil
}

// Close stops and joins the background retry worker after serving RPCs.
func (s *Server) Close() {
	s.cancel()
	s.retries.Wait()
}

func (s *Server) FetchBackends(ctx context.Context, _ *panelpb.Empty) (*panelpb.BackendsResponse, error) {
	s.session.fetchedBackends(connNumber(ctx))
	return &panelpb.BackendsResponse{Backends: []*panelpb.Backend{s.backend.Inventory()}}, nil
}

// target preserves the proto3 defaults, including the default User when absent.
func target(data *panelpb.UserData) domain.User {
	u := data.GetUser()
	t := domain.User{ID: u.GetId(), Username: u.GetUsername(), Key: u.GetKey(), Tags: make([]string, len(data.GetInbounds()))}
	for i, inbound := range data.GetInbounds() {
		t.Tags[i] = inbound.GetTag()
	}
	return t
}

func (s *Server) SyncUsers(stream panelpb.MarzService_SyncUsersServer) error {
	// A snapshot on a newer connection cancels this stream's updates.
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	if err := s.session.openStream(stream, cancel); err != nil {
		return err
	}
	defer s.session.closeStream(stream)
	for {
		data, err := stream.Recv()
		if err == io.EOF {
			return stream.SendAndClose(&panelpb.Empty{})
		}
		if err != nil {
			return err
		}
		if err := s.users.UpdateAt(ctx, target(data), s.session.received(stream)); err != nil {
			if ctx.Err() != nil {
				return status.FromContextError(ctx.Err()).Err()
			}
			// The panel sends independent updates on one long-lived stream.
			// Closing it on a single rejected user can strand later updates.
			// The retry worker already handles uncertain backend replies.
			if !reconcile.IsUncertain(err) {
				slog.Warn("Panel user update rejected", "user_id", data.GetUser().GetId(), "reason", "backend rejected membership")
			}
		}
	}
}

func (s *Server) RepopulateUsers(ctx context.Context, data *panelpb.UsersData) (*panelpb.Empty, error) {
	upload, ok := ctx.Value(uploadKey{}).(*upload)
	if !ok { // Not called through GRPCServer.
		upload = s.session.beginUpload(connNumber(ctx))
		defer s.session.endUpload(upload)
	}
	if upload == nil || !s.session.resync(upload) {
		return nil, errOldConnection
	}
	users := make([]domain.User, len(data.GetUsersData()))
	for i, user := range data.GetUsersData() {
		users[i] = target(user)
	}
	if err := upload.Apply(ctx, users); err != nil {
		return nil, panelError(ctx, err)
	}
	upload.applied = true
	return &panelpb.Empty{}, nil
}

func panelError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	var tags domain.UnknownTagsError
	if errors.As(err, &tags) {
		quoted := make([]string, len(tags))
		for i, tag := range tags {
			quoted[i] = quoteTag(tag)
		}
		return status.Errorf(codes.InvalidArgument, "Unknown inbound tags: [%s]", strings.Join(quoted, ", "))
	}
	slog.Warn("Panel user reconciliation failed", "error", err)
	// grpclib masks exceptions from membership operations at the RPC boundary.
	return status.Error(codes.Unknown, "Internal Server Error")
}

// quoteTag matches Python repr for the sorted tag list in validation errors.
func quoteTag(tag string) string {
	quote := '\''
	if strings.ContainsRune(tag, '\'') && !strings.ContainsRune(tag, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteRune(quote)
	for _, r := range tag {
		switch {
		case r == quote || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case strconv.IsPrint(r):
			b.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteRune(quote)
	return b.String()
}
