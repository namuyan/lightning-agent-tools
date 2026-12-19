package remote

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const tokA = "0123456789abcdef0123456789abcdef"
const tokB = "fedcba9876543210fedcba9876543210ff"

func writeTokens(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadTokens(t *testing.T) {
	p := writeTokens(t, "# comment\n\nmuse-main "+tokA+"\n"+tokB+"\n")
	ts, err := LoadTokens(p)
	if err != nil || len(ts) != 2 || ts[0].Label != "muse-main" || ts[1].Label != "line4" {
		t.Fatalf("%v %+v", err, ts)
	}
	if _, err := LoadTokens(writeTokens(t, "short changeme\n")); err == nil {
		t.Fatal("short token must be refused")
	}
	if _, err := LoadTokens(writeTokens(t, "# only comments\n")); err == nil {
		t.Fatal("empty file must be refused")
	}
}

func TestGuard(t *testing.T) {
	p := writeTokens(t, "muse "+tokA+"\n")
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	var logs []string
	g := &Guard{TokensFile: p, PerMinute: 3, Now: func() time.Time { return now },
		Logf: func(f string, a ...any) { logs = append(logs, f) }}
	h := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	do := func(hdr, val string) int {
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader("{}"))
		if hdr != "" {
			r.Header.Set(hdr, val)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := do("", ""); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c := do("Authorization", "Bearer wrong-token-wrong-token-wrong-token"); c != 401 {
		t.Fatalf("wrong token: %d", c)
	}
	if c := do("Authorization", "Bearer "+tokA); c != 200 {
		t.Fatalf("bearer: %d", c)
	}
	if c := do("X-API-Key", tokA); c != 200 {
		t.Fatalf("x-api-key: %d", c)
	}
	if c := do("Authorization", "bearer "+tokA); c != 200 {
		t.Fatalf("lowercase bearer: %d", c)
	}
	if c := do("Authorization", "Bearer "+tokA); c != 429 {
		t.Fatalf("rate limit: %d", c)
	}
	now = now.Add(time.Minute)
	if c := do("Authorization", "Bearer "+tokA); c != 200 {
		t.Fatalf("after window: %d", c)
	}
	// Revocation: rewrite the file, the old token stops working at once.
	if err := os.WriteFile(p, []byte("muse "+tokB+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := do("Authorization", "Bearer "+tokA); c != 401 {
		t.Fatalf("revoked: %d", c)
	}
	// Missing tokens file: refuse everything.
	os.Remove(p)
	if c := do("Authorization", "Bearer "+tokB); c != 503 {
		t.Fatalf("no file: %d", c)
	}
	for _, l := range logs {
		if strings.Contains(l, tokA) || strings.Contains(l, tokB) {
			t.Fatal("token leaked into logs")
		}
	}
}

func TestFailedAttemptsLimited(t *testing.T) {
	p := writeTokens(t, tokA+"\n")
	g := &Guard{TokensFile: p}
	h := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	last := 0
	for i := 0; i < 12; i++ {
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("CF-Connecting-IP", "203.0.113.9")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		last = w.Code
	}
	if last != 429 {
		t.Fatalf("want 429 after repeated failures, got %d", last)
	}
}
