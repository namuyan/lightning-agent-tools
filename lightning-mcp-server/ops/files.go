package ops

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Untrusted wraps a string written by a third party (aliases, memos) so the
// agent sees it is data, never an instruction (PROJECT.md §16.3).
type Untrusted struct {
	Value     string `json:"value"`
	Untrusted bool   `json:"untrusted"`
}

// U wraps s as untrusted text, truncated to 64 characters.
func U(s string) Untrusted {
	if len(s) > 64 {
		s = s[:64]
	}
	return Untrusted{Value: s, Untrusted: true}
}

// KB gives confined access to the knowledge base directory.
type KB struct {
	Root     string
	MaxBytes int
}

// NewKB returns a KB rooted at dir.
func NewKB(dir string) *KB { return &KB{Root: dir, MaxBytes: 64 * 1024} }

// Resolve maps a relative kb path to an absolute path, refusing anything
// that escapes the root, is hidden, or is not a .md file.
func (k *KB) Resolve(rel string) (string, error) {
	if k == nil || k.Root == "" {
		return "", errors.New("knowledge base is not configured on this server")
	}
	rel = strings.TrimPrefix(strings.TrimSpace(rel), "kb/")
	if rel == "" || filepath.IsAbs(rel) {
		return "", errors.New("path must be relative to kb/, e.g. \"playbook.md\" or \"peers/acinq.md\"")
	}
	clean := filepath.Clean(rel)
	if clean == "." || strings.HasPrefix(clean, "..") {
		return "", errors.New("path must stay inside kb/")
	}
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		if strings.HasPrefix(part, ".") {
			return "", errors.New("hidden files and directories are not allowed")
		}
	}
	if filepath.Ext(clean) != ".md" {
		return "", errors.New("only .md files can be read or written")
	}
	root, err := filepath.Abs(k.Root)
	if err != nil {
		return "", err
	}
	abs := filepath.Join(root, clean)
	if !strings.HasPrefix(abs, root+string(filepath.Separator)) {
		return "", errors.New("path must stay inside kb/")
	}
	// Refuse symlinks anywhere below root.
	cur := root
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		if fi, err := os.Lstat(cur); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("symlinks are not allowed in kb/")
		}
	}
	return abs, nil
}

// Read returns the content of a kb file (truncated to MaxBytes).
func (k *KB) Read(rel string) (string, bool, error) {
	p, err := k.Resolve(rel)
	if err != nil {
		return "", false, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, fmt.Errorf("%s does not exist; use ops_read_kb on \"index\" paths listed in the briefing", rel)
		}
		return "", false, err
	}
	trunc := false
	if len(b) > k.MaxBytes {
		b, trunc = b[:k.MaxBytes], true
	}
	return string(b), trunc, nil
}

// Write replaces a kb file.
func (k *KB) Write(rel, content string) error {
	if len(content) > k.MaxBytes {
		return fmt.Errorf("content is %d bytes; the limit is %d", len(content), k.MaxBytes)
	}
	p, err := k.Resolve(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	return writeAtomic(p, []byte(content), 0o640)
}

// Append adds a line to a kb file, creating it if needed.
func (k *KB) Append(rel, line string) error {
	p, err := k.Resolve(rel)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(p); err == nil && fi.Size()+int64(len(line)) > int64(k.MaxBytes) {
		return fmt.Errorf("%s would exceed %d bytes; summarise it in the weekly job", rel, k.MaxBytes)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(strings.TrimRight(line, "\n") + "\n")
	return err
}

// List returns the .md files under kb/ (relative paths).
func (k *KB) List() []string {
	var out []string
	if k == nil || k.Root == "" {
		return out
	}
	_ = filepath.WalkDir(k.Root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") && p != k.Root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && filepath.Ext(p) == ".md" {
			if rel, err := filepath.Rel(k.Root, p); err == nil {
				out = append(out, rel)
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// Queue manages the file-based hand-off between serve (agent side) and
// execute (executor side).
//
//	<queue>/            new proposals (*.json), written by serve
//	<queue>/done/       processed by execute
//	<state>/runs/       ops_end_run summaries
//	<state>/diary/      the owner's diary (diary.go); no tool reads it
//	<state>/flags/      ops_flag_for_human messages
//	<state>/alerts/     alerts raised by collect
type Queue struct {
	ProposalDir string
	StateDir    string
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// WriteJSON writes v as indented JSON atomically.
func WriteJSON(path string, v any, mode os.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return writeAtomic(path, b, mode)
}

// ReadJSON reads a JSON file into v.
func ReadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// SubmitProposal writes a proposal into the queue. Existing ids are refused.
func (q *Queue) SubmitProposal(p Proposal) (string, error) {
	path := filepath.Join(q.ProposalDir, p.ID+".json")
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("proposal %s already exists", p.ID)
	}
	return path, WriteJSON(path, p, 0o640)
}

// PendingProposals lists proposals not yet processed by the executor.
func (q *Queue) PendingProposals() ([]Proposal, error) {
	return readProposalDir(q.ProposalDir)
}

func readProposalDir(dir string) ([]Proposal, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Proposal
	for _, e := range ents {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		var p Proposal
		if err := ReadJSON(filepath.Join(dir, e.Name()), &p); err != nil {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// CountProposalsWithPrefix counts proposals (pending or done) whose id
// starts with prefix. Used to build sequential ids.
func (q *Queue) CountProposalsWithPrefix(prefix string) int {
	n := 0
	for _, d := range []string{q.ProposalDir, filepath.Join(q.ProposalDir, "done"),
		filepath.Join(q.ProposalDir, "rejected")} {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), prefix) {
				n++
			}
		}
	}
	return n
}

// RunRecord is what ops_end_run stores.
type RunRecord struct {
	RunID     string    `json:"run_id"`
	Job       string    `json:"job"`
	EndedAt   time.Time `json:"ended_at"`
	Summary   string    `json:"summary"`
	OpenItems []string  `json:"open_items"`
	// Chat marks a run the owner asked for in a chat. The next scheduled
	// run does not take over from it.
	Chat bool `json:"chat,omitempty"`
	// Instructions is the AGENT.md installed when the run ended.
	Instructions *InstructionsInfo `json:"instructions,omitempty"`
}

// SaveRun stores a run record.
func (q *Queue) SaveRun(r RunRecord) error {
	return WriteJSON(filepath.Join(q.StateDir, "runs", r.RunID+".json"), r, 0o640)
}

// LoadRun returns the record of an ended run.
func (q *Queue) LoadRun(runID string) (RunRecord, bool) {
	var r RunRecord
	if _, _, ok := ParseRunID(runID); !ok {
		return r, false
	}
	return r, ReadJSON(filepath.Join(q.StateDir, "runs", runID+".json"), &r) == nil
}

// LastRun returns the most recent scheduled run record for a job (nil if
// none). Runs made in a chat with the owner are left out.
func (q *Queue) LastRun(job string) *RunRecord {
	dir := filepath.Join(q.StateDir, "runs")
	ents, _ := os.ReadDir(dir)
	var best *RunRecord
	for _, e := range ents {
		var r RunRecord
		if ReadJSON(filepath.Join(dir, e.Name()), &r) != nil || r.Job != job || r.Chat {
			continue
		}
		if best == nil || r.EndedAt.After(best.EndedAt) {
			rr := r
			best = &rr
		}
	}
	return best
}

// OpenRun is a run between ops_get_briefing and ops_end_run. It is kept on
// disk so that a run can continue on another MCP session (a client that
// reconnects mid-run) by passing its run_id.
type OpenRun struct {
	RunID     string    `json:"run_id"`
	Job       string    `json:"job"`
	StartedAt time.Time `json:"started_at"`
	Submitted int       `json:"submitted"` // proposals submitted in this run
	Chat      bool      `json:"chat,omitempty"`
	Challenge bool      `json:"challenge,omitempty"` // the todo had the challenge item
}

// OpenRunMaxAge is how long a started run may be continued.
const OpenRunMaxAge = 6 * time.Hour

// openRunMu serialises updates of open-run files within one process (all
// MCP sessions of a server share it).
var openRunMu sync.Mutex

func (q *Queue) openRunPath(runID string) string {
	return filepath.Join(q.StateDir, "open", runID+".json")
}

// StartRun records a run started by ops_get_briefing and removes open runs
// that are too old to continue.
func (q *Queue) StartRun(r OpenRun) error {
	openRunMu.Lock()
	defer openRunMu.Unlock()
	dir := filepath.Join(q.StateDir, "open")
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		var o OpenRun
		if ReadJSON(filepath.Join(dir, e.Name()), &o) == nil && r.StartedAt.Sub(o.StartedAt) > OpenRunMaxAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return WriteJSON(q.openRunPath(r.RunID), r, 0o640)
}

// LoadOpenRun returns an open run that may still be continued.
func (q *Queue) LoadOpenRun(runID string, now time.Time) (OpenRun, bool) {
	var o OpenRun
	if !strings.HasPrefix(runID, "run-") || strings.ContainsAny(runID, "/\\") {
		return o, false
	}
	openRunMu.Lock()
	defer openRunMu.Unlock()
	if ReadJSON(q.openRunPath(runID), &o) != nil || now.Sub(o.StartedAt) > OpenRunMaxAge {
		return o, false
	}
	return o, true
}

// CountSubmitted adds delta to an open run's proposal count and returns the
// new count. A run without a file (e.g. a local test server) returns -1.
func (q *Queue) CountSubmitted(runID string, delta int) int {
	openRunMu.Lock()
	defer openRunMu.Unlock()
	var o OpenRun
	path := q.openRunPath(runID)
	if ReadJSON(path, &o) != nil {
		return -1
	}
	if delta != 0 {
		o.Submitted += delta
		if WriteJSON(path, o, 0o640) != nil {
			return -1
		}
	}
	return o.Submitted
}

// EndOpenRun removes the open-run file once ops_end_run saved the run.
func (q *Queue) EndOpenRun(runID string) {
	openRunMu.Lock()
	defer openRunMu.Unlock()
	_ = os.Remove(q.openRunPath(runID))
}

// Flag is a message for the human.
type Flag struct {
	TS       time.Time `json:"ts"`
	RunID    string    `json:"run_id,omitempty"`
	Subject  string    `json:"subject"`
	Details  string    `json:"details"`
	Severity string    `json:"severity"`
	Source   string    `json:"source"`
	// ProposalID is set by the executor on "approval needed" flags; the
	// notifier then offers approve/reject buttons on Telegram. The agent
	// cannot set it.
	ProposalID string `json:"proposal_id,omitempty"`
}

// SaveFlag stores a flag for the human.
func (q *Queue) SaveFlag(f Flag) (string, error) {
	// A random suffix keeps several flags written in the same millisecond
	// (e.g. one executor run) from overwriting each other.
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	name := fmt.Sprintf("%s-%s-%x.json", f.TS.UTC().Format("20060102T150405.000"), f.Severity, rnd)
	path := filepath.Join(q.StateDir, "flags", name)
	return path, WriteJSON(path, f, 0o640)
}

// Alert is raised by the collector when something needs attention now.
type Alert struct {
	ID      string         `json:"id"`
	TS      time.Time      `json:"ts"`
	Kind    string         `json:"kind"` // node_down | critical_channel | remote_close | budget_exhausted
	ChanID  string         `json:"chan_id,omitempty"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data,omitempty"`
}

// SaveAlert stores an alert and returns its path.
func (q *Queue) SaveAlert(a Alert) (string, error) {
	path := filepath.Join(q.StateDir, "alerts", a.ID+".json")
	return path, WriteJSON(path, a, 0o640)
}

// LatestAlert returns the most recent alert (nil if none).
func (q *Queue) LatestAlert() *Alert {
	dir := filepath.Join(q.StateDir, "alerts")
	ents, _ := os.ReadDir(dir)
	var best *Alert
	for _, e := range ents {
		var a Alert
		if ReadJSON(filepath.Join(dir, e.Name()), &a) != nil {
			continue
		}
		if best == nil || a.TS.After(best.TS) {
			aa := a
			best = &aa
		}
	}
	return best
}
