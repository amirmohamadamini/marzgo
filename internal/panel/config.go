package panel

import (
	"context"
	"log/slog"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/panel/wire"
)

// A managed backend replaces its process and calls replay after every launch,
// including rollback. Its inventory stays fixed over the server lifetime.
type managedBackend interface {
	Config() string
	Running() bool
	Restart(context.Context, string, func() error) error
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
	return &wire.BackendConfig{Configuration: b.Config(), ConfigFormat: wire.ConfigFormat_JSON}, nil
}

func (s *Server) RestartBackend(ctx context.Context, req *wire.RestartBackendRequest) (*wire.Empty, error) {
	b, err := s.managed(req.GetBackendName())
	if err != nil {
		return nil, err
	}
	err = s.users.Restart(ctx, s.ctx, b.Running, func(lifetime context.Context, replay func() error) error {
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
