// Package lndgclient toggles LNDg's per-channel Auto-Fees flag through its
// REST API (Django REST framework, HTTP Basic auth):
//
//	PUT {base}/api/channels/{chan_id}/   {"auto_fees": true|false}
//
// LNDg only applies Auto-Fees when the global setting AF-Enabled is 1; set
// that once in the LNDg UI.
package lndgclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Client is an LNDg API client.
type Client struct {
	BaseURL, User, Password string
	HTTP                    *http.Client
}

// FromEnv builds a client from LNDG_URL, LNDG_USER and LNDG_PASSWORD
// (or LNDG_PASSWORD_FILE). It returns nil when LNDG_URL is unset.
func FromEnv() (*Client, error) {
	base := os.Getenv("LNDG_URL")
	if base == "" {
		return nil, nil
	}
	pw := os.Getenv("LNDG_PASSWORD")
	if f := os.Getenv("LNDG_PASSWORD_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		pw = strings.TrimSpace(string(b))
	}
	return &Client{BaseURL: strings.TrimRight(base, "/"), User: os.Getenv("LNDG_USER"), Password: pw,
		HTTP: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil}}}, nil
}

// SetAutoFees enables or disables LNDg Auto-Fees for one channel.
func (c *Client) SetAutoFees(ctx context.Context, chanID string, on bool) error {
	body, _ := json.Marshal(map[string]bool{"auto_fees": on})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		fmt.Sprintf("%s/api/channels/%s/", c.BaseURL, chanID), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.User != "" {
		req.SetBasicAuth(c.User, c.Password)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("lndg PUT channel %s: HTTP %d: %s", chanID, resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("lndg: unexpected response: %s", string(raw))
	}
	// DRF returns serializer errors with HTTP 200 from this view.
	if v, ok := out["auto_fees"].(bool); !ok || v != on {
		return fmt.Errorf("lndg did not apply auto_fees=%v: %s", on, string(raw))
	}
	return nil
}
