package ops

import (
	"testing"
	"time"
)

func TestOpenRunLifecycle(t *testing.T) {
	q := &Queue{ProposalDir: t.TempDir(), StateDir: t.TempDir()}
	now := time.Date(2026, 12, 20, 3, 30, 0, 0, time.UTC)
	if err := q.StartRun(OpenRun{RunID: "run-a", Job: "daily", StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	if o, ok := q.LoadOpenRun("run-a", now.Add(time.Hour)); !ok || o.Job != "daily" {
		t.Fatalf("open run: %+v %v", o, ok)
	}
	if _, ok := q.LoadOpenRun("run-a", now.Add(OpenRunMaxAge+time.Minute)); ok {
		t.Fatal("a run older than OpenRunMaxAge must not continue")
	}
	for _, bad := range []string{"", "x", "run-../../etc", "run-a/b"} {
		if _, ok := q.LoadOpenRun(bad, now); ok {
			t.Fatalf("bad run id %q accepted", bad)
		}
	}
	if n := q.CountSubmitted("run-a", 1); n != 1 {
		t.Fatalf("count %d", n)
	}
	if n := q.CountSubmitted("run-a", 1); n != 2 {
		t.Fatalf("count %d", n)
	}
	if n := q.CountSubmitted("run-x", 1); n != -1 {
		t.Fatalf("unknown run must return -1, got %d", n)
	}
	// Starting a new run much later removes the stale one.
	if err := q.StartRun(OpenRun{RunID: "run-b", Job: "weekly", StartedAt: now.Add(7 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if n := q.CountSubmitted("run-a", 0); n != -1 {
		t.Fatal("stale run file should have been removed")
	}
	q.EndOpenRun("run-b")
	if _, ok := q.LoadOpenRun("run-b", now.Add(7*time.Hour)); ok {
		t.Fatal("ended run still open")
	}
}
