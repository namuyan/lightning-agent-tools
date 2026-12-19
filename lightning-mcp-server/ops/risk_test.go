package ops

import (
	"strings"
	"testing"
	"time"
)

func TestRiskLevels(t *testing.T) {
	for _, c := range []struct {
		r    float64
		want string
	}{{0.5, RiskGreen}, {1, RiskGreen}, {1.6, RiskYellow}, {2, RiskYellow}, {2.1, RiskRed}, {77, RiskRed}} {
		if got := RiskLevel(c.r); got != c.want {
			t.Errorf("%v: got %s want %s", c.r, got, c.want)
		}
	}
}

func TestPolicyRisk(t *testing.T) {
	l := DefaultLimits() // step 25%, interval 24 h
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	r := PolicyRisk(ActionFeeUpdate, map[string]any{"fee_ppm": 2800.0}, 3500, 0, time.Time{}, now, l)
	if r.Level != RiskGreen || r.Exceeded() {
		t.Fatalf("20%% step must be green: %+v", r)
	}
	r = PolicyRisk(ActionFeeUpdate, map[string]any{"fee_ppm": 3611.0}, 6000, 0, time.Time{}, now, l)
	if r.Level != RiskYellow || !strings.Contains(r.First(), "exceeds 25%") || !strings.Contains(r.LineJA(), "🟡") {
		t.Fatalf("39.8%% step must be yellow: %+v %s", r, r.LineJA())
	}
	r = PolicyRisk(ActionFeeUpdate, map[string]any{"fee_ppm": 2034.0}, 100, 0, time.Time{}, now, l)
	if r.Level != RiskRed {
		t.Fatalf("100 -> 2034 must be red: %+v", r)
	}
	// Interval: 12 h of 24 h is ratio 2 (yellow), the step is fine.
	r = PolicyRisk(ActionFeeUpdate, map[string]any{"fee_ppm": 3000.0}, 2800, 0, now.Add(-12*time.Hour), now, l)
	if r.Level != RiskYellow || !strings.Contains(r.First(), "minimum interval") {
		t.Fatalf("interval: %+v", r)
	}
	// max_htlc only has the interval.
	r = PolicyRisk(ActionMaxHTLCUpdate, map[string]any{"max_htlc_msat": 1.0}, 2800, 0, time.Time{}, now, l)
	if r.Exceeded() {
		t.Fatalf("max_htlc without recent change: %+v", r)
	}
	if !strings.Contains(r.LineJA(), "目安の範囲内") || !strings.Contains(r.Text(), "within guide limits") {
		t.Fatalf("green texts: %s / %s", r.LineJA(), r.Text())
	}
}

func TestStaleFields(t *testing.T) {
	rec := map[string]any{"fee_ppm": float64(3700), "base_fee_msat": float64(0), "local_ratio": 0.04}
	if st := StaleFields(rec, map[string]int64{"fee_ppm": 3700, "base_fee_msat": 0, "inbound_fee_ppm": 0}); len(st) != 0 {
		t.Fatalf("unchanged: %v", st)
	}
	st := StaleFields(rec, map[string]int64{"fee_ppm": 6000, "base_fee_msat": 0})
	if len(st) != 1 || !strings.Contains(st[0], "fee_ppm is now 6000 (was 3700") {
		t.Fatalf("changed: %v", st)
	}
	if st := StaleFields(nil, map[string]int64{"fee_ppm": 6000}); len(st) != 0 {
		t.Fatal("free-form proposals have no recorded values")
	}
}
