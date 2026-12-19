package notify

import (
	"context"
	"encoding/json"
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

type tgCallRec struct {
	Method  string
	Payload map[string]any
}

func fakeTelegram(t *testing.T) (*httptest.Server, func() []tgCallRec) {
	var mu sync.Mutex
	var calls []tgCallRec
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(b, &p)
		mu.Lock()
		calls = append(calls, tgCallRec{Method: r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], Payload: p})
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []tgCallRec {
		mu.Lock()
		defer mu.Unlock()
		return append([]tgCallRec(nil), calls...)
	}
}

func TestApprovalFlagGetsButtons(t *testing.T) {
	srv, calls := fakeTelegram(t)
	state := t.TempDir()
	q := &ops.Queue{StateDir: state}
	now := time.Now()
	if _, err := q.SaveFlag(ops.Flag{TS: now, Subject: "承認待ち", Details: "x", Severity: "warning",
		Source: "executor", ProposalID: "20261219-fee-0002"}); err != nil {
		t.Fatal(err)
	}
	// An agent flag never gets buttons, even with a proposal id.
	if _, err := q.SaveFlag(ops.Flag{TS: now, Subject: "agent", Details: "y", Severity: "warning",
		Source: "agent", ProposalID: "20261219-fee-0003"}); err != nil {
		t.Fatal(err)
	}
	n := New(&Config{Telegram: &Telegram{BotToken: "T", ChatID: 7, Commands: true, APIBase: srv.URL}})
	w := &Watcher{N: n, StateDir: state, SentFile: filepath.Join(t.TempDir(), "sent.json"), Cmd: &fakeCmd{}}
	w.Scan(context.Background())
	c := calls()
	if len(c) != 2 {
		t.Fatalf("want 2 sends, got %d", len(c))
	}
	withButtons := 0
	for _, x := range c {
		if rm, ok := x.Payload["reply_markup"].(map[string]any); ok {
			withButtons++
			b, _ := json.Marshal(rm)
			if !strings.Contains(string(b), "ap:20261219-fee-0002") || !strings.Contains(string(b), "rj:20261219-fee-0002") {
				t.Fatalf("keyboard: %s", b)
			}
		}
	}
	if withButtons != 1 {
		t.Fatalf("exactly the executor flag gets buttons, got %d", withButtons)
	}
}

func TestButtonsApproveNeedsConfirmAndRejectNeedsReason(t *testing.T) {
	srv, calls := fakeTelegram(t)
	n := New(&Config{Telegram: &Telegram{BotToken: "T", ChatID: 7, Commands: true, APIBase: srv.URL}})
	cmd := &fakeCmd{}
	w := &Watcher{N: n, Cmd: cmd}
	ctx := context.Background()
	msg := &tgMessage{MessageID: 55, Chat: tgChat{ID: 7}}
	id := "20261219-fee-0002"

	// Another chat is ignored.
	w.dispatch(ctx, tgUpdate{CallbackQuery: &tgCallback{ID: "q0", Data: "ok:" + id, Message: &tgMessage{Chat: tgChat{ID: 8}}}})
	// First tap only asks for confirmation.
	w.dispatch(ctx, tgUpdate{CallbackQuery: &tgCallback{ID: "q1", Data: "ap:" + id, Message: msg}})
	if len(cmd.approved) != 0 {
		t.Fatal("approve must need a confirmation tap")
	}
	w.dispatch(ctx, tgUpdate{CallbackQuery: &tgCallback{ID: "q2", Data: "ok:" + id, Message: msg}})
	if len(cmd.approved) != 1 || cmd.approved[0] != id {
		t.Fatalf("approved: %v", cmd.approved)
	}
	// Bad data is refused.
	w.dispatch(ctx, tgUpdate{CallbackQuery: &tgCallback{ID: "q3", Data: "ok:../../x y", Message: msg}})
	if len(cmd.approved) != 1 {
		t.Fatal("invalid id must not approve")
	}

	// Reject: the tap sends a prompt; the reply with a reason rejects.
	w.dispatch(ctx, tgUpdate{CallbackQuery: &tgCallback{ID: "q4", Data: "rj:" + id, Message: msg}})
	if len(cmd.rejected) != 0 {
		t.Fatal("reject must wait for the reason")
	}
	var prompt string
	for _, c := range calls() {
		if c.Method == "sendMessage" {
			if s, _ := c.Payload["text"].(string); strings.HasPrefix(s, rejectPromptHead) {
				prompt = s
			}
		}
	}
	if prompt == "" || !strings.Contains(prompt, "ID: "+id) || !strings.Contains(prompt, "msg: 55") {
		t.Fatalf("prompt: %q", prompt)
	}
	w.dispatch(ctx, tgUpdate{Message: &tgMessage{Chat: tgChat{ID: 7}, Text: "手数料はまだ下げない",
		ReplyToMessage: &tgMessage{Text: prompt}}})
	if len(cmd.rejected) != 1 || cmd.rejected[0] != id {
		t.Fatalf("rejected: %v", cmd.rejected)
	}

	answered := 0
	for _, c := range calls() {
		if c.Method == "answerCallbackQuery" {
			answered++
		}
	}
	if answered != 4 {
		t.Fatalf("every callback from our chat is answered once, got %d", answered)
	}
}
