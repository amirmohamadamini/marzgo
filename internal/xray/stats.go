package xray

import (
	"context"
	"log/slog"
	"math"
	"math/bits"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"

	"marzgo/internal/xray/wire"
)

const queryStats = "/xray.app.stats.command.StatsService/QueryStats"

// Usage reads and resets every user counter in one Xray RPC.
func (c *Client) Usage(ctx context.Context) (map[uint32]uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req := &wire.QueryStatsRequest{Pattern: "user>>>", Reset_: true}
	var resp wire.QueryStatsResponse
	// Xray resets before it sends. A large deployment can exceed the gRPC
	// default 4 MiB response limit and lose the whole batch after the reset.
	err := c.conn.Invoke(ctx, queryStats, req, &resp, grpc.MaxCallRecvMsgSize(math.MaxInt32))
	if err != nil {
		return nil, err
	}
	return sumUsage(resp.GetStat()), nil
}

func sumUsage(stats []*wire.Stat) map[uint32]uint64 {
	totals := make(map[uint32]uint64)
	high := make(map[uint32]int64)
	var skipped, invalidTotals int
	for _, stat := range stats {
		record, user := strings.CutPrefix(stat.GetName(), "user>>>")
		email, rest, hasEmail := strings.Cut(record, ">>>")
		if !user || !hasEmail || strings.Count(rest, ">>>") != 1 {
			skipped++
			continue
		}
		prefix, _, _ := strings.Cut(email, ".")
		id, ok := usageID(prefix)
		if !ok {
			skipped++
			continue
		}
		v := stat.GetValue()
		low, carry := bits.Add64(totals[id], uint64(v), 0)
		totals[id] = low
		// Keep the signed high word when addition crosses a uint64 boundary.
		// Xray counters are int64 and only the final panel total must fit uint64.
		if delta := (v >> 63) + int64(carry); delta != 0 {
			high[id] += delta
		}
	}
	for id, word := range high {
		if word != 0 {
			delete(totals, id)
			invalidTotals++
		}
	}
	// Unlike the Python collector, preserve attributable traffic when unmanaged
	// accounts share the core. The query has already reset the valid counters.
	if skipped != 0 || invalidTotals != 0 {
		slog.Warn("skipped unreportable Xray usage", "invalid_counters", skipped, "out_of_range_totals", invalidTotals)
	}
	return totals
}

func usageID(prefix string) (uint32, bool) {
	if id, err := strconv.ParseUint(prefix, 10, 32); err == nil {
		return uint32(id), true
	}
	// The Python reference uses int(prefix). Accept its decimal digits, sign,
	// surrounding whitespace and optional underscores between digits.
	s := strings.TrimSpace(prefix)
	s, negative := strings.CutPrefix(s, "-")
	if !negative {
		s = strings.TrimPrefix(s, "+")
	}
	if strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
		return 0, false
	}
	s = strings.Map(asciiDigit, strings.ReplaceAll(s, "_", ""))
	id, err := strconv.ParseUint(s, 10, 32)
	return uint32(id), err == nil && (!negative || id == 0)
}
