package executor

import (
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

func TestPairChannels(t *testing.T) {
	h := map[string]ops.HealthRow{}
	add := func(id string, cap int64, label ops.HealthLabel, important bool) {
		h[id] = ops.HealthRow{Result: ops.HealthResult{ChanID: id, Label: label},
			Metrics: ops.ChannelMetrics{ChanID: id, CapacitySat: cap, Important: important}}
	}
	add("1", 5_000_000, ops.HealthHealthy, false)
	add("2", 5_000_000, ops.HealthHealthy, false)
	add("3", 2_000_000, ops.HealthWatch, false)
	add("4", 2_000_000, ops.HealthHealthy, false)
	add("5", 1_000_000, ops.HealthDanger, false)  // excluded
	add("6", 9_000_000, ops.HealthHealthy, true)  // important: excluded
	add("7", 1_000_000, ops.HealthHealthy, false) // odd one out

	as := PairChannels(h, time.Unix(0, 0))
	if len(as) != 4 {
		t.Fatalf("want 2 pairs, got %+v", as)
	}
	groups := map[string]string{}
	for _, a := range as {
		groups[a.ChanID] = a.Group
	}
	if groups["5"] != "" || groups["6"] != "" {
		t.Fatal("danger/important channels must not be assigned")
	}
	if groups["1"] == groups["2"] || groups["3"] == groups["4"] {
		t.Fatalf("pairs must be split A/B: %v", groups)
	}
}
