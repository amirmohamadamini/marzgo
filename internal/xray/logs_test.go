package xray

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"marzgo/internal/discovery"
)

func TestConfigTestOutputIsPrivate(t *testing.T) {
	dir := t.TempDir()
	checker := filepath.Join(dir, "xray")
	if err := os.WriteFile(checker, []byte("#!/bin/sh\ncat >&2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const source = `{"inbounds":[{"protocol":"vless","tag":"vpn"}],"fixture":"private config field"}`
	m := &Managed{path: filepath.Join(dir, "config.json"), binary: checker, address: filepath.Join(dir, "api.sock"),
		Client: &Client{profiles: map[string]discovery.AccountProfile{"vpn": {Protocol: "vless"}}}}
	if _, err := m.prepare(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	if len(m.logs.tail) != 0 {
		t.Fatal("config-test output reached backend logs")
	}
}

func TestLogPipes(t *testing.T) {
	var logs processLogs
	for _, generation := range []string{"first", "second"} {
		cmd := exec.Command("sh", "-c", `printf '%s stdout\r\n' "$1"; printf '%s stderr' "$1" >&2`, "sh", generation)
		done, err := logs.start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		<-done
	}

	for i, name := range []string{"first", "second"} {
		if len(logs.tail) != 8 {
			t.Fatalf("two lines and two pipe EOFs per generation: %q", logs.tail)
		}
		generation := slices.Clone(logs.tail[4*i : 4*(i+1)])
		slices.Sort(generation) // Independent pipes need not become readable in the same order.
		if !slices.Equal(generation, []string{"", "", name + " stderr", name + " stdout\r\n"}) {
			t.Fatalf("%s output: %q", name, generation)
		}
	}
}

func TestLogCaptureDrainsOversizedLines(t *testing.T) {
	var logs processLogs
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		logs.capture(r)
		close(done)
	}()

	limit := strings.Repeat("x", maxLogLine)
	// Multiple full reader buffers without a newline must not stall the child
	// or create synthetic lines from fragments. Also keep the exact boundary.
	for _, s := range []string{limit, "\n", strings.Repeat(limit, 8), "\n", "سلام\r\n", "\n", limit} {
		if _, err := w.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
	if !slices.Equal(logs.tail, []string{limit + "\n", "سلام\r\n", "\n", limit, ""}) {
		t.Fatalf("incorrect capture: %d records", len(logs.tail))
	}
}

func TestLogSubscribers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs processLogs
		for i := range logCapacity + 1 {
			logs.publish(strconv.Itoa(i))
		}

		// Hold the first buffered send while more than a reader's entire
		// queue is published. The live-only reader must keep up independently.
		release := make(chan struct{})
		var slow, fast []string
		sent := errors.New("stop sending")
		slowDone := make(chan error, 1)
		go func() {
			slowDone <- logs.stream(t.Context(), true, func(line string) error {
				if len(slow) == 0 {
					<-release
				}
				slow = append(slow, line)
				if len(slow) == 2*logCapacity {
					return sent
				}
				return nil
			})
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		fastDone := make(chan error, 1)
		go func() {
			fastDone <- logs.stream(ctx, false, func(line string) error {
				fast = append(fast, line)
				return nil
			})
		}()
		synctest.Wait()
		var live []string
		for i := range logCapacity + 5 {
			line := fmt.Sprintf("live %d", i)
			live = append(live, line)
			logs.publish(line)
			synctest.Wait()
		}
		cancel()
		if err := <-fastDone; !errors.Is(err, context.Canceled) || !slices.Equal(fast, live) {
			t.Fatalf("live reader: %d lines, %v", len(fast), err)
		}

		close(release)
		if err := <-slowDone; err != sent {
			t.Fatal(err)
		}
		for i, line := range slow[:logCapacity] {
			if line != strconv.Itoa(i+1) {
				t.Fatalf("buffered line %d: %q", i, line)
			}
		}
		if !slices.Equal(slow[logCapacity:], live[:logCapacity]) || !slices.Equal(logs.tail, live[5:]) {
			t.Fatal("lost handoff, misordered records, or wrong queue overflow policy")
		}
		if len(logs.readers) != 0 {
			t.Fatal("canceled or failed reader still registered")
		}

		idle := make(chan error, 1)
		go func() {
			idle <- logs.stream(t.Context(), false, func(string) error { return sent })
		}()
		synctest.Wait()
		logs.close()
		if err := <-idle; err != nil {
			t.Fatalf("idle reader did not close cleanly: %v", err)
		}
	})
}
