package executor

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	meKey   = "02" + strings.Repeat("aa", 32)
	peerKey = "02" + strings.Repeat("bb", 32)
	midKey  = "02" + strings.Repeat("cc", 32)
	srcKey  = "02" + strings.Repeat("dd", 32)
)

// probeLN answers like lnd. Any call that is not listed here (AddInvoice
// above all) panics: the embedded interface is nil.
type probeLN struct {
	lnrpc.LightningClient
	lookupErr error
	lookups   []string
	log       *[]string
}

func (f *probeLN) GetInfo(context.Context, *lnrpc.GetInfoRequest, ...grpc.CallOption) (*lnrpc.GetInfoResponse, error) {
	return &lnrpc.GetInfoResponse{IdentityPubkey: meKey}, nil
}

func (f *probeLN) ListChannels(context.Context, *lnrpc.ListChannelsRequest, ...grpc.CallOption) (*lnrpc.ListChannelsResponse, error) {
	return &lnrpc.ListChannelsResponse{Channels: []*lnrpc.Channel{{ChanId: 11, RemotePubkey: srcKey}, {ChanId: 22, RemotePubkey: peerKey}}}, nil
}

func (f *probeLN) LookupInvoice(_ context.Context, h *lnrpc.PaymentHash, _ ...grpc.CallOption) (*lnrpc.Invoice, error) {
	f.lookups = append(f.lookups, hex.EncodeToString(h.RHash))
	*f.log = append(*f.log, "lookup")
	return &lnrpc.Invoice{}, f.lookupErr
}

type probeRouter struct {
	routerrpc.RouterClient
	reqs []*routerrpc.SendPaymentRequest
	pay  *lnrpc.Payment
	log  *[]string
}

type payStream struct {
	routerrpc.Router_SendPaymentV2Client
	p *lnrpc.Payment
}

func (s payStream) Recv() (*lnrpc.Payment, error) { return s.p, nil }

func (f *probeRouter) SendPaymentV2(_ context.Context, r *routerrpc.SendPaymentRequest, _ ...grpc.CallOption) (routerrpc.Router_SendPaymentV2Client, error) {
	f.reqs = append(f.reqs, r)
	*f.log = append(*f.log, "send")
	return payStream{p: f.pay}, nil
}

func attempt(id uint64, code lnrpc.Failure_FailureCode, idx uint32) *lnrpc.HTLCAttempt {
	return &lnrpc.HTLCAttempt{AttemptId: id, Status: lnrpc.HTLCAttempt_FAILED,
		Failure: &lnrpc.Failure{Code: code, FailureSourceIndex: idx},
		Route: &lnrpc.Route{TotalFeesMsat: 1_300_001, Hops: []*lnrpc.Hop{
			{ChanId: 11, PubKey: srcKey}, {ChanId: 98, PubKey: midKey}, {ChanId: 99, PubKey: peerKey}, {ChanId: 22, PubKey: meKey}}}}
}

func payment(reason lnrpc.PaymentFailureReason, hs ...*lnrpc.HTLCAttempt) *lnrpc.Payment {
	return &lnrpc.Payment{Status: lnrpc.Payment_FAILED, FailureReason: reason, Htlcs: hs}
}

var (
	details = lnrpc.PaymentFailureReason_FAILURE_REASON_INCORRECT_PAYMENT_DETAILS
	noRoute = lnrpc.PaymentFailureReason_FAILURE_REASON_NO_ROUTE
	unknown = lnrpc.Failure_INCORRECT_OR_UNKNOWN_PAYMENT_DETAILS
	channel = lnrpc.Failure_TEMPORARY_CHANNEL_FAILURE
)

func newProber() (*LndRebalancer, *probeLN, *probeRouter, *[]string) {
	log := &[]string{}
	ln := &probeLN{lookupErr: status.Error(codes.NotFound, "unable to locate invoice"), log: log}
	rt := &probeRouter{pay: payment(details, attempt(1, unknown, 4)), log: log}
	return &LndRebalancer{LN: ln, Router: rt}, ln, rt, log
}

// The safety requirements of IMPL 18.10: no invoice, no preimage, a new
// random hash each time, looked up before anything is sent.
func TestProbeSafety(t *testing.T) {
	r, ln, rt, log := newProber()
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		var claimed string
		if _, err := r.Probe(context.Background(), "11", "22", 500_000, 2915, time.Minute, func(h string) error {
			claimed = h
			*log = append(*log, "claim")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		q := rt.reqs[i]
		h := hex.EncodeToString(q.PaymentHash)
		if len(q.PaymentHash) != 32 || seen[h] || h != ln.lookups[i] || h != claimed {
			t.Fatalf("hash %s: repeated, or not the one looked up (%s) and claimed (%s)", h, ln.lookups[i], claimed)
		}
		seen[h] = true
		if q.PaymentRequest != "" || len(q.DestCustomRecords) != 0 || len(q.PaymentAddr) != 0 || q.Amp {
			t.Fatalf("a probe must carry neither an invoice nor a preimage: %+v", q)
		}
		if hex.EncodeToString(q.Dest) != meKey || q.Amt != 500_000 || q.FeeLimitMsat != 1_457_500 || q.MaxParts != 1 || !q.AllowSelfPayment ||
			q.TimeoutSeconds != 60 || len(q.OutgoingChanIds) != 1 || q.OutgoingChanIds[0] != 11 || hex.EncodeToString(q.LastHopPubkey) != peerKey {
			t.Fatalf("request: %+v", q)
		}
	}
	if got := strings.Join((*log)[:3], " "); got != "lookup claim send" {
		t.Fatalf("order: %s", got)
	}

	for name, e := range map[string]error{"invoice exists": nil, "lnd error": errors.New("db closed"),
		"no permission": status.Error(codes.Unknown, "permission denied"), "lnd down": status.Error(codes.Unavailable, "x")} {
		r, ln, rt, _ := newProber()
		ln.lookupErr = e
		_, err := r.Probe(context.Background(), "11", "22", 500_000, 2915, time.Minute, func(string) error {
			t.Errorf("%s: claimed", name)
			return nil
		})
		if err == nil || len(rt.reqs) != 0 || (e == nil) != errors.Is(err, errProbeInvoice) {
			t.Errorf("%s: must not send: %v, sent %d", name, err, len(rt.reqs))
		}
	}
	r, _, rt, _ = newProber()
	if _, err := r.Probe(context.Background(), "11", "22", 500_000, 2915, time.Minute, func(string) error { return errors.New("no") }); err == nil || len(rt.reqs) != 0 {
		t.Fatal("a refused claim must not send")
	}
}

func TestProbeOutcome(t *testing.T) {
	read := func(p *lnrpc.Payment) (ProbeOutcome, error) { return probeOutcome(p, meKey, "11", "22", 500_000) }
	if o, err := read(payment(details, attempt(1, channel, 2), attempt(2, unknown, 4))); err != nil || !o.Passed || o.PPM != 2601 || o.Attempts != 2 {
		t.Fatalf("passed: %+v %v", o, err)
	}
	// lnd gives the same reason when the expiry was too soon at our node.
	if o, _ := read(payment(details, attempt(1, lnrpc.Failure_FINAL_EXPIRY_TOO_SOON, 4))); o.Passed {
		t.Fatal("not the refusal of an unknown hash")
	}
	if o, err := read(payment(noRoute, attempt(2, channel, 2), attempt(1, channel, 1))); err != nil || o.Passed || o.StuckAt != midKey || o.StuckNext != peerKey ||
		o.Reason != "FAILURE_REASON_NO_ROUTE / TEMPORARY_CHANNEL_FAILURE" {
		t.Fatalf("stopped in the middle, last attempt counts: %+v %v", o, err)
	}
	if o, _ := read(payment(noRoute, attempt(1, channel, 0))); o.StuckAt != meKey || o.StuckNext != srcKey {
		t.Fatalf("our own channel: %+v", o)
	}
	if o, err := read(payment(noRoute)); err != nil || o.Passed || o.StuckAt != "" || o.Attempts != 0 {
		t.Fatalf("no attempt: %+v %v", o, err)
	}
	// lnd drops the attempts after the payment has ended.
	if o, err := read(payment(details)); err != nil || !o.Passed || o.PPM != 0 {
		t.Fatalf("late: %+v %v", o, err)
	}
	if o, _ := read(payment(noRoute, attempt(1, lnrpc.Failure_UNREADABLE_FAILURE, 0))); o.StuckAt != "" {
		t.Fatalf("unreadable failure blames nobody: %+v", o)
	}
	if _, err := probeOutcome(payment(details, attempt(1, unknown, 4)), meKey, "12", "22", 500_000); err == nil {
		t.Fatal("a route through another channel is no result")
	}
	if _, err := read(&lnrpc.Payment{Status: lnrpc.Payment_SUCCEEDED}); err == nil {
		t.Fatal("a settled probe must be an error")
	}
}

type fakeProbeNode struct{ Node }

func (fakeProbeNode) ProbeChannels(context.Context) ([]ops.ChannelMetrics, error) {
	return []ops.ChannelMetrics{
		{ChanID: "11", PeerPubkey: srcKey, CapacitySat: 10_000_000, LocalSat: 8_000_000, Active: true, FeePPM: 281},
		{ChanID: "22", PeerPubkey: peerKey, CapacitySat: 10_000_000, LocalSat: 2_400_000, Active: true, FeePPM: 3644}}, nil
}
func (fakeProbeNode) NodeAlias(_ context.Context, k string) string { return "alias-" + k[2:4] }

type fakeProber struct {
	out         ProbeOutcome
	err, late   error
	quoteErr    error
	sent        int
	beforeClaim func()
}

func (f *fakeProber) Quote(context.Context, string, string, int64) (int64, error) {
	return 2500, f.quoteErr
}

func (f *fakeProber) Probe(_ context.Context, _, _ string, _, _ int64, _ time.Duration, claim func(string) error) (ProbeOutcome, error) {
	if f.beforeClaim != nil {
		f.beforeClaim()
	}
	if err := claim(fmt.Sprintf("%02x", f.sent)); err != nil {
		return ProbeOutcome{}, err
	}
	f.sent++
	return f.out, f.err
}

func (f *fakeProber) ProbeResult(context.Context, string, string, string, int64) (ProbeOutcome, error) {
	return f.out, f.late
}

func TestRunProbe(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	setup := func(f *fakeProber) *Executor {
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
		g := DefaultGuardrails() // dry-run is on
		g.Limits.ProbeEnabled = true
		return &Executor{G: g, Store: s, Node: fakeProbeNode{}, Prober: f, Now: func() time.Time { return now },
			HaltFile: filepath.Join(dir, "HALT"), MaintenanceFile: filepath.Join(dir, "MAINTENANCE"), Flags: &ops.Queue{StateDir: dir}}
	}
	pass := ProbeOutcome{Passed: true, PPM: 2601, Attempts: 1}
	start := now

	f := &fakeProber{out: pass}
	e := setup(f)
	if r := e.RunProbe(ctx, false); r.Result != ops.ProbePassed || r.Probe.AmountSat != 500_000 || r.Probe.MaxPPM != 2915 {
		t.Fatalf("%+v", r)
	}
	if r := e.RunProbe(ctx, false); r.Result != "skipped" || f.sent != 1 {
		t.Fatalf("interval: %+v", r)
	}
	for i := 2; i <= 4; i++ {
		if r := e.RunProbe(ctx, true); r.Result != ops.ProbePassed || f.sent != i {
			t.Fatalf("by hand %d: %+v", i, r)
		}
	}
	if r := e.RunProbe(ctx, true); r.Result != "skipped" || !strings.Contains(r.Why, "limit 4") || f.sent != 4 {
		t.Fatalf("the fifth: %+v", r)
	}
	if b, err := e.Store.Budget(0); err != nil || b.Rebalance24hSat != 0 || b.Spent30dSat != 0 {
		t.Fatalf("a probe uses no budget: %+v %v", b, err)
	}
	if m, _ := filepath.Glob(filepath.Join(e.Flags.StateDir, "flags", "*")); len(m) != 0 {
		t.Fatalf("a probe notifies nobody: %v", m)
	}

	for _, file := range []string{"HALT", "MAINTENANCE"} {
		f = &fakeProber{out: pass}
		e = setup(f)
		path := filepath.Join(filepath.Dir(e.HaltFile), file)
		touch := func() {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		f.beforeClaim = touch
		if r := e.RunProbe(ctx, true); f.sent != 0 || r.Result != "error" {
			t.Fatalf("%s set just before sending: %+v", file, r)
		}
		if r := e.RunProbe(ctx, true); f.sent != 0 || r.Result != "skipped" || !strings.Contains(r.Why, file) {
			t.Fatalf("%s: %+v", file, r)
		}
	}
	f = &fakeProber{out: pass}
	e = setup(f)
	e.G.Limits.ProbeEnabled = false
	if r := e.RunProbe(ctx, true); r.Result != "skipped" || f.sent != 0 {
		t.Fatalf("disabled: %+v", r)
	}

	// No answer from lnd is no result and is tried again.
	f = &fakeProber{quoteErr: status.Error(codes.Unavailable, "down")}
	e = setup(f)
	if r := e.RunProbe(ctx, false); r.Result != "error" {
		t.Fatalf("%+v", r)
	}
	f.quoteErr, f.out = nil, ProbeOutcome{Reason: "FAILURE_REASON_NO_ROUTE", StuckAt: midKey, StuckNext: peerKey, Attempts: 3}
	if r := e.RunProbe(ctx, false); r.Result != ops.ProbeFailed || r.Probe.StuckAt != "alias-cc" || r.Probe.StuckNext != "alias-bb" {
		t.Fatalf("%+v", r)
	}

	// In flight: nothing else is sent until lnd has a result.
	f = &fakeProber{err: ErrRebalanceInFlight, late: ErrRebalanceInFlight}
	e = setup(f)
	if r := e.RunProbe(ctx, false); r.Result != ops.ProbeInFlight {
		t.Fatalf("%+v", r)
	}
	now = start.Add(7 * time.Hour)
	if r := e.RunProbe(ctx, false); r.Result != "skipped" || f.sent != 1 {
		t.Fatalf("still open: %+v", r)
	}
	f.late, f.err, f.out = nil, nil, pass
	if r := e.RunProbe(ctx, false); r.Result != ops.ProbePassed || f.sent != 2 {
		t.Fatalf("settled, then the next: %+v", r)
	}
	if s, err := e.Store.ProbeSummary("22", now, 60); err != nil || s.Total != 2 || s.Passed != 2 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestProbeGuardrails(t *testing.T) {
	g, err := LoadGuardrails("../deploy/guardrails.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	l := g.Limits
	if l.ProbeEnabled || l.ProbeDailyMax != 4 || l.ProbeAmountSat != 500_000 || l.ProbeTimeoutSec != 60 || l.ProbeFreshMin != 60 {
		t.Fatalf("%+v", l)
	}
	g.Limits.ProbeAmountSat = l.RebalanceMaxAmountSat + 1
	if g.Validate() == nil {
		t.Fatal("more than a rebalance may move")
	}
}

func TestProbeOnApprovalScreen(t *testing.T) {
	s, err := ops.Open(filepath.Join(t.TempDir(), "ops.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	p := prop(ops.ActionRebalance, map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 860.0})
	p.Target.ChanID = "222222"
	g := DefaultGuardrails()
	g.Limits.FixedMarginSat = 50_000
	e := &Executor{G: g, Store: s, Node: fakeNode{}, Rebalancer: &fakeRebalancer{}}
	notes := func() (Decision, string) {
		ec, err := e.context(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		d, r := g.EvaluateRisk(p, ec)
		return d, ops.ApprovalTextJA(p, "", &r)
	}
	before, text := notes()
	if strings.Contains(text, "探査") {
		t.Fatal(text)
	}
	if _, err := s.ClaimProbe(ops.Probe{TS: time.Now().Unix(), FromChan: "111111", ToChan: "222222", Status: ops.ProbeFailed, Reason: ops.ProbeNoRoute}, 4); err != nil {
		t.Fatal(err)
	}
	after, text := notes()
	if before != after || strings.Count(text, "探査（7日）: 1回中0回通過、主な詰まり 経路なし、最新 ") != 1 {
		t.Fatalf("%+v %+v\n%s", before, after, text)
	}
}
