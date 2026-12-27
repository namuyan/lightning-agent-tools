package ops

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// The diary is the owner's record of what the agent did and what happened on
// the node, one entry per run. The agent writes the text (diary_ja of
// ops_end_run); the server adds a facts section from ops.db.
//
//	<state>/diary/entries/<date>_<run_id>.json   one file per run (the source)
//	<state>/diary/<date>.md, index.md            rendered from the entries
//
// It lives outside kb/ and outside state/runs on purpose: no ops_* tool and
// no briefing reads it, so text (including peer aliases) written in one run
// never comes back into a later run. Entries are keyed by run id and the
// Markdown is always rendered again from them, so sending ops_end_run twice
// cannot add an entry twice.

// MaxDiaryRunes caps diary_ja in characters (not bytes).
const MaxDiaryRunes = 4000

const diaryIndexDays = 30

// DiarySection is one block of the facts section. Lines are Markdown.
type DiarySection struct {
	Title string   `json:"title"`
	Lines []string `json:"lines"`
}

// DiaryEntry is one run in the diary.
type DiaryEntry struct {
	RunID     string         `json:"run_id"`
	Job       string         `json:"job"`
	Date      string         `json:"date"` // local date of the start
	StartedAt time.Time      `json:"started_at"`
	EndedAt   time.Time      `json:"ended_at"`
	Since     time.Time      `json:"since"` // the facts cover since..ended_at
	Body      string         `json:"body"`  // written by the agent
	Truncated bool           `json:"truncated,omitempty"`
	Chat      bool           `json:"chat,omitempty"` // made in a chat, not by the schedule
	Facts     []DiarySection `json:"facts"`
}

// Diary reads and writes the diary directory.
type Diary struct {
	Dir string
	Loc *time.Location // default time.Local (TZ of the container)
}

// NewDiary returns the diary below a state directory.
func NewDiary(stateDir string) *Diary {
	return &Diary{Dir: filepath.Join(stateDir, "diary"), Loc: time.Local}
}

var (
	diaryMu     sync.Mutex
	runIDRe     = regexp.MustCompile(`^run-(\d{8}-\d{4})-(daily|weekly|alert)$`)
	diaryDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// ParseRunID returns the job and the start time encoded in a run id.
func ParseRunID(id string) (Job, time.Time, bool) {
	m := runIDRe.FindStringSubmatch(id)
	if m == nil {
		return "", time.Time{}, false
	}
	t, err := time.Parse("20060102-1504", m[1])
	if err != nil {
		return "", time.Time{}, false
	}
	return Job(m[2]), t, true
}

func (d *Diary) loc() *time.Location {
	if d.Loc == nil {
		return time.Local
	}
	return d.Loc
}

func (d *Diary) entryPath(date, runID string) string {
	return filepath.Join(d.Dir, "entries", date+"_"+runID+".json")
}

// Entry returns the stored entry of a run.
func (d *Diary) Entry(runID string) (DiaryEntry, bool) {
	var e DiaryEntry
	_, start, ok := ParseRunID(runID)
	if !ok {
		return e, false
	}
	err := ReadJSON(d.entryPath(start.In(d.loc()).Format("2006-01-02"), runID), &e)
	return e, err == nil
}

// Save stores the entry (replacing the run's earlier one) and renders the
// day and the index again. RunID must be valid; Job, Date and StartedAt are
// taken from it.
func (d *Diary) Save(e DiaryEntry) error {
	job, start, ok := ParseRunID(e.RunID)
	if !ok {
		return fmt.Errorf("invalid run id %q", e.RunID)
	}
	e.Job, e.StartedAt = string(job), start
	e.Date = start.In(d.loc()).Format("2006-01-02")
	diaryMu.Lock()
	defer diaryMu.Unlock()
	if err := WriteJSON(d.entryPath(e.Date, e.RunID), e, 0o640); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(d.Dir, e.Date+".md"), []byte(d.DayMarkdown(e.Date)), 0o640); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(d.Dir, "index.md"), []byte(d.IndexMarkdown(e.EndedAt, true)), 0o640)
}

// Dates returns the days with entries, oldest first.
func (d *Diary) Dates() []string {
	ents, _ := os.ReadDir(filepath.Join(d.Dir, "entries"))
	var out []string
	for _, e := range ents { // sorted by name, so by date
		date, _, ok := strings.Cut(e.Name(), "_")
		if !ok || !diaryDateRe.MatchString(date) || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		if len(out) == 0 || out[len(out)-1] != date {
			out = append(out, date)
		}
	}
	return out
}

// Entries returns the entries of one day, in order of start.
func (d *Diary) Entries(date string) []DiaryEntry {
	if !diaryDateRe.MatchString(date) {
		return nil
	}
	paths, _ := filepath.Glob(filepath.Join(d.Dir, "entries", date+"_*.json"))
	var out []DiaryEntry
	for _, p := range paths {
		var e DiaryEntry
		if ReadJSON(p, &e) == nil {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out
}

var weekdaysJA = [...]string{"日", "月", "火", "水", "木", "金", "土"}

// DiaryDateJA renders a date with its weekday.
func DiaryDateJA(date string) string {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		return date
	}
	return date + "（" + weekdaysJA[t.Weekday()] + "）"
}

func jobJA(job string) string {
	switch Job(job) {
	case JobDaily:
		return "daily（毎日の見回り）"
	case JobWeekly:
		return "weekly（週の振り返り）"
	case JobAlert:
		return "alert（アラート対応）"
	}
	return job
}

func (e DiaryEntry) titleJA() string {
	if e.Chat {
		return "オーナーとの会話（" + e.Job + "）"
	}
	return jobJA(e.Job)
}

// DayMarkdown renders one day.
func (d *Diary) DayMarkdown(date string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 日誌 %s\n\n[一覧](index.md)\n", DiaryDateJA(date))
	for _, e := range d.Entries(date) {
		b.WriteString("\n" + d.EntryMarkdown(e))
	}
	return b.String()
}

// EntryMarkdown renders one run. The agent's text cannot open a section of
// its own level, so it cannot pass for the server's facts.
func (d *Diary) EntryMarkdown(e DiaryEntry) string {
	var b strings.Builder
	local := func(t time.Time) string { return t.In(d.loc()).Format("1/2 15:04") }
	fmt.Fprintf(&b, "## %s %s\n\n", e.StartedAt.In(d.loc()).Format("15:04"), e.titleJA())
	b.WriteString("### エージェントの日誌\n\n")
	if body := diaryBodyMarkdown(e.Body); body != "" {
		b.WriteString(body + "\n")
		if e.Truncated {
			fmt.Fprintf(&b, "\n（%d 文字を超えたため、ここで切りました）\n", MaxDiaryRunes)
		}
	} else {
		b.WriteString("（この実行では本文がありません）\n")
	}
	b.WriteString("\n### 事実欄（サーバーが記録）\n\n")
	fmt.Fprintf(&b, "- 対象の期間: %s 〜 %s\n", local(e.Since), local(e.EndedAt))
	fmt.Fprintf(&b, "- 実行: `%s`（%s 〜 %s）\n", e.RunID, local(e.StartedAt), local(e.EndedAt))
	for _, s := range e.Facts {
		if len(s.Lines) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n#### %s\n\n%s\n", s.Title, strings.Join(s.Lines, "\n"))
	}
	return b.String()
}

// IndexMarkdown lists the last days, newest first. Days without any run
// (the agent did not come) are shown, since a missing entry is news too.
func (d *Diary) IndexMarkdown(now time.Time, links bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 日誌の一覧（直近 %d 日）\n\n", diaryIndexDays)
	dates := d.Dates()
	if len(dates) == 0 {
		return b.String() + "まだ日誌がありません。\n"
	}
	have := map[string]bool{}
	for _, x := range dates {
		have[x] = true
	}
	today := now.In(d.loc())
	for i := 0; i < diaryIndexDays; i++ {
		date := time.Date(today.Year(), today.Month(), today.Day()-i, 12, 0, 0, 0, d.loc()).Format("2006-01-02")
		if date < dates[0] {
			break
		}
		if !have[date] {
			if i > 0 { // today's run may still come
				fmt.Fprintf(&b, "- %s 実行の記録なし\n", DiaryDateJA(date))
			}
			continue
		}
		label := DiaryDateJA(date)
		if links {
			label = "[" + label + "](" + date + ".md)"
		}
		fmt.Fprintf(&b, "- **%s**\n", label)
		for _, e := range d.Entries(date) {
			job := e.Job
			if e.Chat {
				job = "会話"
			}
			fmt.Fprintf(&b, "  - %s: %s\n", job, diarySummary(e.Body))
		}
	}
	return b.String()
}

// diarySummary is the first line of text of the body.
func diarySummary(body string) string {
	for _, l := range strings.Split(body, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "```") {
			continue
		}
		t = strings.TrimLeft(t, "-*+> ")
		t = strings.NewReplacer("**", "", "`", "").Replace(t)
		if t == "" {
			continue
		}
		return MDEscape(truncRunes(t, 60))
	}
	return "（本文なし）"
}

// CleanDiaryBody normalises diary_ja and cuts it at MaxDiaryRunes.
func CleanDiaryBody(s string) (string, bool) {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\r\n", "\n"), "")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || isBidi(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= MaxDiaryRunes {
		return s, false
	}
	return strings.TrimSpace(string([]rune(s)[:MaxDiaryRunes])), true
}

var (
	mdHeadingRe = regexp.MustCompile(`^\s{0,3}#{1,6}\s+`)
	mdRuleRe    = regexp.MustCompile(`^\s*(=+|-{2,})\s*$`)
	mdTagRe     = regexp.MustCompile(`<([A-Za-z!/?])`)
)

// diaryBodyMarkdown makes the agent's text safe to embed: headings go below
// the entry's own sections, raw HTML and images are disabled, and an open
// code fence is closed.
func diaryBodyMarkdown(body string) string {
	var out []string
	fence := ""
	for _, l := range strings.Split(strings.TrimSpace(body), "\n") {
		t := strings.TrimSpace(l)
		if fence != "" {
			out = append(out, l)
			if strings.HasPrefix(t, fence) {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = t[:3]
			out = append(out, l)
			continue
		}
		switch {
		case mdHeadingRe.MatchString(l):
			l = "#### " + mdHeadingRe.ReplaceAllString(l, "")
		case mdRuleRe.MatchString(l): // would turn the line above into a heading
			out = append(out, "", "* * *")
			continue
		}
		l = mdTagRe.ReplaceAllString(l, `\<$1`)
		out = append(out, strings.ReplaceAll(l, "![", `\![`))
	}
	if fence != "" {
		out = append(out, fence)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func isBidi(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F
}

func truncRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// MDEscape escapes text so that Markdown shows it as it is, on one line.
func MDEscape(s string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(s, "") {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteRune(' ')
		case unicode.IsControl(r) || isBidi(r):
		case strings.ContainsRune("\\`*_[]()<>#|~!", r):
			b.WriteRune('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
