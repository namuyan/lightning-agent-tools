package ops

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func i64(v int64) *int64 { return &v }

// The initial table (IMPL 17.9) in JSON, as the agent or owner writes it.
const initialPolicyJSON = `{
  "overrides": [{"chan_id": "926400119142285314", "fee_ppm": 5000}],
  "bands": [
    {"name": "empty", "max_local_balance_sat": 100000, "fee_ppm": 6000},
    {"name": "full", "min_ratio": 0.9, "fee_ppm": 100}
  ],
  "default": {"strategy": "proportional", "min_fee_ppm": 2500, "max_fee_ppm": 3000},
  "min_fee_ppm_delta": 100
}`

func parse(t *testing.T, s string) FeePolicy {
	t.Helper()
	var raw any
	if err := jsonUnmarshal(s, &raw); err != nil {
		t.Fatal(err)
	}
	p, err := ParseFeePolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFeePolicyValidate(t *testing.T) {
	l := DefaultLimits()
	l.FeeMinPPM, l.FeeMaxPPM = 0, 6000
	p := parse(t, initialPolicyJSON)
	if err := p.Validate(l, map[string]bool{"926400119142285314": true}); err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(l, map[string]bool{"1": true}); err == nil || !strings.Contains(err.Error(), "not one of our open channels") {
		t.Fatalf("closed channel override: %v", err)
	}
	bad := p
	bad.Bands = append([]FeeBand(nil), p.Bands...)
	bad.Bands[0].FeePPM = i64(7000)
	bad.MinFeePPMDelta = 10
	err := bad.Validate(l, nil)
	if err == nil || !strings.Contains(err.Error(), "outside the allowed range") || !strings.Contains(err.Error(), "min_fee_ppm_delta") {
		t.Fatalf("bad: %v", err)
	}
	var raw any
	_ = jsonUnmarshal(`{"bands":[],"default":{"strategy":"disable"},"min_fee_ppm_delta":100}`, &raw)
	dp, _ := ParseFeePolicy(raw)
	if err := dp.Validate(l, nil); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("disable must be refused: %v", err)
	}
	_ = jsonUnmarshal(`{"bands":[],"default":{"fee_ppm":100},"min_fee_ppm_delta":100,"extra":1}`, &raw)
	if _, err := ParseFeePolicy(raw); err == nil {
		t.Fatal("unknown fields must be refused")
	}
	nb := FeePolicy{Bands: []FeeBand{{Name: "lnops-x", FeeRule: FeeRule{FeePPM: i64(1)}}}, Default: FeeRule{FeePPM: i64(1)}, MinFeePPMDelta: 100}
	if err := nb.Validate(l, nil); err == nil || !strings.Contains(err.Error(), "name must be") || !strings.Contains(err.Error(), "at least one condition") {
		t.Fatalf("band name/condition: %v", err)
	}
}

func TestFeePolicySimulateAndRender(t *testing.T) {
	p := parse(t, initialPolicyJSON)
	chs := []FeeChannel{
		{ChanID: "1042498651410595841", CapacitySat: 10_000_000, LocalSat: 300_000, RemoteSat: 9_700_000, FeePPM: 6000},
		{ChanID: "1042658080620609537", CapacitySat: 10_000_000, LocalSat: 50_000, RemoteSat: 9_950_000, FeePPM: 3700},
		{ChanID: "926400119142285314", CapacitySat: 10_000_000, LocalSat: 9_900_000, RemoteSat: 100_000, FeePPM: 100},
		{ChanID: "999999999999999999", CapacitySat: 10_000_000, LocalSat: 9_500_000, RemoteSat: 500_000, FeePPM: 150},
		{ChanID: "888888888888888888", CapacitySat: 10_000_000, LocalSat: 5_000_000, RemoteSat: 5_000_000, FeePPM: 1, Ignore: true},
	}
	sims := p.Simulate(chs)
	got := map[string]FeeSim{}
	for _, s := range sims {
		got[s.ChanID] = s
	}
	// 3% local: proportional 2500 + 0.97*500 = 2985.
	if s := got["1042498651410595841"]; s.Band != "default" || s.FeeNew != 2985 || !s.Change {
		t.Fatalf("default: %+v", s)
	}
	if s := got["1042658080620609537"]; s.Band != "empty" || s.FeeNew != 6000 {
		t.Fatalf("empty: %+v", s)
	}
	if s := got["926400119142285314"]; !strings.HasPrefix(s.Band, "override-") || s.FeeNew != 5000 {
		t.Fatalf("override: %+v", s)
	}
	// 95% local: full band 100; change of 50 ppm is below the delta.
	if s := got["999999999999999999"]; s.Band != "full" || s.Change || s.FeeNew != 150 {
		t.Fatalf("delta: %+v", s)
	}
	if s := got["888888888888888888"]; s.Band != "ignore" || s.Change {
		t.Fatalf("ignore: %+v", s)
	}

	cfg := p.RenderChargeConfig([]string{"888888888888888888"})
	for _, want := range []string{
		"[lnops-ignore]\nchan.id = 888888888888888888\nstrategy = ignore",
		"[override-926400119142285314]\nchan.id = 926400119142285314\nstrategy = static\nfee_ppm = 5000\nbase_fee_msat = 0\nmin_fee_ppm_delta = 100",
		"[empty]\nchan.max_local_balance = 100000\nstrategy = static\nfee_ppm = 6000",
		"[full]\nchan.min_ratio = 0.9\nstrategy = static\nfee_ppm = 100",
		"[default]\nstrategy = proportional\nmin_fee_ppm = 2500\nmax_fee_ppm = 3000\nbase_fee_msat = 0",
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("config misses %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "inbound") || strings.Contains(cfg, "disable") {
		t.Fatal("config must not touch inbound fees or disable channels")
	}

	l := DefaultLimits()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := FeePolicyRisk(sims, time.Time{}, now, l)
	// 100 -> 5000 is the largest step: red.
	if r.Level != RiskRed || !strings.Contains(r.LineJA(), "🔴") {
		t.Fatalf("risk: %+v", r)
	}
	if lines := SimLinesJA(sims); len(lines) != 5 || !strings.Contains(strings.Join(lines, "\n"), "変更なし") {
		t.Fatalf("sim lines: %v", lines)
	}
	if tbl := strings.Join(p.TableJA(), "\n"); !strings.Contains(tbl, "2500〜3000 ppm（残高に比例）") || !strings.Contains(tbl, "自分側 100000 sat 以下") {
		t.Fatalf("table: %s", tbl)
	}
	if p.SHA() == "" || p.SHA() != parse(t, initialPolicyJSON).SHA() {
		t.Fatal("sha must be stable")
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }

func TestFeePolicyConflictAndIgnores(t *testing.T) {
	fee := Proposal{Type: ActionFeeUpdate, Decision: DecisionAccept, Action: map[string]any{"fee_ppm": 300.0}}
	if FeePolicyConflict(fee) == "" {
		t.Error("fee_update must conflict with an active fee policy")
	}
	fee.Decision = DecisionSkip
	if FeePolicyConflict(fee) != "" {
		t.Error("a skip never conflicts")
	}
	exp := Proposal{Type: ActionExperimentStart, Decision: DecisionAccept, Action: map[string]any{"variable": "fee_ppm"}}
	if FeePolicyConflict(exp) == "" {
		t.Error("a fee_ppm experiment must conflict")
	}
	exp.Action["variable"] = "inbound_fee_ppm"
	if FeePolicyConflict(exp) != "" {
		t.Error("an inbound experiment does not conflict")
	}
	if FeePolicyConflict(Proposal{Type: ActionInboundFeeUpdate, Decision: DecisionAccept}) != "" {
		t.Error("inbound updates do not conflict")
	}

	chs := []FeeChannel{{ChanID: "1", LocalSat: 50, RemoteSat: 50, FeePPM: 100}, {ChanID: "2", LocalSat: 50, RemoteSat: 50, FeePPM: 100}}
	ids := MarkFeeIgnores(chs, map[string]string{"2": "fee_ppm experiment EXP-006"})
	if len(ids) != 1 || ids[0] != "2" || !chs[1].Ignore || chs[0].Ignore {
		t.Fatalf("ignores: %v %+v", ids, chs)
	}
	min, max := int64(500), int64(900)
	pol := FeePolicy{Default: FeeRule{Strategy: "proportional", MinFeePPM: &min, MaxFeePPM: &max}, MinFeePPMDelta: 100}
	sims := pol.Simulate(chs)
	if sims[1].Band != "ignore" || sims[1].Note != "fee_ppm experiment EXP-006" || sims[1].Change {
		t.Errorf("ignored channel simulated as %+v", sims[1])
	}
	if !strings.Contains(pol.RenderChargeConfig(ids), "chan.id = 2\nstrategy = ignore") {
		t.Error("config must tell charge-lnd to ignore channel 2")
	}
}
