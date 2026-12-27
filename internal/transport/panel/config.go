package panel

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/gen/panelpb"
	"marzgo/internal/service/discovery"
)

func (s *Server) checkName(name string) error {
	if s.name != name {
		return status.Errorf(codes.NotFound, "Unknown backend %s", quoteTag(name))
	}
	return nil
}

func (s *Server) FetchBackendConfig(_ context.Context, req *panelpb.Backend) (*panelpb.BackendConfig, error) {
	if err := s.checkName(req.GetName()); err != nil {
		return nil, err
	}
	source, err := s.backend.ReadConfig()
	if err != nil {
		slog.Warn("Read backend config", "error", err)
		return nil, status.Error(codes.Unknown, "Internal Server Error")
	}
	return &panelpb.BackendConfig{Configuration: source, ConfigFormat: panelpb.ConfigFormat_JSON}, nil
}

func (s *Server) RestartBackend(ctx context.Context, req *panelpb.RestartBackendRequest) (*panelpb.Empty, error) {
	if err := s.checkName(req.GetBackendName()); err != nil {
		return nil, err
	}
	started := s.session.now()
	config := req.GetConfig().GetConfiguration()
	plain := func() bool { return config == "" || sameConfig(config, s.backend.Config()) }
	err := s.users.Restart(ctx, s.ctx, s.backend.Running, plain, func(lifetime context.Context, replay func([]string) error) error {
		defer s.notifyRestart()
		return s.backend.Restart(lifetime, config, replay)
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
	s.session.saved(connNumber(ctx), started)
	return &panelpb.Empty{}, nil
}

// sameConfig ignores formatting and comments: the dashboard has no restart
// button, and its Save sends the whole config with its own indentation.
func sameConfig(a, b string) bool {
	x, errX := discovery.DecodeSource([]byte(a))
	y, errY := discovery.DecodeSource([]byte(b))
	return errX == nil && errY == nil && reflect.DeepEqual(x, y)
}

// The watchers wait for user changes to settle before replacing a live Xray.
func notPlain() bool { return false }

func (s *Server) GetBackendStats(_ context.Context, req *panelpb.Backend) (*panelpb.BackendStats, error) {
	if err := s.checkName(req.GetName()); err != nil {
		return nil, err
	}
	return &panelpb.BackendStats{Running: s.backend.Running()}, nil
}

func (s *Server) StreamBackendLogs(req *panelpb.BackendLogsRequest, stream panelpb.MarzService_StreamBackendLogsServer) error {
	if err := s.checkName(req.GetBackendName()); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(stream.Context())
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	defer cancel()
	err := s.backend.StreamLogs(ctx, req.GetIncludeBuffer(), func(line string) error {
		return stream.Send(&panelpb.LogLine{Line: strings.ToValidUTF8(line, "\uFFFD")})
	})
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	return err
}

// WatchBackend restores a failed child from the saved source and in-memory
// panel intent. A concurrent manual restart can satisfy recovery first.
func (s *Server) WatchBackend(autoRestart bool, interval time.Duration, health func(bool)) {
	s.retries.Go(func() {
		delay := interval
		var retry <-chan time.Time
		wasRunning := false
		for {
			exited := s.backend.Exited()
			running := s.backend.Running()
			health(running)
			if wasRunning && !running {
				slog.Warn("Xray stopped running")
			}
			wasRunning = running
			if running {
				delay, retry = interval, nil
			} else {
				exited = nil // The stopped generation's exit channel is already closed.
				if autoRestart && retry == nil {
					retry = time.After(delay)
				}
			}
			select {
			case <-s.ctx.Done():
				return
			case <-exited:
				continue
			case <-s.backendRestarted:
				// Recheck health without moving a pending recovery deadline.
				continue
			case <-retry:
			}
			err := s.users.Restart(s.ctx, s.ctx, s.backend.Running, notPlain, func(ctx context.Context, replay func([]string) error) error {
				if s.backend.Running() {
					return nil
				}
				return s.backend.Recover(ctx, replay)
			})
			if err != nil && s.ctx.Err() == nil {
				slog.Warn("Xray recovery failed", "error", err)
			}
			delay, retry = 2*min(15*time.Second, max(time.Second/2, delay)), nil
		}
	})
}

func (s *Server) WatchCertificates(interval time.Duration) {
	s.retries.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
			}
			if !s.backend.Running() || !s.backend.CertificatesChanged() {
				continue
			}
			err := s.users.Restart(s.ctx, s.ctx, s.backend.Running, notPlain, func(ctx context.Context, replay func([]string) error) error {
				if !s.backend.Running() || !s.backend.CertificatesChanged() {
					return nil
				}
				defer s.notifyRestart()
				return s.backend.ReloadCertificates(ctx, replay)
			})
			if err != nil && s.ctx.Err() == nil {
				slog.Warn("Xray TLS certificate reload failed", "error", err)
			}
		}
	})
}

func (s *Server) notifyRestart() {
	select {
	case s.backendRestarted <- struct{}{}:
	default:
	}
}
