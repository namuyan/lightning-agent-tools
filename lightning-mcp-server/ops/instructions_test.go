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

func TestInstructionsForJob(t *testing.T) {
	src := "# A\nVersion: 1\n\n## 5. P\n\n<!-- jobs: daily,weekly -->\n### 5.1 Easy\ne\n\n<!-- jobs: weekly -->\n### 5.6 Exp\nx\n#### sub\ny\n\n### 5.4 Rej\nr\n\n## 6. Jobs\n\n<!-- jobs: daily -->\n### 6.1 daily\nd\n\n<!-- jobs: weekly -->\n### 6.2 weekly\nw\n\n## 7. End\nz\n"
	in := Instructions{Content: src}
	d, om := in.ForJob("daily")
	for _, want := range []string{"5.1 Easy", "5.4 Rej", "6.1 daily", "7. End"} {
		if !strings.Contains(d.Content, want) {
			t.Fatalf("daily misses %q:\n%s", want, d.Content)
		}
	}
	for _, not := range []string{"5.6 Exp", "#### sub", "6.2 weekly", "<!--"} {
		if strings.Contains(d.Content, not) {
			t.Fatalf("daily must not have %q:\n%s", not, d.Content)
		}
	}
	if len(om) != 2 {
		t.Fatalf("omitted: %v", om)
	}
	full, om := in.ForJob("")
	if !strings.Contains(full.Content, "6.2 weekly") || len(om) != 0 {
		t.Fatal("no job: whole file")
	}
	a, _ := in.ForJob("alert")
	if strings.Contains(a.Content, "5.1 Easy") || !strings.Contains(a.Content, "7. End") {
		t.Fatalf("alert:\n%s", a.Content)
	}
}
