// Package loopclient is a minimal client for loopd's REST API (default
// https://localhost:8081). It is used only by the executor: loopd has no
// permission-restricted macaroons, so the loop macaroon must never be given
// to the agent or the collector.
//
// loopd's REST gateway uses proto field names (snake_case) and encodes
// 64-bit integers as JSON strings; both strings and numbers are accepted
// here.
package loopclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Client talks to loopd.
type Client struct {
	BaseURL  string
	macaroon string
	http     *http.Client
}

// New creates a client. certPath is loopd's tls.cert, macPath its
// loop.macaroon.
func New(baseURL, certPath, macPath string) (*Client, error) {
	if baseURL == "" {
		baseURL = "https://localhost:8081"
	}
	cert, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read loop tls cert: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(cert) {
		return nil, fmt.Errorf("loop tls cert %s is not PEM", certPath)
	}
	mac, err := os.ReadFile(macPath)
	if err != nil {
		return nil, fmt.Errorf("read loop macaroon: %w", err)
	}
	return &Client{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		macaroon: hex.EncodeToString(mac),
		http: &http.Client{
			Timeout: 2 * time.Minute,
			Transport: &http.Transport{
				// loopd is local; never send the macaroon through a proxy.
				Proxy:           nil,
				TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			},
		},
	}, nil
}

type obj map[string]any

func (c *Client) do(ctx context.Context, method, path string, body any) (obj, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Grpc-Metadata-macaroon", c.macaroon)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	out := obj{}
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("loopd %s %s: HTTP %d: %s", method, path, resp.StatusCode, truncate(string(raw)))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("loopd %s %s: HTTP %d: %v", method, path, resp.StatusCode, out["message"])
	}
	return out, nil
}

func truncate(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

// Int reads an int64 that may be encoded as a string or a number.
func Int(o map[string]any, k string) int64 {
	switch v := o[k].(type) {
	case json.Number:
		n, _ := v.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	case float64:
		return int64(v)
	}
	return 0
}

func str(o map[string]any, k string) string {
	s, _ := o[k].(string)
	return s
}

// Terms are the server's swap size limits.
type Terms struct {
	OutMin, OutMax, InMin, InMax int64
}

// Terms fetches loop out and loop in terms.
func (c *Client) Terms(ctx context.Context) (Terms, error) {
	var t Terms
	o, err := c.do(ctx, http.MethodGet, "/v1/loop/out/terms", nil)
	if err != nil {
		return t, err
	}
	t.OutMin, t.OutMax = Int(o, "min_swap_amount"), Int(o, "max_swap_amount")
	i, err := c.do(ctx, http.MethodGet, "/v1/loop/in/terms", nil)
	if err != nil {
		return t, err
	}
	t.InMin, t.InMax = Int(i, "min_swap_amount"), Int(i, "max_swap_amount")
	return t, nil
}

// OutQuote is a loop out quote.
type OutQuote struct {
	AmountSat, SwapFeeSat, PrepayAmtSat, SweepFeeSat int64
	ConfTarget                                       int64
}

// ExpectedCost is swap fee plus the estimated sweep fee (routing fees come
// on top and are capped separately).
func (q OutQuote) ExpectedCost() int64 { return q.SwapFeeSat + q.SweepFeeSat }

// QuoteOut asks for a loop out quote.
func (c *Client) QuoteOut(ctx context.Context, amt, confTarget int64) (OutQuote, error) {
	path := fmt.Sprintf("/v1/loop/out/quote/%d?conf_target=%d", amt, confTarget)
	o, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return OutQuote{}, err
	}
	return OutQuote{AmountSat: amt, SwapFeeSat: Int(o, "swap_fee_sat"), PrepayAmtSat: Int(o, "prepay_amt_sat"),
		SweepFeeSat: Int(o, "htlc_sweep_fee_sat"), ConfTarget: Int(o, "conf_target")}, nil
}

// InQuote is a loop in quote.
type InQuote struct {
	AmountSat, SwapFeeSat, PublishFeeSat int64
}

// ExpectedCost is swap fee plus the HTLC publication fee.
func (q InQuote) ExpectedCost() int64 { return q.SwapFeeSat + q.PublishFeeSat }

// QuoteIn asks for a loop in quote.
func (c *Client) QuoteIn(ctx context.Context, amt int64, lastHop string) (InQuote, error) {
	path := fmt.Sprintf("/v1/loop/in/quote/%d", amt)
	if lastHop != "" {
		b, err := hex.DecodeString(lastHop)
		if err != nil {
			return InQuote{}, fmt.Errorf("bad last_hop pubkey")
		}
		path += "?loop_in_last_hop=" + url.QueryEscape(base64.StdEncoding.EncodeToString(b))
	}
	o, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return InQuote{}, err
	}
	return InQuote{AmountSat: amt, SwapFeeSat: Int(o, "swap_fee_sat"), PublishFeeSat: Int(o, "htlc_publish_fee_sat")}, nil
}

// OutRequest holds the limits for a loop out.
type OutRequest struct {
	AmountSat           int64
	ChanID              string
	MaxSwapFee          int64
	MaxPrepayAmt        int64
	MaxMinerFee         int64
	MaxSwapRoutingFee   int64
	MaxPrepayRoutingFee int64
	SweepConfTarget     int32
	Label               string
}

func s64(v int64) string { return strconv.FormatInt(v, 10) }

// LoopOut starts a loop out and returns the swap id.
func (c *Client) LoopOut(ctx context.Context, r OutRequest) (string, error) {
	body := obj{
		"amt":                    s64(r.AmountSat),
		"max_swap_fee":           s64(r.MaxSwapFee),
		"max_prepay_amt":         s64(r.MaxPrepayAmt),
		"max_miner_fee":          s64(r.MaxMinerFee),
		"max_swap_routing_fee":   s64(r.MaxSwapRoutingFee),
		"max_prepay_routing_fee": s64(r.MaxPrepayRoutingFee),
		"outgoing_chan_set":      []string{r.ChanID},
		"sweep_conf_target":      r.SweepConfTarget,
		"label":                  r.Label,
		"initiator":              "lnops",
	}
	o, err := c.do(ctx, http.MethodPost, "/v1/loop/out", body)
	if err != nil {
		return "", err
	}
	return str(o, "id"), nil
}

// InRequest holds the limits for a loop in.
type InRequest struct {
	AmountSat   int64
	LastHop     string // hex pubkey
	MaxSwapFee  int64
	MaxMinerFee int64
	Label       string
}

// LoopIn starts a loop in and returns the swap id.
func (c *Client) LoopIn(ctx context.Context, r InRequest) (string, error) {
	hop, err := hex.DecodeString(r.LastHop)
	if err != nil || len(hop) != 33 {
		return "", fmt.Errorf("last_hop must be a 33-byte hex pubkey")
	}
	body := obj{
		"amt":           s64(r.AmountSat),
		"max_swap_fee":  s64(r.MaxSwapFee),
		"max_miner_fee": s64(r.MaxMinerFee),
		"last_hop":      base64.StdEncoding.EncodeToString(hop),
		"label":         r.Label,
		"initiator":     "lnops",
	}
	o, err := c.do(ctx, http.MethodPost, "/v1/loop/in", body)
	if err != nil {
		return "", err
	}
	return str(o, "id"), nil
}

// Swap is one swap from ListSwaps.
type Swap struct {
	ID            string
	Type          string // LOOP_OUT | LOOP_IN
	State         string // INITIATED ... SUCCESS | FAILED
	AmountSat     int64
	CostSat       int64 // server + onchain + offchain
	LastUpdateNs  int64
	OutgoingChans []string
	Label         string // lnops sets "lnops:<proposal id>"
	LastHop       string // Loop In only: hex pubkey of the last hop, "" if any
}

// ListSwaps returns all swaps known to loopd.
func (c *Client) ListSwaps(ctx context.Context) ([]Swap, error) {
	o, err := c.do(ctx, http.MethodGet, "/v1/loop/swaps", nil)
	if err != nil {
		return nil, err
	}
	raw, _ := o["swaps"].([]any)
	var out []Swap
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		s := Swap{ID: str(m, "id"), Type: str(m, "type"), State: str(m, "state"), AmountSat: Int(m, "amt"),
			CostSat:      Int(m, "cost_server") + Int(m, "cost_onchain") + Int(m, "cost_offchain"),
			LastUpdateNs: Int(m, "last_update_time"), Label: str(m, "label")}
		if lh := str(m, "last_hop"); lh != "" {
			if b, err := base64.StdEncoding.DecodeString(lh); err == nil {
				s.LastHop = hex.EncodeToString(b)
			}
		}
		if cs, ok := m["outgoing_chan_set"].([]any); ok {
			for _, c := range cs {
				s.OutgoingChans = append(s.OutgoingChans, fmt.Sprint(c))
			}
		}
		out = append(out, s)
	}
	return out, nil
}
