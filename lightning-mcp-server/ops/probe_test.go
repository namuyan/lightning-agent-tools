package ops

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func probeStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "ops.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClaimProbe(t *testing.T) {
	s, now := probeStore(t), time.Now().Unix()
	claim := func(ts int64, status string) (int64, error) {
		return s.ClaimProbe(Probe{TS: ts, FromChan: "1", ToChan: "2", AmountSat: 500_000, MaxPPM: 2900, Status: status}, 4)
	}
	id, err := claim(now-7200, ProbeInFlight)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claim(now-7100, ProbeInFlight); !errors.Is(err, ErrProbeRefused) {
		t.Fatalf("a second one while the first is in flight: %v", err)
	}
	if err := s.FinishProbe(Probe{ID: id, Status: ProbePassed, PPM: 2600}); err != nil {
		t.Fatal(err)
	}
	for i := int64(0); i < 3; i++ {
		if _, err := claim(now-100+i, ProbeFailed); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := claim(now, ProbeFailed); !errors.Is(err, ErrProbeRefused) {
		t.Fatalf("the fifth in 24 h: %v", err)
	}
	if _, err := claim(now-7200+86400, ProbeFailed); err != nil {
		t.Fatalf("the first one is 24 h old: %v", err)
	}
}

func TestProbeSummary(t *testing.T) {
	s, now := probeStore(t), time.Now()
	add := func(ago time.Duration, p Probe) {
		t.Helper()
		p.TS, p.FromChan, p.AmountSat, p.MaxPPM = now.Add(-ago).Unix(), "1", 500_000, 2900
		if p.ToChan == "" {
			p.ToChan = "2"
		}
		var err error
		if p.ID, err = s.ClaimProbe(p, 100); err == nil {
			err = s.FinishProbe(p)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if r, err := s.ProbeSummary("2", now, 60); err != nil || r.LineJA() != "" || r.Facts() != nil {
		t.Fatalf("nothing to show without probes: %+v %v", r, err)
	}
	h := time.Hour
	add(8*24*h, Probe{Status: ProbePassed, PPM: 9999}) // too old
	add(50*h, Probe{Status: ProbePassed, PPM: 2500})
	add(40*h, Probe{Status: ProbePassed, PPM: 2700})
	add(30*h, Probe{Status: ProbeFailed, StuckAt: "ACINQ", StuckNext: "bfx-lnd1"})
	add(25*h, Probe{Status: ProbeFailed, StuckAt: "ACINQ", StuckNext: "bfx-lnd1"})
	add(20*h, Probe{Status: ProbeFailed, Reason: ProbeNoRoute})
	add(15*h, Probe{Status: ProbePassed})                        // late result, price unknown
	add(10*h, Probe{Status: ProbeError, Reason: "x"})            // not a result
	add(5*h, Probe{Status: ProbePassed, PPM: 1000, ToChan: "3"}) // another target
	r, err := s.ProbeSummary("2", now, 60)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.LineJA(), "探査（7日）: 6回中3回通過、中央値 2,600 ppm、主な詰まり ACINQ → bfx-lnd1"; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	add(32*time.Minute, Probe{Status: ProbePassed, PPM: 2610})
	r, _ = s.ProbeSummary("2", now, 60)
	if want := "、最新 " + now.Add(-32*time.Minute).Format("15:04") + " に通過（2,610 ppm）"; !strings.HasSuffix(r.LineJA(), want) {
		t.Fatalf("latest: %s", r.LineJA())
	}
	if r, _ := s.ProbeSummary("2", now, 30); r.Latest != nil {
		t.Fatal("older than probe_fresh_min must not be shown as the latest")
	}
	cs := []Candidate{{Type: ActionRebalance, ChanID: "2"}, {Type: ActionLoopOut, ChanID: "2"}}
	s.AddProbeFacts(cs, now, 60)
	if f, _ := cs[0].Facts["route_tests_7d"].(map[string]any); f["tests"] != 7 || f["passed"] != 4 || cs[1].Facts != nil {
		t.Fatalf("facts: %+v", cs)
	}
	// Shown, but no part of the risk.
	f := RebalanceFigures{AmountSat: 500_000, QuotePPM: 2500, SourceFeePPM: 281, TargetFeePPM: 3644, Outflow30dSat: 1 << 40}
	a := RebalanceRisk(f, DefaultLimits())
	f.Probes = r
	b := RebalanceRisk(f, DefaultLimits())
	if a.Level != b.Level || a.Ratio != b.Ratio || len(b.Notes) != len(a.Notes)+1 {
		t.Fatalf("one more note and nothing else: %+v %+v", a, b)
	}
}

func TestPlanProbe(t *testing.T) {
	ch := func(id, peer string, local, fee int64) ChannelMetrics {
		return ChannelMetrics{ChanID: id, PeerPubkey: peer, CapacitySat: 10_000_000, LocalSat: local, Active: true, FeePPM: fee}
	}
	quotes := map[string]int64{"kazu": 2500, "nodelou": 2600}
	quote := func(from, _ ChannelMetrics, _ int64) (int64, bool) { q, ok := quotes[from.ChanID]; return q, ok }
	base := func() []ChannelMetrics {
		return []ChannelMetrics{ch("bfx", "p1", 2_400_000, 3644), ch("n8153", "p2", 4_900_000, 3074),
			ch("kazu", "p3", 8_000_000, 501), ch("nodelou", "p4", 5_990_000, 281), ch("soc", "p5", 6_100_000, 768)}
	}
	l := DefaultLimits()
	plan := func(ms []ChannelMetrics) (*ProbePlan, string) { return PlanProbe(ms, nil, l, quote) }

	p, _ := plan(base()) // nodelou is below 60 %, soc has no route
	if p == nil || p.To.ChanID != "bfx" || p.From.ChanID != "kazu" || p.AmountSat != 500_000 || p.MaxPPM != 2915 || p.QuotePPM != 2500 || p.Reason != "" {
		t.Fatalf("%+v", p)
	}
	ms := base()
	ms[3].LocalSat = 8_000_000 // 2600 + 281 < 2500 + 501
	if p, _ = plan(ms); p.From.ChanID != "nodelou" {
		t.Fatalf("quote + own fee decides: %+v", p)
	}
	ms = base()
	ms[0].PeerPolicyDisabled = true
	if p, _ = plan(ms); p.To.ChanID != "n8153" {
		t.Fatalf("a disabled target is not used: %+v", p)
	}
	ms = append(base(), ch("bfx2", "p1", 5_000_000, 100))
	if p, _ = plan(ms); p.To.ChanID != "n8153" {
		t.Fatalf("a peer with two channels is not used: %+v", p)
	}
	ms = base()
	ms[2].CapacitySat, ms[2].LocalSat = 600_000, 400_000 // 100k above 50 %
	if p, _ = plan(ms); p.From.ChanID != "kazu" || p.AmountSat != 100_000 {
		t.Fatalf("amount: %+v", p)
	}
	ms[2].CapacitySat, ms[2].LocalSat, ms[4].Active = 200_000, 140_000, false // 40k
	if p, why := plan(ms); p != nil || !strings.Contains(why, "source") {
		t.Fatalf("less than 50k is not sent: %+v", p)
	}
	quotes["kazu"] = 3000
	if p, _ = plan(base()); p.Reason != ProbeOverCeiling {
		t.Fatalf("over the ceiling: %+v", p)
	}
	delete(quotes, "kazu")
	if p, _ = plan(base()); p.Reason != ProbeNoRoute {
		t.Fatalf("no route: %+v", p)
	}
	ms = base()
	ms[0].LocalSat, ms[1].LocalSat = 5_000_000, 5_000_000
	if p, why := plan(ms); p != nil || why == "" {
		t.Fatalf("nothing below 50 %%: %+v", p)
	}
}

func TestReceivedProbeMarks(t *testing.T) {
	s, now := probeStore(t), time.Now().Unix()
	if err := s.InsertChannelSnapshots([]ChannelState{{TS: now, ChanID: "11"}, {TS: now, ChanID: "12"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertClosed(ClosedChannel{ChanID: "12", FirstSeen: now}); err != nil { // also has old snapshots
		t.Fatal(err)
	}
	want := map[string]string{"11": "", "12": MarkClosedChannel, "99": MarkProbeSuspected, "0": ""}
	check := func(when string) {
		t.Helper()
		for ch, w := range want {
			var got string
			if err := s.DB.QueryRow(`SELECT mark FROM failed_htlcs WHERE chan_out=? AND reason='UNKNOWN_NEXT_PEER'`, ch).Scan(&got); err != nil || got != w {
				t.Errorf("%s: chan_out %s: mark %q, want %q (%v)", when, ch, got, w, err)
			}
		}
		var views string
		if err := s.DB.QueryRow(`SELECT group_concat(chan_id) FROM (SELECT DISTINCT chan_id FROM v_failed_htlc_7d ORDER BY 1)`).Scan(&views); err != nil || views != "0,11,77" {
			t.Errorf("%s: view has %s %v", when, views, err)
		}
	}
	for ch := range want {
		if err := s.InsertFailedHTLC(FailedHTLC{TS: now, ChanIn: "11", ChanOut: ch, AmountSat: 240_000, Reason: "UNKNOWN_NEXT_PEER"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.InsertFailedHTLC(FailedHTLC{TS: now, ChanOut: "77", Reason: "DOWNSTREAM_FAIL"}); err != nil {
		t.Fatal(err)
	}
	check("insert")
	// An ops.db of v5 has these rows without a mark.
	for _, q := range []string{`DROP VIEW v_failed_htlc_7d`, `DROP VIEW v_failed_htlc_30d`, `ALTER TABLE failed_htlcs DROP COLUMN mark`,
		`DROP TABLE probes`, `UPDATE meta SET value='5' WHERE key='schema_version'`} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	check("migrated")
	if n, err := s.ProbesSince(0); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
