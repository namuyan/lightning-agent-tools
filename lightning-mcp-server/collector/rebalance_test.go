package collector

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/nodegrpc"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	_ "modernc.org/sqlite"
)

const self = "02me"

type fakeLN struct {
	lnrpc.LightningClient
	payments []*lnrpc.Payment
	routes   []*lnrpc.Route
	req      *lnrpc.QueryRoutesRequest
}

func (f *fakeLN) ListPayments(context.Context, *lnrpc.ListPaymentsRequest, ...grpc.CallOption) (*lnrpc.ListPaymentsResponse, error) {
	return &lnrpc.ListPaymentsResponse{Payments: f.payments}, nil
}

func (f *fakeLN) QueryRoutes(_ context.Context, r *lnrpc.QueryRoutesRequest, _ ...grpc.CallOption) (*lnrpc.QueryRoutesResponse, error) {
	f.req = r
	return &lnrpc.QueryRoutesResponse{Routes: f.routes}, nil
}

type fakeRouter struct {
	routerrpc.RouterClient
	pay map[string]*lnrpc.Payment
}

type fakeTrack struct {
	routerrpc.Router_TrackPaymentV2Client
	p *lnrpc.Payment
}

func (f fakeTrack) Recv() (*lnrpc.Payment, error) {
	if f.p == nil {
		return nil, status.Error(codes.NotFound, "payment isn't initiated")
	}
	return f.p, nil
}

func (f *fakeRouter) TrackPaymentV2(_ context.Context, r *routerrpc.TrackPaymentRequest, _ ...grpc.CallOption) (routerrpc.Router_TrackPaymentV2Client, error) {
	return fakeTrack{p: f.pay[string(r.PaymentHash)]}, nil
}

func circular(hash string, ts int64) *lnrpc.Payment {
	part := func(id uint64, sat, feeMsat int64) *lnrpc.HTLCAttempt {
		return &lnrpc.HTLCAttempt{AttemptId: id, Status: lnrpc.HTLCAttempt_SUCCEEDED, ResolveTimeNs: ts * 1e9,
			Route: &lnrpc.Route{TotalAmtMsat: sat*1000 + feeMsat, TotalFeesMsat: feeMsat,
				Hops: []*lnrpc.Hop{{ChanId: 11, PubKey: "02k"}, {ChanId: 99, PubKey: "02b"}, {ChanId: 22, PubKey: self}}}}
	}
	return &lnrpc.Payment{PaymentHash: hash, Status: lnrpc.Payment_SUCCEEDED,
		Htlcs: []*lnrpc.HTLCAttempt{part(1, 300_000, 129_001), part(2, 200_000, 86_000)}}
}

func TestSettleInflight(t *testing.T) {
	s, err := ops.Open(filepath.Join(t.TempDir(), "ops.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, h := range []string{"aa", "bb", "cc", "dd"} { // settled, failed, in flight, never sent
		if err := s.ReserveRebalance(h, "22", 500_000, 500, now.Unix(), ops.OriginAgent); err != nil {
			t.Fatal(err)
		}
	}
	paid := circular("aa", now.Unix())
	ln := &fakeLN{payments: []*lnrpc.Payment{paid}}
	c := &Collector{LN: ln, Store: s, ourPubkey: self, Router: &fakeRouter{pay: map[string]*lnrpc.Payment{
		"\xaa": paid, "\xbb": {Status: lnrpc.Payment_FAILED}, "\xcc": {Status: lnrpc.Payment_IN_FLIGHT}}}}
	left := func() string {
		rs, err := s.InflightRebalances()
		if err != nil {
			t.Fatal(err)
		}
		var hs []string
		for _, r := range rs {
			hs = append(hs, r.Hash)
		}
		return strings.Join(hs, ",")
	}
	for i := 0; i < 2; i++ { // the second run must change nothing
		if err := c.RebalanceCosts(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := left(); got != "cc,dd" {
			t.Fatalf("reservations left: %s", got)
		}
		b, err := s.Budget(10_000)
		if err != nil {
			t.Fatal(err)
		}
		// 130 + 86 actual, 2 x 500 still reserved, none of it the owner's.
		if b.Rebalance24hSat != 1216 || b.OwnerSpent30dSat != 0 {
			t.Fatalf("budget: %+v", b)
		}
	}
	// Never sent: released after an hour.
	c.Now = func() time.Time { return now.Add(2 * time.Hour) }
	c.settleInflight(context.Background())
	if got := left(); got != "cc" {
		t.Fatalf("left: %s", got)
	}
	if r, err := s.RebalanceRecord("22", now); err != nil || r.Payments != 2 || r.CostSat != 216 {
		t.Fatalf("record: %+v %v", r, err)
	}
}

func TestQuoteRebalance(t *testing.T) {
	hop := "02" + strings.Repeat("ab", 32)
	ln := &fakeLN{routes: []*lnrpc.Route{{TotalFeesMsat: 215_001, Hops: []*lnrpc.Hop{{ChanId: 11}, {ChanId: 99}, {ChanId: 22}}}}}
	q := func(from, to string) (int64, error) {
		return nodegrpc.QuoteRebalance(context.Background(), ln, self, from, to, hop, 500_000)
	}
	if ppm, err := q("11", "22"); err != nil || ppm != 431 {
		t.Fatalf("got %d %v", ppm, err)
	}
	// lnd >= 0.21 reads field 20 (packed), older lnd field 14.
	if got := string(ln.req.ProtoReflect().GetUnknown()); got != "\xa2\x01\x01\x0b" || ln.req.OutgoingChanId != 11 {
		t.Fatalf("outgoing channel not set for both versions: %x", got)
	}
	// A route through other channels is not a quote for this pair.
	if _, err := q("12", "22"); err == nil {
		t.Fatal("wrong first channel must be refused")
	}
	if _, err := q("11", "23"); err == nil {
		t.Fatal("wrong last channel must be refused")
	}
}
