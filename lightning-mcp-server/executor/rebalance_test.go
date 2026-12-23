package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	_ "modernc.org/sqlite"
)

type fakeNode struct{ Node }

func (fakeNode) CurrentPolicy(context.Context, string) (CurrentPolicy, error) {
	return CurrentPolicy{Known: true, FeePPM: 3644}, nil
}

func (fakeNode) RebalanceSide(_ context.Context, id string) (RebalanceSide, error) {
	s := RebalanceSide{Known: true, Active: true, CapacitySat: 10_000_000, LocalSat: 8_000_000, FeePPM: 501}
	if id == "222222" {
		s.LocalSat, s.FeePPM = 1_500_000, 3644
	}
	return s, nil
}

type fakeRebalancer struct {
	err   error
	parts []ops.RebalancePart
	paid  int
	hook  func()
}

func (f *fakeRebalancer) Quote(context.Context, string, string, int64) (int64, error) {
	return 430, nil
}

func (f *fakeRebalancer) Rebalance(_ context.Context, _, _ string, _, _ int64, reserve func(string) error) (RebalanceResult, error) {
	h := fmt.Sprintf("%02x", f.paid)
	f.paid++
	if err := reserve(h); err != nil {
		return RebalanceResult{Hash: h}, err
	}
	if f.hook != nil {
		f.hook()
	}
	return RebalanceResult{Hash: h, Parts: f.parts}, f.err
}

func TestApproveRebalance(t *testing.T) {
	now := time.Now()
	setup := func(f *fakeRebalancer) (*Executor, string) {
		t.Helper()
		dir := t.TempDir()
		s, err := ops.Open(filepath.Join(dir, "ops.db"), false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		if err := s.Migrate(); err != nil {
			t.Fatal(err)
		}
		g := DefaultGuardrails()
		g.DryRun, g.Limits.FixedMarginSat = false, 50_000
		p := prop(ops.ActionRebalance, map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 860.0})
		p.ID, p.Target.ChanID, p.Source = "20261223-reb-0001", "222222", "agent"
		p.ReviewAfter = now.AddDate(0, 0, 7).Format("2006-01-02")
		if err := ops.WriteJSON(filepath.Join(dir, "pending", p.ID+".json"), p, 0o600); err != nil {
			t.Fatal(err)
		}
		return &Executor{G: g, Store: s, ApprovalsDir: dir, Node: fakeNode{}, Rebalancer: f,
			HaltFile: filepath.Join(dir, "HALT"), Queue: &ops.Queue{}}, p.ID
	}
	cost := func(e *Executor) int64 {
		b, err := e.Store.Budget(0)
		if err != nil {
			t.Fatal(err)
		}
		return b.Rebalance24hSat
	}
	open := func(e *Executor) int {
		r, err := e.Store.InflightRebalances()
		if err != nil {
			t.Fatal(err)
		}
		return len(r)
	}

	ok := &fakeRebalancer{parts: []ops.RebalancePart{{Ref: "rebalance:00:1", TS: now.Unix(), From: "111111", To: "222222", AmountSat: 500_000, CostSat: 215}}}
	e, id := setup(ok)
	ok.hook = func() {
		if c := cost(e); c != 430 {
			t.Errorf("the worst case must be reserved while paying, got %d", c)
		}
		if _, err := e.Approve(context.Background(), id); err == nil {
			t.Error("a second approval while paying must be refused")
		}
	}
	if r, err := e.Approve(context.Background(), id); err != nil || r != "executed" || ok.paid != 1 {
		t.Fatalf("%s %v paid=%d", r, err, ok.paid)
	}
	if cost(e) != 215 || open(e) != 0 {
		t.Fatalf("actual cost must replace the reservation: %d, open %d", cost(e), open(e))
	}

	e, id = setup(&fakeRebalancer{err: fmt.Errorf("%w: NO_ROUTE", ErrRebalanceFailed)})
	if r, err := e.Approve(context.Background(), id); err != nil || r != "error" || cost(e) != 0 || open(e) != 0 {
		t.Fatalf("failed payment: %s %v cost=%d", r, err, cost(e))
	}

	e, id = setup(&fakeRebalancer{err: fmt.Errorf("%w: timeout", ErrRebalanceInFlight)})
	if r, err := e.Approve(context.Background(), id); err != nil || r != "error" || cost(e) != 430 || open(e) != 1 {
		t.Fatalf("in flight: %s %v cost=%d open=%d", r, err, cost(e), open(e))
	}

	f := &fakeRebalancer{}
	e, id = setup(f)
	e.G.DryRun = true
	if r, err := e.Approve(context.Background(), id); err != nil || r != "dry_run" || f.paid != 0 {
		t.Fatalf("dry-run must not pay: %s %v paid=%d", r, err, f.paid)
	}
	if _, err := os.Stat(e.HaltFile); err == nil {
		t.Fatal("no HALT")
	}
}
