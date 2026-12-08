// Package panel serves the inherited MarzService protocol.
package panel

//go:generate protoc -I../.. --go_out=../.. --go_opt=module=marzgo --go_opt=Mmarznode/service/service.proto=marzgo/internal/panel/wire --go-grpc_out=../.. --go-grpc_opt=module=marzgo --go-grpc_opt=Mmarznode/service/service.proto=marzgo/internal/panel/wire ../../marznode/service/service.proto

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

	"marzgo/internal/panel/wire"
	"marzgo/internal/reconcile"
)

// Server serves the current inventory and user state of its running backend.
type Server struct {
	wire.UnimplementedMarzServiceServer
	name             string
	users            *reconcile.Reconciler
	backend          Backend
	ctx              context.Context
	backendRestarted chan struct{}
	usageGate        chan struct{}
	pending          *wire.UsersStats // protected by usageGate through the response write
	cancel           context.CancelFunc
	retries          sync.WaitGroup
	session          *session
}

type Backend interface {
	reconcile.Backend
	Usage(context.Context) (map[uint32]uint64, error)
	// Inventory returns a caller-owned snapshot of the active generation.
	Inventory() *wire.Backend
	ReadConfig() (string, error)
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
	s := &Server{
		name:             item.GetName(),
		users:            reconcile.New(backend, tags),
		backend:          backend,
		ctx:              ctx,
		usageGate:        make(chan struct{}, 1),
		backendRestarted: make(chan struct{}, 1),
		cancel:           cancel,
		session:          newSession(),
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

func (s *Server) FetchBackends(context.Context, *wire.Empty) (*wire.BackendsResponse, error) {
	return &wire.BackendsResponse{Backends: []*wire.Backend{s.backend.Inventory()}}, nil
}

// target preserves the proto3 defaults, including the default User when absent.
func target(data *wire.UserData) reconcile.Target {
	u := data.GetUser()
	t := reconcile.Target{ID: u.GetId(), Username: u.GetUsername(), Key: u.GetKey(), Tags: make([]string, len(data.GetInbounds()))}
	for i, inbound := range data.GetInbounds() {
		t.Tags[i] = inbound.GetTag()
	}
	return t
}

func (s *Server) SyncUsers(stream wire.MarzService_SyncUsersServer) error {
	ctx := stream.Context()
	s.session.openStream()
	defer s.session.closeStream()
	for {
		data, err := stream.Recv()
		if err == io.EOF {
			return stream.SendAndClose(&wire.Empty{})
		}
		if err != nil {
			return err
		}
		if err := s.users.Update(ctx, target(data)); err != nil {
			if ctx.Err() != nil {
				return status.FromContextError(ctx.Err()).Err()
			}
			// The panel sends independent updates on one long-lived stream.
			// Closing it on a single rejected user can strand later updates.
			// The retry worker already handles uncertain backend replies.
			if !reconcile.IsUncertain(err) {
				reason := "backend rejected membership"
				var tags reconcile.UnknownTagsError
				if errors.As(err, &tags) {
					reason = "unknown inbound tag"
				}
				slog.Warn("Panel user update rejected", "user_id", data.GetUser().GetId(), "reason", reason)
			}
		}
	}
}

func (s *Server) RepopulateUsers(ctx context.Context, data *wire.UsersData) (*wire.Empty, error) {
	s.session.resync()
	users := make([]reconcile.Target, len(data.GetUsersData()))
	for i, user := range data.GetUsersData() {
		users[i] = target(user)
	}
	if err := s.users.ApplySnapshot(ctx, users); err != nil {
		return nil, panelError(ctx, err)
	}
	return &wire.Empty{}, nil
}

func panelError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	var tags reconcile.UnknownTagsError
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
