package executor

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/lndgclient"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// PairChannels builds A/B pairs (PROJECT.md §7.3): channels are sorted by
// capacity, then 30d volume, and adjacent channels form a pair; within each
// pair the channel with the lower id goes to A on even pairs and B on odd
// pairs. Critical/danger channels and running experiments are excluded, and
// the top-20% channels are kept in B so that the agent never loses control
// of the most important channels to the baseline.
func PairChannels(health map[string]ops.HealthRow, now time.Time) []ops.ABAssignment {
	var ms []ops.ChannelMetrics
	for _, h := range health {
		if h.Result.Label == ops.HealthCritical || h.Result.Label == ops.HealthDanger ||
			h.Metrics.InExperiment || h.Metrics.Important {
			continue
		}
		ms = append(ms, h.Metrics)
	}
	sort.Slice(ms, func(i, j int) bool {
		if ms[i].CapacitySat != ms[j].CapacitySat {
			return ms[i].CapacitySat > ms[j].CapacitySat
		}
		vi := ms[i].Flow30dOutSat + ms[i].Flow30dInSat
		vj := ms[j].Flow30dOutSat + ms[j].Flow30dInSat
		if vi != vj {
			return vi > vj
		}
		return ms[i].ChanID < ms[j].ChanID
	})
	var out []ops.ABAssignment
	for i := 0; i+1 < len(ms); i += 2 {
		pair := int64(i/2 + 1)
		a, b := ms[i].ChanID, ms[i+1].ChanID
		if a > b {
			a, b = b, a
		}
		if pair%2 == 0 {
			a, b = b, a
		}
		out = append(out,
			ops.ABAssignment{ChanID: a, Group: "A", PairID: pair, AssignedAt: now.Unix()},
			ops.ABAssignment{ChanID: b, Group: "B", PairID: pair, AssignedAt: now.Unix()})
	}
	return out
}

// AssignAB computes and stores a new A/B assignment.
func AssignAB(s *ops.Store, now time.Time) ([]ops.ABAssignment, error) {
	_, health, err := s.LatestHealth()
	if err != nil {
		return nil, err
	}
	as := PairChannels(health, now)
	if len(as) == 0 {
		return nil, fmt.Errorf("not enough eligible channels to form pairs")
	}
	return as, s.ReplaceABGroups(as)
}

// SyncAB pushes the assignment to LNDg: Auto-Fees on for A, off for
// everything else that LNDg might manage (including channels no longer in
// a group).
func SyncAB(ctx context.Context, s *ops.Store, c *lndgclient.Client, now time.Time) (int, error) {
	if c == nil {
		return 0, fmt.Errorf("LNDG_URL is not set")
	}
	groups, err := s.ABGroups()
	if err != nil {
		return 0, err
	}
	chans, err := s.LatestChannels()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, ch := range chans {
		on := groups[ch.ChanID].Group == "A"
		if err := c.SetAutoFees(ctx, ch.ChanID, on); err != nil {
			return n, err
		}
		if _, ok := groups[ch.ChanID]; ok {
			_ = s.MarkABSynced(ch.ChanID, now.Unix())
		}
		n++
	}
	return n, nil
}
