// Package remote guards the HTTP (remote) MCP endpoint used by a cloud
// agent such as Meta Muse: bearer tokens from a file that is re-read on
// every request (so a token can be revoked without a restart), a per-token
// rate limit, and an access log without secrets.
package remote

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Token is one accepted token. The file format is one token per line,
// optionally preceded by a label: "muse-main <token>". Lines starting with
// '#' and blank lines are ignored.
type Token struct {
	Label string
	hash  [32]byte
}

// MinTokenLen is the shortest accepted token (32 hex chars = 128 bits).
const MinTokenLen = 32

// LoadTokens reads the tokens file. Tokens shorter than MinTokenLen are
// rejected so that a placeholder can never open the endpoint.
func LoadTokens(path string) ([]Token, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Token
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		label, tok := fmt.Sprintf("line%d", n), fields[0]
		if len(fields) >= 2 {
			label, tok = fields[0], fields[1]
		}
		if len(tok) < MinTokenLen {
			return nil, fmt.Errorf("%s line %d: token is shorter than %d characters", path, n, MinTokenLen)
		}
		out = append(out, Token{Label: label, hash: sha256.Sum256([]byte(tok))})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no tokens", path)
	}
	return out, nil
}

// match returns the label of the token that equals presented, comparing
// hashes in constant time against every token.
func match(tokens []Token, presented string) (string, bool) {
	h := sha256.Sum256([]byte(presented))
	label, ok := "", false
	for _, t := range tokens {
		if subtle.ConstantTimeCompare(h[:], t.hash[:]) == 1 {
			label, ok = t.Label, true
		}
	}
	return label, ok
}

// presentedToken reads "Authorization: Bearer <t>" or "X-API-Key: <t>".
func presentedToken(r *http.Request) string {
	if a := r.Header.Get("Authorization"); a != "" {
		if len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
			return strings.TrimSpace(a[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get("X-API-Key"))
}

// limiter is a fixed-window request counter per key.
type limiter struct {
	mu     sync.Mutex
	per    int
	window time.Duration
	start  map[string]time.Time
	count  map[string]int
}

func (l *limiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s, ok := l.start[key]; !ok || now.Sub(s) >= l.window {
		l.start[key], l.count[key] = now, 0
	}
	l.count[key]++
	return l.count[key] <= l.per
}

// Guard wraps the MCP handler.
type Guard struct {
	TokensFile string
	// PerMinute is the request limit per token (default 120). A run of the
	// agent makes a few dozen requests.
	PerMinute int
	Logf      func(format string, a ...any)
	Now       func() time.Time

	once sync.Once
	lim  *limiter
	// failures by client address, to slow down token guessing.
	fail *limiter
}

func (g *Guard) init() {
	g.once.Do(func() {
		if g.PerMinute <= 0 {
			g.PerMinute = 120
		}
		if g.Now == nil {
			g.Now = time.Now
		}
		if g.Logf == nil {
			g.Logf = func(string, ...any) {}
		}
		g.lim = &limiter{per: g.PerMinute, window: time.Minute, start: map[string]time.Time{}, count: map[string]int{}}
		g.fail = &limiter{per: 10, window: 10 * time.Minute, start: map[string]time.Time{}, count: map[string]int{}}
	})
}

// clientAddr prefers the address Cloudflare reports, then the socket.
func clientAddr(r *http.Request) string {
	if v := r.Header.Get("CF-Connecting-IP"); v != "" {
		return v
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		return strings.TrimSpace(strings.Split(v, ",")[0])
	}
	return r.RemoteAddr
}

// Wrap returns next guarded by token auth and rate limits.
func (g *Guard) Wrap(next http.Handler) http.Handler {
	g.init()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := g.Now()
		addr := clientAddr(r)
		tokens, err := LoadTokens(g.TokensFile)
		if err != nil {
			g.Logf("remote: tokens file unusable, refusing all requests: %v", err)
			http.Error(w, "server not configured", http.StatusServiceUnavailable)
			return
		}
		label, ok := match(tokens, presentedToken(r))
		if !ok {
			if !g.fail.allow(addr, now) {
				http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
				return
			}
			g.Logf("remote: rejected request from %s (%s %s): missing or unknown token", addr, r.Method, r.URL.Path)
			w.Header().Set("WWW-Authenticate", `Bearer realm="lnops"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !g.lim.allow(label, now) {
			g.Logf("remote: rate limit for %s", label)
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		g.Logf("remote: %s %s %s from %s", label, r.Method, r.URL.Path, addr)
		next.ServeHTTP(w, r)
	})
}
