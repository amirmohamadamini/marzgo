package xray

import (
	"context"
	"maps"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/gen/xraypb"
)

func TestSumUsage(t *testing.T) {
	rows := []*xraypb.Stat{
		{Name: "user>>>7.user.name>>>traffic>>>downlink", Value: 12},
		{Name: "user>>> +۰_۷ .alias>>>traffic>>>uplink", Value: 4},
		{Name: "user>>>7>>>traffic>>>other", Value: -1},
		{Name: "user>>>5.zero>>>traffic>>>uplink"},
		{Name: "user>>>static@example.org>>>traffic>>>downlink", Value: 100},
		{Name: "user>>>9.extra>>>separator>>>traffic>>>uplink", Value: 5},
		{Name: "user>>>4294967296.too-large>>>traffic>>>uplink", Value: 2},
		{Name: "inbound>>>19.user>>>traffic>>>downlink", Value: 10},
		{Name: "user>>>8.negative>>>traffic>>>uplink", Value: -4},
		{Name: "user>>>10.signed>>>traffic>>>uplink", Value: -4},
		{Name: "user>>>10.signed>>>traffic>>>downlink", Value: 7},
		{Name: "user>>>11.max>>>traffic>>>uplink", Value: math.MaxInt64},
		{Name: "user>>>11.max>>>traffic>>>downlink", Value: math.MaxInt64},
		{Name: "user>>>11.max>>>traffic>>>other", Value: 1},
		{Name: "user>>>12.overflow>>>traffic>>>uplink", Value: math.MaxInt64},
		{Name: "user>>>12.overflow>>>traffic>>>downlink", Value: math.MaxInt64},
		{Name: "user>>>12.overflow>>>traffic>>>other", Value: 2},
	}
	want := map[uint32]uint64{7: 15, 5: 0, 10: 3, 11: math.MaxUint64}
	if got := sumUsage(rows); !maps.Equal(got, want) {
		t.Fatalf("totals = %v, want %v", got, want)
	}
}

func TestUsageRequestsResetAndReceivesLargeBatch(t *testing.T) {
	var reads atomic.Int32
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		var req xraypb.QueryStatsRequest
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		if method != queryStats || req.GetPattern() != "user>>>" || !req.GetReset_() {
			return status.Error(codes.InvalidArgument, "wrong stats method or filter")
		}
		reply := &xraypb.QueryStatsResponse{}
		switch reads.Add(1) {
		case 1:
			reply.Stat = []*xraypb.Stat{{
				Name: "user>>>42." + strings.Repeat("x", 4<<20) + ">>>traffic>>>uplink", Value: 123,
			}}
		case 2:
		default:
			return status.Error(codes.Unavailable, "core offline")
		}
		return stream.SendMsg(reply)
	}))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	client, err := New(listener.Addr().String(), "plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	for _, want := range []map[uint32]uint64{{42: 123}, {}} {
		got, err := client.Usage(context.Background())
		if err != nil || !maps.Equal(got, want) {
			t.Fatalf("Usage = %v, %v; want %v", got, err, want)
		}
	}
	if got, err := client.Usage(context.Background()); got != nil || status.Code(err) != codes.Unavailable {
		t.Fatalf("failed read = %v, %v", got, err)
	}
}

func TestManagedDrainsAndRetainsUsageBetweenGenerations(t *testing.T) {
	values := []int64{6, 10, 13}
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		var req xraypb.QueryStatsRequest
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		if !req.GetReset_() || len(values) == 0 {
			return status.Error(codes.FailedPrecondition, "unexpected counter read")
		}
		n := values[0]
		values = values[1:]
		return stream.SendMsg(&xraypb.QueryStatsResponse{Stat: []*xraypb.Stat{{Name: "user>>>1.demo>>>traffic>>>uplink", Value: n}}})
	}))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	go server.Serve(l)
	client, err := New(l.Addr().String(), "plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	m := &Managed{Client: client}
	for range 2 {
		if err := m.drain(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []uint64{16, 13} {
		got, err := m.Usage(t.Context())
		if err != nil || got[1] != want {
			t.Fatalf("usage: got %v %v, want %d", got, err, want)
		}
	}
}
