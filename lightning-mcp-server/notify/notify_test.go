package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

type fakeCmd struct{ approved, rejected []string }

func (f *fakeCmd) List() (string, error) { return "none", nil }
func (f *fakeCmd) Approve(_ context.Context, id string) (string, error) {
	f.approved = append(f.approved, id)
	return "executed", nil
}
func (f *fakeCmd) Reject(id, _ string) error { f.rejected = append(f.rejected, id); return nil }
func (f *fakeCmd) Halt(string) error         { return nil }
func (f *fakeCmd) Status() string            { return "ok" }

func TestWatcherDeliversOnceAndHandlesCommands(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
	}))
	defer srv.Close()

	state := t.TempDir()
	q := &ops.Queue{StateDir: state}
	now := time.Now()
	if _, err := q.SaveAlert(ops.Alert{ID: "a1", TS: now, Kind: "remote_close", ChanID: "123", Message: "peer closed 123"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.SaveFlag(ops.Flag{TS: now, Subject: "Approval needed", Details: "x", Severity: "warning", Source: "executor"}); err != nil {
		t.Fatal(err)
	}
	n := New(&Config{Webhook: &Webhook{URL: srv.URL}})
	cmd := &fakeCmd{}
	w := &Watcher{N: n, StateDir: state, SentFile: filepath.Join(t.TempDir(), "sent.json"), Cmd: cmd}
	w.Scan(context.Background())
	w.Scan(context.Background())
	if len(bodies) != 2 {
		t.Fatalf("want 2 deliveries, got %d: %v", len(bodies), bodies)
	}
	if !strings.Contains(bodies[0], "CRITICAL") || !strings.Contains(bodies[0], "peer closed 123") {
		t.Fatalf("alert body: %s", bodies[0])
	}

	if r := w.handle(context.Background(), "/approve 20261216-lpo-0001"); !strings.Contains(r, "executed") {
		t.Fatalf("approve reply: %s", r)
	}
	if r := w.handle(context.Background(), "/reject 20261216-opn-0002"); !strings.Contains(r, "usage") {
		t.Fatalf("reject without reason must show usage: %s", r)
	}
	if len(cmd.approved) != 1 || len(cmd.rejected) != 0 {
		t.Fatalf("commands: %+v", cmd)
	}

	// Min severity filters.
	n.C.MinSeverity = "critical"
	if err := n.Send(context.Background(), Message{Severity: "info", Subject: "s"}); err != nil || len(bodies) != 2 {
		t.Fatal("info must be filtered")
	}
}
