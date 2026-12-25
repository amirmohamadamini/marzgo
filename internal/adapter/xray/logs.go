package xray

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	logCapacity = 100
	maxLogLine  = 64 * 1024 // bytes before the newline, matching asyncio's reader limit
)

type processLogs struct {
	mu        sync.Mutex
	tail      []string
	published int // lines ever published, including those dropped from the tail
	readers   map[chan string]struct{}
	closed    bool
}

func (l *processLogs) publish(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.tail) == logCapacity {
		l.tail[0] = ""
		l.tail = l.tail[1:]
	}
	l.tail = append(l.tail, line)
	l.published++
	for ch := range l.readers {
		select {
		case ch <- line:
		default: // The Python runner drops new arrivals for a full reader.
		}
	}
}

func (l *processLogs) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.published
}

// last returns up to n of the most recent nonempty lines published after the
// given count.
func (l *processLogs) last(n, after int) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var lines []string
	for _, line := range l.tail[max(0, len(l.tail)-(l.published-after)):] {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines[max(0, len(lines)-n):]
}

// stream snapshots the tail and registers for live output in one critical section.
func (l *processLogs) stream(ctx context.Context, includeBuffer bool, send func(string) error) error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	var tail []string
	if includeBuffer {
		tail = slices.Clone(l.tail)
	}
	ch := make(chan string, logCapacity)
	if l.readers == nil {
		l.readers = make(map[chan string]struct{})
	}
	l.readers[ch] = struct{}{}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.readers, ch)
		l.mu.Unlock()
	}()

	for _, line := range tail {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := send(line); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-ch:
			if !ok {
				return nil
			}
			if err := send(line); err != nil {
				return err
			}
		}
	}
}

func (l *processLogs) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for ch := range l.readers {
		close(ch)
	}
	clear(l.readers)
	l.tail = nil
}

func (l *processLogs) capture(pipe *os.File) {
	defer pipe.Close()
	reader := bufio.NewReaderSize(pipe, maxLogLine+1)
	oversized := false
	for {
		line, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			oversized = true
			continue
		}
		if !oversized && len(line) > 0 {
			l.publish(string(line))
		}
		if err != nil {
			l.publish("") // The reference publishes one empty record per pipe at EOF.
			return
		}
		oversized = false
	}
}

// start waits for the child and both independent pipes before completing a
// generation. The pipes are ours so cmd.Wait cannot discard the final bytes.
func (l *processLogs) start(cmd *exec.Cmd) (<-chan struct{}, error) {
	stdout, out, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer out.Close()
	stderr, diagnostic, err := os.Pipe()
	if err != nil {
		stdout.Close()
		return nil, err
	}
	defer diagnostic.Close()
	cmd.Stdout, cmd.Stderr = out, diagnostic
	if err := cmd.Start(); err != nil {
		stdout.Close()
		stderr.Close()
		return nil, err
	}
	done := make(chan struct{})
	var drains sync.WaitGroup
	drains.Go(func() { l.capture(stdout) })
	drains.Go(func() { l.capture(stderr) })
	go func() {
		_ = cmd.Wait()
		// A descendant retaining an inherited descriptor must not prevent a
		// restart or shutdown. Normally both readers finish at the child's EOF.
		deadline := time.Now().Add(time.Second)
		_ = stdout.SetReadDeadline(deadline)
		_ = stderr.SetReadDeadline(deadline)
		drains.Wait()
		close(done)
	}()
	return done, nil
}

// StreamLogs follows the backend through process replacement.
func (m *Managed) StreamLogs(ctx context.Context, includeBuffer bool, send func(string) error) error {
	return m.logs.stream(ctx, includeBuffer, send)
}
