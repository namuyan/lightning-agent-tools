package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// Commander executes the Telegram commands. It is implemented by the
// executor (see opsmode.go).
type Commander interface {
	List() (string, error)
	Approve(ctx context.Context, id string) (string, error)
	Reject(id, reason string) error
	Halt(reason string) error
	Status() string
}

// Watcher forwards new files from state/alerts and state/flags to the
// notifier and serves Telegram commands.
type Watcher struct {
	N        *Notifier
	StateDir string
	// SentFile records delivered files (keep it outside the agent's dirs).
	SentFile string
	Cmd      Commander // nil disables commands
	Interval time.Duration
	Logf     func(string, ...any)
	Now      func() time.Time

	sent map[string]int64
}

func (w *Watcher) logf(f string, a ...any) {
	if w.Logf != nil {
		w.Logf(f, a...)
	}
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) load() bool {
	w.sent = map[string]int64{}
	b, err := os.ReadFile(w.SentFile)
	if err != nil {
		return false
	}
	_ = json.Unmarshal(b, &w.sent)
	return true
}

func (w *Watcher) save() {
	cut := w.now().Add(-30 * 24 * time.Hour).Unix()
	for k, v := range w.sent {
		if v < cut {
			delete(w.sent, k)
		}
	}
	if err := ops.WriteJSON(w.SentFile, w.sent, 0o600); err != nil {
		w.logf("save sent file: %v", err)
	}
}

// Scan sends every file not yet delivered. On the very first run, files
// older than one hour are marked as sent without sending (no flood).
func (w *Watcher) Scan(ctx context.Context) {
	first := w.sent == nil && !w.load()
	changed := false
	for _, sub := range []string{"alerts", "flags"} {
		dir := filepath.Join(w.StateDir, sub)
		ents, _ := os.ReadDir(dir)
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			key := sub + "/" + name
			if _, ok := w.sent[key]; ok {
				continue
			}
			path := filepath.Join(dir, name)
			fi, err := os.Stat(path)
			if err != nil {
				continue
			}
			if first && w.now().Sub(fi.ModTime()) > time.Hour {
				w.sent[key] = w.now().Unix()
				changed = true
				continue
			}
			m, err := messageFromFile(sub, path)
			if err != nil {
				w.logf("skip %s: %v", key, err)
				w.sent[key] = w.now().Unix()
				changed = true
				continue
			}
			if err := w.N.Send(ctx, m); err != nil {
				w.logf("send %s: %v", key, err)
				continue // retry next scan
			}
			w.sent[key] = w.now().Unix()
			changed = true
		}
	}
	if changed {
		w.save()
	}
}

func messageFromFile(kind, path string) (Message, error) {
	if kind == "alerts" {
		var a ops.Alert
		if err := ops.ReadJSON(path, &a); err != nil {
			return Message{}, err
		}
		sev := "warning"
		switch a.Kind {
		case "node_down", "stuck_htlc", "critical_channel", "remote_close", "channel_disabled":
			sev = "critical"
		}
		body := a.Message
		if a.ChanID != "" {
			body += "\nchannel: " + a.ChanID
		}
		return Message{Severity: sev, Subject: a.Kind, Body: body}, nil
	}
	var f ops.Flag
	if err := ops.ReadJSON(path, &f); err != nil {
		return Message{}, err
	}
	// Agent-written text is untrusted: send it as plain text only, and say
	// where it came from.
	m := Message{Severity: f.Severity, Subject: f.Subject,
		Body: f.Details + "\n\n(source: " + f.Source + ")"}
	if f.Source == "executor" && validProposalID(f.ProposalID) {
		m.ProposalID = f.ProposalID
	}
	return m, nil
}

// Run scans periodically and, if commands are enabled, long-polls Telegram.
func (w *Watcher) Run(ctx context.Context) error {
	iv := w.Interval
	if iv == 0 {
		iv = 30 * time.Second
	}
	if t := w.N.C.Telegram; t != nil && t.Commands && w.Cmd != nil {
		go w.telegramLoop(ctx)
	}
	tick := time.NewTicker(iv)
	defer tick.Stop()
	for {
		w.Scan(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

type tgChat struct {
	ID int64 `json:"id"`
}

type tgMessage struct {
	MessageID      int64      `json:"message_id"`
	Chat           tgChat     `json:"chat"`
	Text           string     `json:"text"`
	ReplyToMessage *tgMessage `json:"reply_to_message"`
}

type tgCallback struct {
	ID      string     `json:"id"`
	Message *tgMessage `json:"message"`
	Data    string     `json:"data"`
}

type tgUpdate struct {
	UpdateID      int64       `json:"update_id"`
	Message       *tgMessage  `json:"message"`
	CallbackQuery *tgCallback `json:"callback_query"`
}

func (w *Watcher) telegramLoop(ctx context.Context) {
	var offset int64
	client := &http.Client{Timeout: 40 * time.Second}
	for ctx.Err() == nil {
		u := w.N.tgURL("getUpdates") + "?timeout=25&allowed_updates=" + url.QueryEscape(`["message","callback_query"]`)
		if offset > 0 {
			u += "&offset=" + strconv.FormatInt(offset, 10)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		resp, err := client.Do(req)
		if err != nil {
			w.logf("telegram poll: %v", redact(err, w.N.C.Telegram.BotToken))
			time.Sleep(10 * time.Second)
			continue
		}
		var out struct {
			OK     bool       `json:"ok"`
			Result []tgUpdate `json:"result"`
		}
		err = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if err != nil || !out.OK {
			time.Sleep(10 * time.Second)
			continue
		}
		for _, up := range out.Result {
			offset = up.UpdateID + 1
			w.dispatch(ctx, up)
		}
	}
}

// dispatch handles one update. Only the configured chat may command.
func (w *Watcher) dispatch(ctx context.Context, up tgUpdate) {
	chat := w.N.C.Telegram.ChatID
	if cq := up.CallbackQuery; cq != nil {
		if cq.Message == nil || cq.Message.Chat.ID != chat {
			return
		}
		w.handleCallback(ctx, cq)
		return
	}
	if up.Message == nil || up.Message.Chat.ID != chat {
		return
	}
	if w.handleReasonReply(ctx, up.Message) {
		return
	}
	text := strings.TrimSpace(up.Message.Text)
	if f := strings.Fields(text); len(f) > 0 && strings.SplitN(f[0], "@", 2)[0] == "/diary" {
		w.sendDiary(ctx, strings.Join(f[1:], " "))
		return
	}
	reply := w.handle(ctx, text)
	if reply != "" {
		if err := w.N.telegramSend(ctx, reply); err != nil {
			w.logf("telegram reply: %v", err)
		}
	}
}

func (w *Watcher) handle(ctx context.Context, text string) string {
	f := strings.Fields(text)
	if len(f) == 0 {
		return ""
	}
	cmd := strings.SplitN(f[0], "@", 2)[0]
	switch cmd {
	case "/list":
		s, err := w.Cmd.List()
		if err != nil {
			return "error: " + err.Error()
		}
		return s
	case "/approve":
		if len(f) != 2 {
			return "usage: /approve <proposal id>"
		}
		res, err := w.Cmd.Approve(ctx, f[1])
		if err != nil {
			return "not approved: " + err.Error()
		}
		return fmt.Sprintf("%s: %s", f[1], res)
	case "/reject":
		if len(f) < 3 {
			return "usage: /reject <proposal id> <reason>"
		}
		if err := w.Cmd.Reject(f[1], strings.Join(f[2:], " ")); err != nil {
			return "error: " + err.Error()
		}
		return f[1] + ": rejected"
	case "/halt":
		reason := "halted from Telegram"
		if len(f) > 1 {
			reason = strings.Join(f[1:], " ")
		}
		if err := w.Cmd.Halt(reason); err != nil {
			return "error: " + err.Error()
		}
		return "HALT set. Remove the HALT file on the server to resume."
	case "/status":
		return w.Cmd.Status()
	case "/help", "/start":
		return "/list, /approve <id>, /reject <id> <reason>, /halt [reason], /status\n" +
			"/diary: 最新の日誌、/diary 12-21: その日の日誌、/diary list: 一覧\n" +
			"承認待ちのメッセージには「承認」「却下」のボタンも付きます（承認は確認のあと実行、却下は理由を返信）。"
	}
	return "unknown command; /help"
}
