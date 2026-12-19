package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadInstructions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "AGENT.md")
	if err := os.WriteFile(p, []byte("# AGENT.md\n\nVersion: 1.5 (test)\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := ReadInstructions(p)
	if err != nil {
		t.Fatal(err)
	}
	if in.Version != "1.5" || len(in.SHA256) != 12 || !strings.Contains(in.Content, "body") {
		t.Fatalf("got %+v", in.InstructionsInfo)
	}
	if info := InstructionsInfoOf(p); info.SHA256 != in.SHA256 || info.Error != "" {
		t.Fatalf("info %+v", info)
	}
	if info := InstructionsInfoOf(filepath.Join(dir, "missing.md")); info == nil || info.Error == "" {
		t.Fatal("missing file must give an error description")
	}
	if InstructionsInfoOf("") != nil {
		t.Fatal("no path: nil")
	}
	if _, err := ReadInstructions(""); err == nil {
		t.Fatal("empty path must fail")
	}
}

func TestApprovalTextJA(t *testing.T) {
	p := Proposal{ID: "20261219-fee-0002", Type: ActionFeeUpdate, Target: Target{ChanID: "123"},
		Action: map[string]any{"fee_ppm": float64(2800)}, Current: map[string]any{"fee_ppm": float64(3500)},
		Rationale: "ratio 0.03, 14 forwards", ReviewAfter: "2026-12-26",
		Prediction: &Prediction{Metric: "local_ratio", Op: PredAtLeast, Value: 0.02, ByDays: 7, Confidence: "medium"}}
	s := ApprovalTextJA(p, "within guardrails", nil)
	for _, want := range []string{"手数料の変更", "20261219-fee-0002", "fee_ppm: 3500 → 2800", "エージェントの説明（英語）", "ratio 0.03", "7日以内に local_ratio が 0.02 以上（確信度：中）", "見直し: 2026-12-26"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
	p.SummaryJA = "残高が3%まで減ったので手数料を下げずに様子を見る案です。"
	if s := ApprovalTextJA(p, "", nil); !strings.Contains(s, "エージェントの説明:\n残高が3%") || strings.Contains(s, "ratio 0.03") {
		t.Fatalf("summary_ja must replace the English rationale:\n%s", s)
	}
}

func TestSummaryJAValidation(t *testing.T) {
	sp := ShortProposal{FromCandidate: "cand-20261219-0001", Decision: DecisionSkip,
		Rationale: "ratio 0.03 and 14 forwards", SummaryJA: strings.Repeat("あ", MaxSummaryJARunes+1)}
	if err := ValidateShort(sp); err == nil || !strings.Contains(err.Error(), "summary_ja is too long") {
		t.Fatalf("want length error, got %v", err)
	}
	sp.SummaryJA = strings.Repeat("あ", MaxSummaryJARunes)
	if err := ValidateShort(sp); err != nil {
		t.Fatal(err)
	}
}
