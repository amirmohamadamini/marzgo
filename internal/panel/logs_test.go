package panel

import (
	"context"
	"slices"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/panel/wire"
)

type testLogStream struct {
	grpc.ServerStreamingServer[wire.LogLine]
	ctx   context.Context
	lines []string
}

func (s *testLogStream) Context() context.Context { return s.ctx }
func (s *testLogStream) Send(line *wire.LogLine) error {
	s.lines = append(s.lines, line.GetLine())
	return nil
}

func TestStreamBackendLogs(t *testing.T) {
	b := &lifecycleBackend{}
	s, err := New(b, inventory())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	stream := &testLogStream{ctx: t.Context()}
	err = s.StreamBackendLogs(&wire.BackendLogsRequest{BackendName: "unknown"}, stream)
	if st := status.Convert(err); st.Code() != codes.NotFound || st.Message() != "Unknown backend 'unknown'" {
		t.Fatalf("unknown backend: %v", err)
	}
	for _, include := range []bool{false, true} {
		b.logs = func(_ context.Context, got bool, send func(string) error) error {
			if got != include {
				t.Errorf("include_buffer = %t, want %t", got, include)
			}
			if err := send("سلام\r\n"); err != nil {
				return err
			}
			return send("private invalid line:\xff")
		}
		stream.lines = nil
		err = s.StreamBackendLogs(&wire.BackendLogsRequest{BackendName: "xray", IncludeBuffer: include}, stream)
		if st := status.Convert(err); st.Code() != codes.Unknown || st.Message() != "Internal Server Error" {
			t.Fatalf("invalid UTF-8: %v", err)
		}
		if !slices.Equal(stream.lines, []string{"سلام\r\n"}) {
			t.Fatalf("sent lines: %q", stream.lines)
		}
	}
}

func TestIdleLogStreamEndsOnServerClose(t *testing.T) {
	started := make(chan struct{})
	b := &lifecycleBackend{logs: func(ctx context.Context, _ bool, _ func(string) error) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	s, err := New(b, inventory())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- s.StreamBackendLogs(&wire.BackendLogsRequest{BackendName: "xray"}, &testLogStream{ctx: t.Context()})
	}()
	<-started
	s.Close()
	if err := <-done; status.Code(err) != codes.Canceled {
		t.Fatalf("idle stream: %v", err)
	}
}
