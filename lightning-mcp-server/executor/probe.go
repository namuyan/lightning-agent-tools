package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/nodegrpc"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Prober sends payments that cannot settle (IMPL 18.10).
type Prober interface {
	Quote(ctx context.Context, fromChan, toChan string, amountSat int64) (ppm int64, err error)
	// Probe sends one. claim is called with the payment hash right before
	// sending; if it fails, nothing is sent.
	Probe(ctx context.Context, fromChan, toChan string, amountSat, maxFeePPM int64, timeout time.Duration,
		claim func(hash string) error) (ProbeOutcome, error)
	// ProbeResult looks up a probe sent earlier. The error is
	// ErrRebalanceInFlight while there is no result.
	ProbeResult(ctx context.Context, hash, fromChan, toChan string, amountSat int64) (ProbeOutcome, error)
}

// ProbeNode reads what a probe is planned with, live.
type ProbeNode interface {
	ProbeChannels(ctx context.Context) ([]ops.ChannelMetrics, error)
	NodeAlias(ctx context.Context, pubkey string) string
}

// ProbeOutcome is the result of a probe that was sent.
type ProbeOutcome struct {
	Passed bool
	PPM    int64
	Reason string
	// Pubkeys of the node that refused and the one it should have forwarded
	// to ("" = unknown).
	StuckAt, StuckNext string
	Attempts           int
}

// probeGrace is how long we wait for HTLCs that are already out after lnd
// stopped starting new attempts.
const probeGrace = time.Minute

var errProbeInvoice = errors.New("an invoice with this payment hash exists")

// newProbeHash returns 32 random bytes to be used as a payment hash. No
// preimage exists: it is not the hash of anything we know.
func newProbeHash() ([]byte, error) {
	h := make([]byte, 32)
	_, err := rand.Read(h)
	return h, err
}

// ensureNoInvoice succeeds only if lnd says that it has no such invoice. Any
// other answer, including an error, means: do not send.
func (r *LndRebalancer) ensureNoInvoice(ctx context.Context, hash []byte) error {
	_, err := r.LN.LookupInvoice(ctx, &lnrpc.PaymentHash{RHash: hash})
	switch {
	case err == nil:
		return errProbeInvoice
	case status.Code(err) == codes.NotFound:
		return nil
	case strings.Contains(err.Error(), "permission denied"):
		return fmt.Errorf("rebalance.macaroon may not call LookupInvoice; make it again (docs/lnops.md, Probes): %w", err)
	}
	return fmt.Errorf("look up invoice: %w", err)
}

// Probe implements Prober. It never creates an invoice and never has a
// preimage, so the payment cannot settle: our own node refuses it at the end.
func (r *LndRebalancer) Probe(ctx context.Context, from, to string, amt, maxPPM int64, timeout time.Duration,
	claim func(hash string) error) (ProbeOutcome, error) {

	var out ProbeOutcome
	if amt <= 0 || maxPPM <= 0 || timeout < time.Second {
		return out, fmt.Errorf("amount, fee limit and timeout must be positive")
	}
	fromID, err := strconv.ParseUint(from, 10, 64)
	if err != nil {
		return out, fmt.Errorf("bad chan_id %q", from)
	}
	self, err := r.pubkey(ctx)
	if err != nil {
		return out, err
	}
	dest, err := hex.DecodeString(self)
	if err != nil {
		return out, err
	}
	peer, err := r.lastHop(ctx, from, to)
	if err != nil {
		return out, err
	}
	hop, err := hex.DecodeString(peer)
	if err != nil {
		return out, err
	}
	hash, err := newProbeHash()
	if err != nil {
		return out, err
	}
	if err := r.ensureNoInvoice(ctx, hash); err != nil {
		return out, fmt.Errorf("not sending: %w", err)
	}
	if err := claim(hex.EncodeToString(hash)); err != nil {
		return out, err
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout+probeGrace)
	defer cancel()
	p, err := r.pay(pctx, &routerrpc.SendPaymentRequest{
		Dest: dest, Amt: amt, PaymentHash: hash, TimeoutSeconds: int32(timeout / time.Second),
		FeeLimitMsat:    amt * maxPPM / 1000,
		OutgoingChanIds: []uint64{fromID}, LastHopPubkey: hop,
		AllowSelfPayment: true, MaxParts: 1, NoInflightUpdates: true,
	}, hash)
	if errors.Is(err, errNotStarted) {
		return out, err
	}
	if err != nil {
		return out, fmt.Errorf("%w: %v", ErrRebalanceInFlight, err)
	}
	return probeOutcome(p, self, from, to, amt)
}

// ProbeResult implements Prober.
func (r *LndRebalancer) ProbeResult(ctx context.Context, hash, from, to string, amt int64) (ProbeOutcome, error) {
	self, err := r.pubkey(ctx)
	if err != nil {
		return ProbeOutcome{}, err
	}
	h, err := hex.DecodeString(hash)
	if err != nil {
		return ProbeOutcome{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The first message is the current state.
	st, err := r.Router.TrackPaymentV2(tctx, &routerrpc.TrackPaymentRequest{PaymentHash: h})
	if err != nil {
		return ProbeOutcome{}, err
	}
	p, err := st.Recv()
	if status.Code(err) == codes.NotFound {
		return ProbeOutcome{}, fmt.Errorf("%w: %v", errNotStarted, err)
	}
	if err != nil {
		return ProbeOutcome{}, err
	}
	if p.Status != lnrpc.Payment_SUCCEEDED && p.Status != lnrpc.Payment_FAILED {
		return ProbeOutcome{}, ErrRebalanceInFlight
	}
	return probeOutcome(p, self, from, to, amt)
}

// probeOutcome reads the final state of a probe. An error means that it is
// no valid result.
func probeOutcome(p *lnrpc.Payment, self, from, to string, amt int64) (ProbeOutcome, error) {
	out := ProbeOutcome{Attempts: len(p.Htlcs)}
	if p.Status != lnrpc.Payment_FAILED {
		return out, fmt.Errorf("a probe ended as %s, which must not happen: %s", p.Status, p.PaymentHash)
	}
	var last *lnrpc.HTLCAttempt
	for _, h := range p.Htlcs {
		if h.Failure != nil && h.Route != nil && len(h.Route.Hops) > 0 && (last == nil || h.AttemptId > last.AttemptId) {
			last = h
		}
	}
	out.Reason = p.FailureReason.String()
	if last == nil {
		// lnd found no route to try, or the result is a late one: lnd deletes
		// the failed attempts of a finished payment. The reason remains, the
		// price and the place do not.
		if p.FailureReason == lnrpc.PaymentFailureReason_FAILURE_REASON_INCORRECT_PAYMENT_DETAILS {
			out.Passed, out.Reason = true, ""
		}
		return out, nil
	}
	hops, idx := last.Route.Hops, int(last.Failure.FailureSourceIndex)
	first, end := hops[0], hops[len(hops)-1]
	if strconv.FormatUint(first.ChanId, 10) != from || strconv.FormatUint(end.ChanId, 10) != to || end.PubKey != self {
		return out, fmt.Errorf("lnd used another route than %s → %s", from, to)
	}
	if p.FailureReason == lnrpc.PaymentFailureReason_FAILURE_REASON_INCORRECT_PAYMENT_DETAILS &&
		last.Failure.Code == lnrpc.Failure_INCORRECT_OR_UNKNOWN_PAYMENT_DETAILS && idx == len(hops) {
		out.Passed, out.Reason, out.PPM = true, "", ops.PPMOf(last.Route.TotalFeesMsat, amt)
		return out, nil
	}
	out.Reason += " / " + last.Failure.Code.String()
	// Index 0 is our own node, i the node at the end of hop i-1. Without a
	// readable failure lnd does not know who it was.
	if c := last.Failure.Code; c == lnrpc.Failure_UNKNOWN_FAILURE || c == lnrpc.Failure_UNREADABLE_FAILURE || idx > len(hops) {
		return out, nil
	}
	if idx == 0 {
		out.StuckAt = self
	} else {
		out.StuckAt = hops[idx-1].PubKey
	}
	if idx < len(hops) {
		out.StuckNext = hops[idx].PubKey
	}
	return out, nil
}

// ProbeReport says what RunProbe did.
type ProbeReport struct {
	Result string     `json:"result"` // skipped | error | a probe state
	Why    string     `json:"why,omitempty"`
	Probe  *ops.Probe `json:"probe,omitempty"`
}

const metaProbeLast = "probe_last"

// RunProbe sends the next probe if one is due. manual ignores the 6 h
// interval and nothing else. It never notifies anyone, never writes to the
// ledger and never counts towards HALT.
func (e *Executor) RunProbe(ctx context.Context, manual bool) ProbeReport {
	r := e.runProbe(ctx, manual)
	switch {
	case r.Result == "error":
		e.logf("probe: error: %s", r.Why)
	case r.Result == "skipped" && manual:
		e.logf("probe: skipped: %s", r.Why)
	case r.Probe != nil:
		p := r.Probe
		e.logf("probe: %s → %s, %d sat, ceiling %d ppm: %s ppm=%d reason=%q stuck=%q → %q attempts=%d in %d ms", p.FromChan, p.ToChan,
			p.AmountSat, p.MaxPPM, p.Status, p.PPM, p.Reason, p.StuckAt, p.StuckNext, p.Attempts, p.ElapsedMs)
	}
	return r
}

// probesStopped says why no probe may be sent now ("" = none).
func (e *Executor) probesStopped() string {
	if e.Halted() {
		return "HALT is set"
	}
	if e.MaintenanceFile != "" {
		if _, err := os.Stat(e.MaintenanceFile); !os.IsNotExist(err) {
			return "MAINTENANCE is set"
		}
	}
	return ""
}

func (e *Executor) runProbe(ctx context.Context, manual bool) ProbeReport {
	skip := func(why string) ProbeReport { return ProbeReport{Result: "skipped", Why: why} }
	fail := func(err error) ProbeReport { return ProbeReport{Result: "error", Why: err.Error()} }
	l := e.G.Limits
	if !l.ProbeEnabled {
		return skip("limits.probe_enabled is false")
	}
	if why := e.probesStopped(); why != "" {
		return skip(why)
	}
	node, ok := e.Node.(ProbeNode)
	if e.Prober == nil || !ok {
		return fail(fmt.Errorf("rebalance.macaroon is missing: run deploy/docker/setup-host.sh"))
	}
	e.settleProbes(ctx, node)
	open, err := e.Store.OpenProbes()
	if err != nil {
		return fail(err)
	}
	if len(open) > 0 {
		return skip("the last probe has no result yet")
	}
	now := e.now()
	if last, _ := strconv.ParseInt(e.Store.GetMeta(metaProbeLast), 10, 64); !manual && now.Unix()-last < int64(ops.ProbeInterval/time.Second) {
		return skip("less than 6 h since the last one")
	}
	n, err := e.Store.ProbesSince(now.Unix() - 86400)
	if err != nil {
		return fail(err)
	}
	if n >= l.ProbeDailyMax {
		return skip(fmt.Sprintf("%d probes in 24 h, limit %d", n, l.ProbeDailyMax))
	}
	if rs, err := e.Store.InflightRebalances(); err != nil {
		return fail(err)
	} else if len(rs) > 0 {
		return skip("a rebalance is in flight")
	}

	ms, err := node.ProbeChannels(ctx)
	if err != nil {
		return fail(fmt.Errorf("read channels: %w", err))
	}
	health := map[string]ops.HealthResult{}
	if _, rows, err := e.Store.LatestHealth(); err == nil {
		for id, h := range rows {
			health[id] = h.Result
		}
	}
	if ab, err := e.Store.ABGroups(); err == nil {
		for i := range ms {
			ms[i].ABGroup = ab[ms[i].ChanID].Group
		}
	}
	var quoteErr error
	plan, why := ops.PlanProbe(ms, health, l, func(from, to ops.ChannelMetrics, amt int64) (int64, bool) {
		qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		q, err := e.Prober.Quote(qctx, from.ChanID, to.ChanID, amt)
		if err != nil && !errors.Is(err, nodegrpc.ErrNoRoute) {
			quoteErr = err
		}
		return q, err == nil
	})
	if quoteErr != nil {
		return fail(fmt.Errorf("quote: %w", quoteErr)) // not a result: lnd did not answer
	}
	done := func() { _ = e.Store.SetMeta(metaProbeLast, strconv.FormatInt(now.Unix(), 10)) }
	if plan == nil {
		done()
		e.logf("probe: nothing to test: %s", why)
		return skip(why)
	}
	p := ops.Probe{TS: now.Unix(), FromChan: plan.From.ChanID, ToChan: plan.To.ChanID, AmountSat: plan.AmountSat,
		MaxPPM: plan.MaxPPM, QuotePPM: plan.QuotePPM, Status: ops.ProbeInFlight}
	if plan.Reason != "" {
		p.Status, p.Reason = ops.ProbeFailed, plan.Reason
		if p.ID, err = e.Store.ClaimProbe(p, l.ProbeDailyMax); err != nil {
			return fail(err)
		}
		done()
		return ProbeReport{Result: p.Status, Probe: &p}
	}

	start := time.Now()
	out, err := e.Prober.Probe(ctx, p.FromChan, p.ToChan, p.AmountSat, p.MaxPPM, time.Duration(l.ProbeTimeoutSec)*time.Second,
		func(hash string) error {
			if why := e.probesStopped(); why != "" {
				return errors.New(why)
			}
			var err error
			p.Hash = hash
			if p.ID, err = e.Store.ClaimProbe(p, l.ProbeDailyMax); err == nil {
				done()
			}
			return err
		})
	p.ElapsedMs = time.Since(start).Milliseconds()
	if p.ID == 0 { // nothing was sent
		return fail(err)
	}
	return e.finishProbe(ctx, node, p, out, err)
}

// finishProbe stores a result. A probe still in flight stays open.
func (e *Executor) finishProbe(ctx context.Context, node ProbeNode, p ops.Probe, out ProbeOutcome, err error) ProbeReport {
	if errors.Is(err, ErrRebalanceInFlight) {
		return ProbeReport{Result: ops.ProbeInFlight, Why: err.Error(), Probe: &p}
	}
	p.PPM, p.Reason, p.Attempts = out.PPM, out.Reason, out.Attempts
	p.Status = ops.ProbeFailed
	if out.Passed {
		p.Status = ops.ProbePassed
	}
	if err != nil {
		p.Status, p.Reason = ops.ProbeError, err.Error()
	}
	if out.StuckAt != "" {
		p.StuckAt = node.NodeAlias(ctx, out.StuckAt)
	}
	if out.StuckNext != "" {
		p.StuckNext = node.NodeAlias(ctx, out.StuckNext)
	}
	if serr := e.Store.FinishProbe(p); serr != nil {
		return ProbeReport{Result: "error", Why: "store the result: " + serr.Error(), Probe: &p}
	}
	r := ProbeReport{Result: p.Status, Probe: &p}
	if err != nil {
		r.Why = err.Error()
	}
	return r
}

// settleProbes looks up probes whose result was not seen in time.
func (e *Executor) settleProbes(ctx context.Context, node ProbeNode) {
	open, err := e.Store.OpenProbes()
	if err != nil {
		e.logf("probe: %v", err)
		return
	}
	for _, p := range open {
		age := e.now().Unix() - p.TS
		if age < int64((time.Duration(e.G.Limits.ProbeTimeoutSec)*time.Second+probeGrace)/time.Second)+30 {
			continue // another process may still be waiting for it
		}
		out, err := e.Prober.ProbeResult(ctx, p.Hash, p.FromChan, p.ToChan, p.AmountSat)
		if errors.Is(err, ErrRebalanceInFlight) {
			continue
		}
		if err != nil && !errors.Is(err, errNotStarted) && out.Attempts == 0 {
			e.logf("probe: look up %s: %v", p.Hash, err)
			continue
		}
		p.ElapsedMs = age * 1000
		r := e.finishProbe(ctx, node, p, out, err)
		e.logf("probe: late result of %s: %s %s", p.Hash, r.Result, r.Why)
	}
}

// ProbeChannels implements ProbeNode.
func (n *LndNode) ProbeChannels(ctx context.Context) ([]ops.ChannelMetrics, error) {
	me, err := n.ourPubkey(ctx)
	if err != nil {
		return nil, err
	}
	lc, err := n.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{})
	if err != nil {
		return nil, err
	}
	var out []ops.ChannelMetrics
	for _, c := range lc.Channels {
		m := ops.ChannelMetrics{ChanID: strconv.FormatUint(c.ChanId, 10), PeerPubkey: c.RemotePubkey, CapacitySat: c.Capacity,
			LocalSat: c.LocalBalance, RemoteSat: c.RemoteBalance, Active: c.Active, OurPolicyDisabled: true, PeerPolicyDisabled: true}
		// A channel without both policies stays disabled: not usable, but
		// counted as a channel with its peer.
		if e, err := n.LN.GetChanInfo(ctx, &lnrpc.ChanInfoRequest{ChanId: c.ChanId}); err == nil && e.Node1Policy != nil && e.Node2Policy != nil {
			ours, theirs := e.Node1Policy, e.Node2Policy
			if e.Node2Pub == me {
				ours, theirs = theirs, ours
			}
			m.FeePPM, m.OurPolicyDisabled, m.PeerPolicyDisabled = ours.FeeRateMilliMsat, ours.Disabled, theirs.Disabled
		}
		out = append(out, m)
	}
	return out, nil
}

// NodeAlias implements ProbeNode. An alias is text chosen by a stranger: it
// is cut and stripped. Without one, the start of the pubkey is used.
func (n *LndNode) NodeAlias(ctx context.Context, pubkey string) string {
	if me, err := n.ourPubkey(ctx); err == nil && me == pubkey {
		return "自ノード"
	}
	short := pubkey
	if len(short) > 10 {
		short = short[:10]
	}
	ni, err := n.LN.GetNodeInfo(ctx, &lnrpc.NodeInfoRequest{PubKey: pubkey})
	if err != nil {
		return short
	}
	return ops.CleanAlias(ni.GetNode().GetAlias(), short)
}
