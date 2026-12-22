package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestDiaryEntriesAndRendering(t *testing.T) {
	jst := time.FixedZone("JST", 9*3600)
	d := &Diary{Dir: filepath.Join(t.TempDir(), "diary"), Loc: jst}
	end := time.Date(2026, 12, 20, 18, 41, 0, 0, time.UTC)
	// 18:30 UTC is 03:30 on the next day for the owner.
	e := DiaryEntry{RunID: "run-20261220-1830-daily", EndedAt: end, Since: end.Add(-24 * time.Hour),
		Body:  "# 事実欄（サーバーが記録）\n**2 件**を見た <!-- x\n===\n```\nopen",
		Facts: []DiarySection{{Title: "予算", Lines: []string{"- 残り 1"}}}}
	for i := 0; i < 2; i++ {
		if err := d.Save(e); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(d.Dir, "2026-12-21.md"))
	if err != nil {
		t.Fatal(err)
	}
	md := string(b)
	if strings.Count(md, "\n## 03:30 daily") != 1 {
		t.Fatalf("one entry per run:\n%s", md)
	}
	if strings.Count(md, "\n### 事実欄") != 1 || !strings.Contains(md, "#### 事実欄") {
		t.Fatalf("the agent must not open a facts section:\n%s", md)
	}
	if strings.Contains(md, " <!--") || strings.Contains(md, "\n===") || strings.Count(md, "```")%2 != 0 {
		t.Fatalf("body not neutralised:\n%s", md)
	}
	if err := d.Save(DiaryEntry{RunID: "run-20261222-1830-daily", EndedAt: end.AddDate(0, 0, 2), Body: ""}); err != nil {
		t.Fatal(err)
	}
	idx := d.IndexMarkdown(end.AddDate(0, 0, 2), true)
	for _, want := range []string{"(2026-12-21.md)", "2 件を見た", "2026-12-22（火） 実行の記録なし", "（本文なし）"} {
		if !strings.Contains(idx, want) {
			t.Fatalf("index misses %q:\n%s", want, idx)
		}
	}
	if err := d.Save(DiaryEntry{RunID: "run-../../x"}); err == nil {
		t.Fatal("a bad run id must be refused")
	}
}

func TestCleanDiaryBodyCountsCharacters(t *testing.T) {
	s, cut := CleanDiaryBody(strings.Repeat("あ", MaxDiaryRunes))
	if cut || utf8.RuneCountInString(s) != MaxDiaryRunes {
		t.Fatal("the limit is in characters, not bytes")
	}
	s, cut = CleanDiaryBody(strings.Repeat("あ", MaxDiaryRunes+5))
	if !cut || !utf8.ValidString(s) || utf8.RuneCountInString(s) != MaxDiaryRunes {
		t.Fatal("must cut at the limit")
	}
}

func TestDiarySince(t *testing.T) {
	q := &Queue{StateDir: t.TempDir()}
	now := time.Date(2026, 12, 21, 18, 40, 0, 0, time.UTC)
	const id = "run-20261221-1830-daily"
	if got := q.DiarySince(id, now); !got.Equal(now.Add(-24 * time.Hour)) {
		t.Fatalf("no earlier run: %v", got)
	}
	prev := now.Add(-23 * time.Hour)
	for _, r := range []RunRecord{{RunID: "run-20261220-1830-daily", Job: "daily", EndedAt: prev},
		{RunID: "run-20261220-1930-weekly", Job: "weekly", EndedAt: prev.Add(time.Hour)},
		{RunID: id, Job: "daily", EndedAt: now}} {
		if err := q.SaveRun(r); err != nil {
			t.Fatal(err)
		}
	}
	if got := q.DiarySince(id, now); !got.Equal(prev) {
		t.Fatalf("previous run of the same job: %v", got)
	}
}

func TestMDEscape(t *testing.T) {
	if got := MDEscape("[a](b)\n\u202e*x*"); got != `\[a\]\(b\) \*x\*` {
		t.Fatalf("%q", got)
	}
	if fmtSat(-1234567) != "-1,234,567" || fmtSat(999) != "999" {
		t.Fatal("fmtSat")
	}
}

func TestReasonJA(t *testing.T) {
	for in, want := range map[string]string{
		"watch: one-way flow: outbound forwards only (inbound forwards: none on record)": "片方向：出ていくフォワードだけ（入ってくるフォワードは記録なし）",
		"danger: local ratio 0.90 outside 10-90% for 12 days":                            "自分側の割合 0.90 が 10〜90% の外に 12 日",
		"watch: peer uptime 88.5% (7d)":                                                  "相手の稼働率 88.5%（7日）",
		"watch: something [new]":                                                         `something \[new\]`,
	} {
		if got := ReasonJA(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}
