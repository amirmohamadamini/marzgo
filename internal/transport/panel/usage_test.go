package panel

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"marzgo/internal/gen/panelpb"
)

type statsBackend struct {
	testBackend
	read func(context.Context) (map[uint32]uint64, error)
}

func (b *statsBackend) Usage(ctx context.Context) (map[uint32]uint64, error) { return b.read(ctx) }

func statsServer(t *testing.T, read func(context.Context) (map[uint32]uint64, error)) *Server {
	t.Helper()
	s, err := New(&statsBackend{read: read})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func statsClient(t *testing.T, s *Server, opts ...grpc.ServerOption) panelpb.MarzServiceClient {
	t.Helper()
	listen, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := s.GRPCServer(opts...)
	go rpc.Serve(listen)
	t.Cleanup(rpc.Stop)
	conn, err := grpc.NewClient(listen.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return panelpb.NewMarzServiceClient(conn)
}

func checkUsage(t *testing.T, client panelpb.MarzServiceClient, bytes uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := client.FetchUsersStats(ctx, &panelpb.Empty{})
	want := &panelpb.UsersStats{}
	if bytes != 0 {
		want.UsersStats = []*panelpb.UsersStats_UserStats{{Uid: 42, Usage: bytes}}
	}
	if err != nil || !proto.Equal(got, want) {
		t.Fatalf("FetchUsersStats() = %v, %v; want %v", got, err, want)
	}
}

func TestUsageRetainedOnGRPCSendFailure(t *testing.T) {
	var reads atomic.Int32
	s := statsServer(t, func(context.Context) (map[uint32]uint64, error) {
		switch reads.Add(1) {
		case 1:
			return nil, errors.New("core offline")
		case 2:
			return map[uint32]uint64{42: 12345}, nil
		default:
			return nil, nil
		}
	})
	tiny := statsClient(t, s, grpc.MaxSendMsgSize(1))
	for _, want := range []codes.Code{codes.Unknown, codes.ResourceExhausted} {
		if _, err := tiny.FetchUsersStats(t.Context(), &panelpb.Empty{}); status.Code(err) != want {
			t.Fatalf("FetchUsersStats: %v; want %v", err, want)
		}
	}
	client := statsClient(t, s)
	checkUsage(t, client, 12345)
	checkUsage(t, client, 0)
	if reads.Load() != 3 {
		t.Fatalf("destructive reads = %d, want 3", reads.Load())
	}
}

func TestUsageSurvivesCanceledCollector(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	s := statsServer(t, func(ctx context.Context) (map[uint32]uint64, error) {
		if reads.Add(1) == 1 {
			close(started)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return map[uint32]uint64{42: 31}, nil
			}
		}
		return nil, nil
	})
	serverCtx := make(chan context.Context, 1)
	client := statsClient(t, s, grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		select {
		case serverCtx <- ctx:
		default:
		}
		return next(ctx, req)
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.FetchUsersStats(ctx, &panelpb.Empty{})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("collection did not start")
	}
	cancel()
	<-(<-serverCtx).Done()
	close(release)
	if err := <-done; status.Code(err) != codes.Canceled {
		t.Fatal(err)
	}
	checkUsage(t, client, 31)
	checkUsage(t, client, 0)
	if reads.Load() != 2 {
		t.Fatalf("destructive reads = %d, want 2", reads.Load())
	}
}

func TestConcurrentUsagePollsWaitForTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads uint64
		s := statsServer(t, func(context.Context) (map[uint32]uint64, error) {
			reads++
			return map[uint32]uint64{42: reads}, nil
		})
		h := usageTransport{s}
		start := func() context.Context {
			return h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: panelpb.MarzService_FetchUsersStats_FullMethodName})
		}
		first, second := start(), start()
		batch, err := s.FetchUsersStats(first, &panelpb.Empty{})
		if err != nil || len(batch.GetUsersStats()) != 1 || batch.UsersStats[0].GetUsage() != 1 {
			t.Fatalf("first poll = %v, %v", batch, err)
		}
		h.HandleRPC(first, &stats.OutPayload{Payload: batch})

		done := make(chan struct{})
		go func() {
			defer close(done)
			next, err := s.FetchUsersStats(second, &panelpb.Empty{})
			if err != nil || len(next.GetUsersStats()) != 1 || next.UsersStats[0].GetUsage() != 2 {
				t.Errorf("second poll = %v, %v", next, err)
			}
			h.HandleRPC(second, &stats.End{Error: errors.New("write failed")})
		}()
		synctest.Wait()
		if reads != 1 {
			t.Fatalf("%d reads before first response completed", reads)
		}
		h.HandleRPC(first, &stats.OutTrailer{})
		h.HandleRPC(first, &stats.End{})
		<-done
	})
}
