package mcptools_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"

	_ "modernc.org/sqlite"
)

// Peer samples taken while our own node was down or unsynced (or within
// ops.OwnOutageGrace after it) must not count against the peer.
func TestPeerUptimeIgnoresOwnOutage(t *testing.T) {
	now := time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)
	s, err := ops.Open(filepath.Join(t.TempDir(), "ops.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}

	start := now.Add(-6 * time.Hour)
	outFrom, outTo := now.Add(-3*time.Hour), now.Add(-150*time.Minute) // our node unsynced
	for ts := start; !ts.After(now); ts = ts.Add(time.Minute) {
		bad := !ts.Before(outFrom) && !ts.After(outTo)
		if err := s.InsertNodeUptime(ts.Unix(), true, !bad, true, 880000, 3, "v", false); err != nil {
			t.Fatal(err)
		}
	}
	// Every 15 minutes. The peer is offline only right after our outage
	// (our fault) and once at -1h (its fault).
	n, off := 0, 0
	for ts := start; !ts.After(now); ts = ts.Add(15 * time.Minute) {
		online := true
		if (ts.After(outTo) && ts.Sub(outTo) <= ops.OwnOutageGrace) || ts.Equal(now.Add(-time.Hour)) {
			online = false
		}
		if err := s.InsertPeerUptime(ts.Unix(), map[string]bool{"02peer": online}); err != nil {
			t.Fatal(err)
		}
		n++
		if !online {
			off++
		}
	}
	if off < 2 {
		t.Fatalf("fixture: expected at least 2 offline samples, got %d", off)
	}

	ms, err := s.ComputeMetrics(now, []ops.ChannelState{{TS: now.Unix(), ChanID: "956575116165120009",
		PeerPubkey: "02peer", CapacitySat: 1_000_000, LocalSat: 500_000, RemoteSat: 500_000, Active: true}})
	if err != nil {
		t.Fatal(err)
	}
	got := ms[0].PeerUptime7dPct
	// Only the -1h sample counts as offline; samples during and right after
	// our outage are dropped entirely.
	if got <= 90 || got >= 100 {
		t.Fatalf("peer uptime %.2f%%: want only the peer's own outage counted (%d samples, %d offline)", got, n, off)
	}
}
