package ops

import (
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// A calculated day without candidates must read as "today: none", not as the
// last day that had some.
func TestCandidatesDateWithoutCandidates(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "ops.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	day := func(date string, cands ...Candidate) {
		t.Helper()
		if err := s.SaveHealth(date, []HealthRow{{Date: date, Result: HealthResult{ChanID: "1", Label: HealthHealthy}}}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReplaceCandidates(date, cands); err != nil {
			t.Fatal(err)
		}
	}
	want := func(date string, n int) {
		t.Helper()
		if d, c, err := s.Candidates("", "open"); err != nil || d != date || len(c) != n {
			t.Fatalf("got %s with %d candidates (%v), want %s with %d", d, len(c), err, date, n)
		}
	}
	want("", 0)
	day("2026-12-20", Candidate{ID: "cand-20261220-0001", Date: "2026-12-20", Kind: "open"})
	want("2026-12-20", 1)
	day("2026-12-21")
	want("2026-12-21", 0)
	day("2026-12-22", Candidate{ID: "cand-20261222-0001", Date: "2026-12-22", Kind: "open"})
	want("2026-12-22", 1)
}
