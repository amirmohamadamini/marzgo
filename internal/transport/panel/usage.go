package panel

import (
	"context"
	"log/slog"
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"marzgo/internal/gen/panelpb"
	"marzgo/internal/service/reconcile"
)

// GRPCServer registers the inherited service and observes the transport result
// of unary responses. Its caller owns Serve and Stop.
func (s *Server) GRPCServer(opts ...grpc.ServerOption) *grpc.Server {
	rpc := grpc.NewServer(slices.Concat([]grpc.ServerOption{grpc.MaxRecvMsgSize(256 << 20), grpc.StatsHandler(usageTransport{s}), grpc.ConnectionTimeout(handshakeTimeout)}, keepaliveOptions, opts)...)
	panelpb.RegisterMarzServiceServer(rpc, s)
	return rpc
}

// A unary handler returns before grpc-go attempts the write. The gate belongs
// to the poll until its End event, so concurrent callers cannot take the same
// batch. Only the outbound payload, trailers and local success retire it.
type usageTransport struct{ s *Server }
type usagePoll struct{ ownsGate, wrotePayload, wroteTrailer bool }
type usagePollKey struct{}

// uploadKey holds the *reconcile.Upload of a RepopulateUsers call.
type uploadKey struct{}

func (usageTransport) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }
func (usageTransport) HandleConn(context.Context, stats.ConnStats)                       {}

// TagRPC runs before the request body arrives, so it sees when the panel
// started to send a snapshot.
func (h usageTransport) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	switch info.FullMethodName {
	case panelpb.MarzService_FetchUsersStats_FullMethodName:
		return context.WithValue(ctx, usagePollKey{}, new(usagePoll))
	case panelpb.MarzService_RepopulateUsers_FullMethodName:
		return context.WithValue(ctx, uploadKey{}, h.s.session.beginUpload(peerAddress(ctx)))
	}
	return ctx
}

func (h usageTransport) HandleRPC(ctx context.Context, event stats.RPCStats) {
	if upload, ok := ctx.Value(uploadKey{}).(*reconcile.Upload); ok {
		if _, ended := event.(*stats.End); ended {
			h.s.session.endUpload(upload)
		}
		return
	}
	poll, _ := ctx.Value(usagePollKey{}).(*usagePoll)
	if poll == nil {
		return
	}
	// Unary sending and End run sequentially after FetchUsersStats returns.
	switch event := event.(type) {
	case *stats.OutPayload:
		poll.wrotePayload = poll.ownsGate && event.Payload == h.s.pending
	case *stats.OutTrailer:
		poll.wroteTrailer = true
	case *stats.End:
		if poll.ownsGate {
			if poll.wrotePayload && poll.wroteTrailer && event.Error == nil {
				h.s.pending = nil
			}
			<-h.s.usageGate
		}
	}
}

func (s *Server) FetchUsersStats(ctx context.Context, _ *panelpb.Empty) (*panelpb.UsersStats, error) {
	poll, _ := ctx.Value(usagePollKey{}).(*usagePoll)
	if poll == nil {
		return nil, status.Error(codes.Internal, "missing panel usage transport handler")
	}
	if !s.session.poll() {
		// The panel's SyncUsers stream is stale. Refuse it before reading
		// counters, so the batch stays in Xray until the panel resyncs.
		return nil, status.Error(codes.Unavailable, "panel user stream is stale; reconnect and resync")
	}
	select {
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case s.usageGate <- struct{}{}:
		poll.ownsGate = true
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if s.pending == nil {
		// Xray resets counters while answering. Finish the bounded backend
		// call even if this panel connection disappears in the meantime.
		usage, err := s.backend.Usage(s.ctx)
		if err != nil {
			slog.Warn("Failed to collect user traffic", "error", err)
			return nil, status.Error(codes.Unknown, "Internal Server Error")
		}
		s.pending = &panelpb.UsersStats{UsersStats: make([]*panelpb.UsersStats_UserStats, 0, len(usage))}
		for uid, bytes := range usage {
			s.pending.UsersStats = append(s.pending.UsersStats, &panelpb.UsersStats_UserStats{Uid: uid, Usage: bytes})
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	return s.pending, nil
}
