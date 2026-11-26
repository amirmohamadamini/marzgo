package panel

import (
	"context"
	"log/slog"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/panel/wire"
)

// A managed backend replaces its process and calls replay after every launch,
// including rollback.
type managedBackend interface {
	Inventory() *wire.Backend
	ReadConfig() (string, error)
	Running() bool
	StreamLogs(context.Context, bool, func(string) error) error
	Restart(context.Context, string, func([]string) error) error
}

func (s *Server) managed(name string) (managedBackend, error) {
	for _, item := range s.inventory.Backends {
		if item.Name == name {
			b, ok := s.backend.(managedBackend)
			if !ok {
				return nil, status.Error(codes.Unimplemented, "backend lifecycle unavailable")
			}
			return b, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Unknown backend %s", quoteTag(name))
}

func (s *Server) FetchBackendConfig(_ context.Context, req *wire.Backend) (*wire.BackendConfig, error) {
	b, err := s.managed(req.GetName())
	if err != nil {
		return nil, err
	}
	source, err := b.ReadConfig()
	if err != nil {
		slog.Warn("Read backend config", "error", err)
		return nil, status.Error(codes.Unknown, "Internal Server Error")
	}
	return &wire.BackendConfig{Configuration: source, ConfigFormat: wire.ConfigFormat_JSON}, nil
}

func (s *Server) RestartBackend(ctx context.Context, req *wire.RestartBackendRequest) (*wire.Empty, error) {
	b, err := s.managed(req.GetBackendName())
	if err != nil {
		return nil, err
	}
	err = s.users.Restart(ctx, s.ctx, b.Running, func(lifetime context.Context, replay func([]string) error) error {
		return b.Restart(lifetime, req.GetConfig().GetConfiguration(), replay)
	})
	if err != nil {
		slog.Warn("Backend restart failed", "error", err)
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unknown, "Internal Server Error")
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	return &wire.Empty{}, nil
}

func (s *Server) GetBackendStats(_ context.Context, req *wire.Backend) (*wire.BackendStats, error) {
	b, err := s.managed(req.GetName())
	if err != nil {
		return nil, err
	}
	return &wire.BackendStats{Running: b.Running()}, nil
}

func (s *Server) StreamBackendLogs(req *wire.BackendLogsRequest, stream wire.MarzService_StreamBackendLogsServer) error {
	b, err := s.managed(req.GetBackendName())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(stream.Context())
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	defer cancel()
	err = b.StreamLogs(ctx, req.GetIncludeBuffer(), func(line string) error {
		// LogLine is a protobuf string. The Python service rejects invalid
		// UTF-8 and reports a generic failure without including the raw line.
		if !utf8.ValidString(line) {
			return status.Error(codes.Unknown, "Internal Server Error")
		}
		return stream.Send(&wire.LogLine{Line: line})
	})
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	return err
}

// WatchBackend restores a failed child from the saved source and in-memory
// panel intent. A concurrent manual restart can satisfy recovery first.
func (s *Server) WatchBackend(b interface {
	managedBackend
	Exited() <-chan struct{}
}, interval time.Duration) {
	s.retries.Go(func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-b.Exited():
			}
			for delay := interval; !b.Running(); delay = 2 * min(15*time.Second, max(time.Second/2, delay)) {
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(delay):
				}
				err := s.users.Restart(s.ctx, s.ctx, b.Running, func(ctx context.Context, replay func([]string) error) error {
					if b.Running() {
						return nil
					}
					return b.Restart(ctx, "", replay)
				})
				if err != nil && s.ctx.Err() == nil {
					slog.Warn("Xray recovery failed", "error", err)
				}
			}
		}
	})
}
