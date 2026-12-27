package notify

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// The /diary command shows the owner's diary (ops/diary.go) on Telegram.
// Nothing is sent unless the owner asks. The Markdown is converted to
// Telegram's HTML; the agent's text can only produce the few tags below.

var monthDayRe = regexp.MustCompile(`^(\d{1,2})[-/](\d{1,2})$`)

// diaryDate turns the argument of /diary into a date ("" if not one).
func diaryDate(arg string, now time.Time) string {
	switch arg {
	case "今日", "today":
		return now.Format("2006-01-02")
	case "昨日", "yesterday":
		return now.AddDate(0, 0, -1).Format("2006-01-02")
	}
	if t, err := time.Parse("2006-1-2", strings.ReplaceAll(arg, "/", "-")); err == nil {
		return t.Format("2006-01-02")
	}
	if m := monthDayRe.FindStringSubmatch(arg); m != nil {
		mo, _ := strconv.Atoi(m[1])
		day, _ := strconv.Atoi(m[2])
		for y := now.Year(); y > now.Year()-2; y-- { // the most recent one
			t := time.Date(y, time.Month(mo), day, 0, 0, 0, 0, now.Location())
			if int(t.Month()) == mo && t.Day() == day && !t.After(now) {
				return t.Format("2006-01-02")
			}
		}
	}
	return ""
}

func (w *Watcher) sendDiary(ctx context.Context, arg string) {
	d := ops.NewDiary(w.StateDir)
	dates := d.Dates()
	now := w.now().In(d.Loc)
	if len(dates) == 0 {
		w.say(ctx, "まだ日誌がありません。次の定期実行（毎日 03:30 ごろ）のあとに読めます。")
		return
	}
	if arg == "list" || arg == "一覧" {
		w.sendMarkdown(ctx, d.IndexMarkdown(now, false), diaryKeyboard(dates, ""))
		return
	}
	date := dates[len(dates)-1]
	if arg != "" {
		if date = diaryDate(arg, now); date == "" {
			w.say(ctx, "日付が読めませんでした。例: /diary、/diary 12-21、/diary 昨日、/diary list")
			return
		}
	}
	entries := d.Entries(date)
	if len(entries) == 0 {
		if err := w.N.telegramSendMarkup(ctx, ops.DiaryDateJA(date)+" の日誌はありません。", diaryKeyboard(dates, date)); err != nil {
			w.logf("telegram reply: %v", err)
		}
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# 📓 日誌 %s\n", ops.DiaryDateJA(date))
	for _, e := range entries {
		b.WriteString("\n" + d.EntryMarkdown(e))
	}
	w.sendMarkdown(ctx, b.String(), diaryKeyboard(dates, date))
}

// diaryKeyboard links the days with entries before and after date (the
// newest day when date is empty).
func diaryKeyboard(dates []string, date string) any {
	var prev, next string
	for _, x := range dates {
		if date == "" || x < date {
			prev = x
		} else if x > date && next == "" {
			next = x
		}
	}
	var row []button
	if prev != "" {
		row = append(row, button{"◀ " + prev[5:], "dy:" + prev})
	}
	if next != "" {
		row = append(row, button{next[5:] + " ▶", "dy:" + next})
	}
	if date != "" {
		row = append(row, button{"一覧", "dy:list"})
	}
	return keyboard(row)
}

// sendMarkdown sends Markdown as one or more HTML messages; the buttons go
// under the last one. If Telegram refuses the HTML, the text is sent plain.
func (w *Watcher) sendMarkdown(ctx context.Context, md string, markup any) {
	msgs := splitMessages(markdownLines(md))
	for i, m := range addPages(msgs) {
		p := map[string]any{"chat_id": w.N.C.Telegram.ChatID, "text": m, "parse_mode": "HTML",
			"disable_web_page_preview": true}
		if i == len(msgs)-1 && markup != nil {
			p["reply_markup"] = markup
		}
		err := w.N.tgCall(ctx, "sendMessage", p)
		if err != nil && strings.Contains(err.Error(), "HTTP 400") {
			w.logf("telegram diary: %v (sending plain text)", err)
			delete(p, "parse_mode")
			p["text"] = html.UnescapeString(tagRe.ReplaceAllString(m, ""))
			err = w.N.tgCall(ctx, "sendMessage", p)
		}
		if err != nil {
			w.logf("telegram diary: %v", err)
			return
		}
	}
}

// addPages marks the parts of a text that needs several messages, above and
// below, so that a part read on its own shows what is missing.
func addPages(msgs []string) []string {
	if len(msgs) < 2 {
		return msgs
	}
	out := make([]string, len(msgs))
	for i, m := range msgs {
		p := fmt.Sprintf("[page %d of %d]", i+1, len(msgs))
		out[i] = p + "\n" + m + "\n" + p
	}
	return out
}

const (
	maxMessageUnits = 3800 // Telegram's limit is 4096 UTF-16 units
	maxLineRunes    = 600  // stays below maxMessageUnits even fully escaped
)

func units(s string) int { return len(utf16.Encode([]rune(s))) }

// splitMessages joins HTML lines into messages. Every line has its own
// balanced tags, so a message may end after any of them; it ends before a
// heading when one is near the end.
func splitMessages(lines []string) []string {
	var out []string
	var cur []string
	size := 0
	flush := func() {
		if t := strings.Trim(strings.Join(cur, "\n"), "\n"); t != "" {
			out = append(out, t)
		}
		cur, size = nil, 0
	}
	for _, l := range lines {
		n := units(l) + 1
		if size+n > maxMessageUnits {
			rest := []string(nil)
			for i := len(cur) - 1; i > len(cur)*2/3; i-- {
				if strings.HasPrefix(cur[i], "<b>") {
					rest = append(rest, cur[i:]...)
					cur = cur[:i]
					break
				}
			}
			flush()
			for _, r := range rest {
				cur = append(cur, r)
				size += units(r) + 1
			}
			if size+n > maxMessageUnits {
				flush()
			}
		}
		cur = append(cur, l)
		size += n
	}
	flush()
	return out
}

var (
	tagRe     = regexp.MustCompile(`</?(?:b|i|u|code)>`)
	headingRe = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	bulletRe  = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	hrRe      = regexp.MustCompile(`^\s*([-*_]\s*){3,}$`)
	tableSep  = regexp.MustCompile(`^\s*\|?[\s:|-]*-{2,}[\s:|-]*\|?\s*$`)
)

// markdownLines converts Markdown to lines of Telegram HTML.
func markdownLines(md string) []string {
	var out []string
	blank := func() {
		if len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}
	}
	fence := ""
	for _, raw := range strings.Split(md, "\n") {
		t := strings.TrimSpace(raw)
		if fence != "" {
			if strings.HasPrefix(t, fence) {
				fence = ""
				continue
			}
			for _, part := range wrapRunes(raw) {
				out = append(out, "<code>"+html.EscapeString(part)+"</code>")
			}
			continue
		}
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = t[:3]
			continue
		}
		for i, l := range wrapRunes(raw) {
			t := strings.TrimSpace(l)
			switch {
			case t == "":
				blank()
			case i > 0:
				out = append(out, inlineHTML(t))
			case headingRe.MatchString(t):
				m := headingRe.FindStringSubmatch(t)
				blank()
				h := tagRe.ReplaceAllString(inlineHTML(m[2]), "")
				switch len(m[1]) {
				case 1, 2:
					h = "<b><u>" + h + "</u></b>"
				case 3:
					h = "<b>■ " + h + "</b>"
				default:
					h = "<b>▸ " + h + "</b>"
				}
				out = append(out, h)
			case hrRe.MatchString(l):
				out = append(out, "──────────")
			case strings.HasPrefix(t, "|") && tableSep.MatchString(l):
			case strings.HasPrefix(t, "|"):
				cells := strings.Split(strings.Trim(t, "|"), "|")
				for j := range cells {
					cells[j] = inlineHTML(strings.TrimSpace(cells[j]))
				}
				out = append(out, "• "+strings.Join(cells, " ／ "))
			case bulletRe.MatchString(l):
				m := bulletRe.FindStringSubmatch(l)
				if len(strings.ReplaceAll(m[1], "\t", "  ")) >= 2 {
					out = append(out, "　◦ "+inlineHTML(m[2]))
				} else {
					out = append(out, "• "+inlineHTML(m[2]))
				}
			case strings.HasPrefix(t, ">"):
				out = append(out, "│ "+inlineHTML(strings.TrimSpace(strings.TrimLeft(t, "> "))))
			default:
				out = append(out, inlineHTML(t))
			}
		}
	}
	// No empty line between a heading and its text: phones are small.
	kept := out[:0]
	for i, l := range out {
		if l == "" && i > 0 && strings.HasPrefix(out[i-1], "<b>") && strings.HasSuffix(out[i-1], "</b>") {
			continue
		}
		kept = append(kept, l)
	}
	return kept
}

// wrapRunes cuts a very long line, after a sentence when possible.
func wrapRunes(s string) []string {
	r := []rune(s)
	var out []string
	for len(r) > maxLineRunes {
		cut := maxLineRunes
		for i := maxLineRunes; i > maxLineRunes/2; i-- {
			if r[i-1] == '。' || r[i-1] == ' ' {
				cut = i
				break
			}
		}
		out = append(out, string(r[:cut]))
		r = r[cut:]
	}
	return append(out, string(r))
}

// inlineHTML converts `code`, **bold**, *italic*, [links](…) (text only) and
// backslash escapes. Everything else is escaped.
func inlineHTML(s string) string {
	r := []rune(s)
	var b strings.Builder
	find := func(from int, mark string) int {
		m := []rune(mark)
		for i := from; i+len(m) <= len(r); i++ {
			if r[i] == '\\' && mark != "`" {
				i++
				continue
			}
			if string(r[i:i+len(m)]) == mark {
				return i
			}
		}
		return -1
	}
	for i := 0; i < len(r); i++ {
		switch c := r[i]; {
		case c == '\\' && i+1 < len(r) && strings.ContainsRune("\\`*_[]()<>#|~!-+.", r[i+1]):
			i++
			b.WriteString(html.EscapeString(string(r[i])))
			continue
		case c == '`':
			if j := find(i+1, "`"); j > i+1 {
				b.WriteString("<code>" + html.EscapeString(string(r[i+1:j])) + "</code>")
				i = j
				continue
			}
		case c == '*' && i+1 < len(r) && r[i+1] == '*':
			if j := find(i+2, "**"); j > i+2 {
				b.WriteString("<b>" + tagless(inlineHTML(string(r[i+2:j]))) + "</b>")
				i = j + 1
				continue
			}
			b.WriteString("**")
			i++
			continue
		case c == '*' && i+1 < len(r) && r[i+1] != ' ':
			if j := find(i+1, "*"); j > i+1 && r[j-1] != ' ' {
				b.WriteString("<i>" + tagless(inlineHTML(string(r[i+1:j]))) + "</i>")
				i = j
				continue
			}
		case c == '[':
			if j := find(i+1, "]"); j > i+1 && j+1 < len(r) && r[j+1] == '(' {
				if k := find(j+2, ")"); k > 0 {
					b.WriteString(tagless(inlineHTML(string(r[i+1 : j]))))
					i = k
					continue
				}
			}
		}
		b.WriteString(html.EscapeString(string(r[i])))
	}
	return b.String()
}

// tagless keeps nested text free of tags (Telegram forbids tags in code and
// it keeps every line balanced).
func tagless(h string) string { return tagRe.ReplaceAllString(h, "") }
