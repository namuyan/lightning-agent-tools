package loopclient

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestClientAgainstFakeLoopd(t *testing.T) {
	var gotOut map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Grpc-Metadata-macaroon") != "6d6163" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad macaroon"}`))
			return
		}
		switch r.URL.Path {
		case "/v1/loop/out/terms", "/v1/loop/in/terms":
			_, _ = w.Write([]byte(`{"min_swap_amount":"250000","max_swap_amount":"10000000"}`))
		case "/v1/loop/out/quote/500000":
			if r.URL.Query().Get("conf_target") != "100" {
				t.Errorf("conf_target missing")
			}
			_, _ = w.Write([]byte(`{"swap_fee_sat":"1250","prepay_amt_sat":"30000","htlc_sweep_fee_sat":"420","conf_target":100}`))
		case "/v1/loop/out":
			_ = json.NewDecoder(r.Body).Decode(&gotOut)
			_, _ = w.Write([]byte(`{"id":"abc123"}`))
		case "/v1/loop/swaps":
			_, _ = w.Write([]byte(`{"swaps":[{"id":"abc123","type":"LOOP_OUT","state":"SUCCESS","amt":"500000",
				"cost_server":"1250","cost_onchain":"400","cost_offchain":"55","last_update_time":"1797000000000000000",
				"outgoing_chan_set":["956575116165120001"],"label":"lnops:x-1"},
				{"id":"def456","type":"LOOP_IN","state":"SUCCESS","amt":"1000000","cost_server":"300",
				"cost_onchain":"240","last_update_time":"1797000000000000000","last_hop":"Aqurq6urq6urq6urq6urq6urq6urq6urq6urq6urq6ur"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cert := filepath.Join(dir, "tls.cert")
	_ = os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	mac := filepath.Join(dir, "loop.macaroon")
	_ = os.WriteFile(mac, []byte("mac"), 0o600)

	c, err := New(srv.URL, cert, mac)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	terms, err := c.Terms(ctx)
	if err != nil || terms.OutMin != 250000 || terms.InMax != 10000000 {
		t.Fatalf("terms: %+v %v", terms, err)
	}
	q, err := c.QuoteOut(ctx, 500000, 100)
	if err != nil || q.SwapFeeSat != 1250 || q.SweepFeeSat != 420 || q.ExpectedCost() != 1670 {
		t.Fatalf("quote: %+v %v", q, err)
	}
	id, err := c.LoopOut(ctx, OutRequest{AmountSat: 500000, ChanID: "956575116165120001", MaxSwapFee: 1250,
		MaxPrepayAmt: 30000, MaxMinerFee: 1260, MaxSwapRoutingFee: 510, MaxPrepayRoutingFee: 40, SweepConfTarget: 100})
	if err != nil || id != "abc123" {
		t.Fatalf("loop out: %v %v", id, err)
	}
	if gotOut["amt"] != "500000" || gotOut["outgoing_chan_set"].([]any)[0] != "956575116165120001" {
		t.Fatalf("request body: %v", gotOut)
	}
	sw, err := c.ListSwaps(ctx)
	if err != nil || len(sw) != 2 || sw[0].CostSat != 1705 || sw[0].OutgoingChans[0] != "956575116165120001" ||
		sw[0].Label != "lnops:x-1" {
		t.Fatalf("swaps: %+v %v", sw, err)
	}
	if sw[1].Type != "LOOP_IN" || sw[1].Label != "" || len(sw[1].LastHop) != 66 || sw[1].LastHop[:2] != "02" {
		t.Fatalf("loop in swap: %+v", sw[1])
	}
	if _, err := c.QuoteIn(ctx, 1, ""); err == nil {
		t.Fatal("404 must be an error")
	}
}
