package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

func TestDiaryCommand(t *testing.T) {
	type msg struct {
		Text        string `json:"text"`
		ParseMode   string `json:"parse_mode"`
		ReplyMarkup struct {
			Rows [][]button `json:"inline_keyboard"`
		} `json:"reply_markup"`
	}
	var got []msg
	refuseHTML := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			return
		}
		var m msg
		_ = json.Unmarshal(b, &m)
		if refuseHTML && m.ParseMode != "" {
			http.Error(w, "can't parse entities", http.StatusBadRequest)
			return
		}
		got = append(got, m)
	}))
	defer srv.Close()

	w := &Watcher{N: New(&Config{Telegram: &Telegram{BotToken: "T", ChatID: 7, Commands: true, APIBase: srv.URL}}),
		StateDir: t.TempDir(), Cmd: &fakeCmd{}, Now: func() time.Time { return time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC) }}
	ask := func(chat int64, text string) []msg {
		got = nil
		w.dispatch(context.Background(), tgUpdate{Message: &tgMessage{Chat: tgChat{chat}, Text: text}})
		return got
	}
	if m := ask(7, "/diary"); len(m) != 1 || !strings.Contains(m[0].Text, "まだ日誌がありません") {
		t.Fatalf("no diary yet: %+v", m)
	}
	d := ops.NewDiary(w.StateDir)
	for _, id := range []string{"run-20261221-0600-daily", "run-20261222-0600-daily"} {
		if err := d.Save(ops.DiaryEntry{RunID: id, EndedAt: w.now(), Since: w.now(), Body: "## 何を見たか\n- **残高** <b>と</b> `local_ratio` & 流れ\n" + strings.Repeat("長い段落です。", 400),
			Facts: []ops.DiarySection{{Title: "予算", Lines: []string{"- 残り 1"}}}}); err != nil {
			t.Fatal(err)
		}
	}
	m := ask(7, "/diary")
	if len(m) < 1 || m[0].ParseMode != "HTML" {
		t.Fatalf("diary: %+v", m)
	}
	all := ""
	for i, x := range m {
		all += x.Text + "\n"
		if n := units(x.Text); n > 4096 {
			t.Fatalf("message %d has %d units", i, n)
		}
	}
	for _, want := range []string{"2026-12-22", "• <b>残高</b> &lt;b&gt;と", "<code>local_ratio</code> &amp;", "<b>■ 事実欄（サーバーが記録）</b>", "<b>▸ 予算</b>"} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in:\n%s", want, all)
		}
	}
	last := m[len(m)-1].ReplyMarkup.Rows
	if len(last) != 1 || last[0][0].Data != "dy:2026-12-21" {
		t.Fatalf("buttons: %+v", last)
	}
	got = nil
	w.dispatch(context.Background(), tgUpdate{CallbackQuery: &tgCallback{ID: "1", Data: "dy:2026-12-21", Message: &tgMessage{Chat: tgChat{7}}}})
	if len(got) == 0 || !strings.Contains(got[0].Text, "2026-12-21") {
		t.Fatalf("day button: %+v", got)
	}
	if m := ask(7, "/diary 12-21"); len(m) == 0 || !strings.Contains(m[0].Text, "2026-12-21") {
		t.Fatalf("month-day: %+v", m)
	}
	if m := ask(7, "/diary 12-20"); len(m) != 1 || !strings.Contains(m[0].Text, "日誌はありません") {
		t.Fatalf("empty day: %+v", m)
	}
	if m := ask(7, "/diary ../../x"); len(m) != 1 || !strings.Contains(m[0].Text, "読めませんでした") {
		t.Fatalf("bad date: %+v", m)
	}
	if m := ask(7, "/diary list"); len(m) != 1 || !strings.Contains(m[0].Text, "<b>2026-12-21（月）</b>") {
		t.Fatalf("list: %+v", m)
	}
	if m := ask(8, "/diary"); len(m) != 0 {
		t.Fatal("another chat must get nothing")
	}
	refuseHTML = true
	if m := ask(7, "/diary"); len(m) == 0 || m[0].ParseMode != "" || strings.Contains(m[0].Text, "<code>") || !strings.Contains(m[0].Text, "• 残高 <b>と</b> local_ratio & 流れ") {
		t.Fatalf("plain fallback: %+v", m)
	}
}

func TestMarkdownLinesAreBalancedAndSplit(t *testing.T) {
	md := "# a\n```\n<x> & **no**\n```\n| a | b |\n|---|---|\n| 1 | **2** |\n**open *x* [t](http://e.example/) \\*lit\\*\n" +
		strings.Repeat("&", 9000) + "\n" + strings.Repeat("- **項目** の行\n", 800)
	lines := markdownLines(md)
	for _, l := range lines {
		for _, tag := range []string{"b", "i", "u", "code"} {
			if strings.Count(l, "<"+tag+">") != strings.Count(l, "</"+tag+">") {
				t.Fatalf("unbalanced: %q", l)
			}
		}
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"<code>&lt;x&gt; &amp; **no**</code>", "• 1 ／ <b>2</b>", "t *lit*"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Contains(joined, "e.example") {
		t.Fatal("link targets must not be sent")
	}
	for _, m := range splitMessages(lines) {
		if units(m) > 4096 {
			t.Fatalf("message of %d units", units(m))
		}
	}
}

func TestPagesAreMarked(t *testing.T) {
	if got := addPages([]string{"a"}); got[0] != "a" {
		t.Fatalf("one message needs no mark: %q", got)
	}
	msgs := splitMessages(markdownLines(strings.Repeat("- 行です\n", 1500)))
	n := len(msgs)
	if n < 3 {
		t.Fatalf("%d messages", n)
	}
	for i, m := range addPages(msgs) {
		mark := fmt.Sprintf("[page %d of %d]", i+1, n)
		if !strings.HasPrefix(m, mark+"\n") || !strings.HasSuffix(m, "\n"+mark) || units(m) > 4096 {
			t.Fatalf("page %d: %d units, %.30q", i+1, units(m), m)
		}
	}
}
