package ops

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DiaryFactsInput is what BuildDiaryFacts needs.
type DiaryFactsInput struct {
	Store  *Store
	Queue  *Queue
	KB     *KB // may be nil
	RunID  string
	Since  time.Time
	Now    time.Time
	Limits Limits
	Loc    *time.Location
}

const diaryMaxLines = 12

// DiarySince returns where the facts of a run begin: the end of the previous
// run of the same job (so a daily entry covers about a day, a weekly one
// about a week), within limits.
func (q *Queue) DiarySince(runID string, now time.Time) time.Time {
	job, start, ok := ParseRunID(runID)
	def, max := 24*time.Hour, 7*24*time.Hour
	switch job {
	case JobWeekly:
		def, max = 7*24*time.Hour, 14*24*time.Hour
	case JobAlert:
		max = 24 * time.Hour
	}
	var prev time.Time
	if ok {
		dir := filepath.Join(q.StateDir, "runs")
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			var r RunRecord
			if ReadJSON(filepath.Join(dir, e.Name()), &r) != nil || r.Job != string(job) ||
				r.RunID == runID || r.Chat || r.EndedAt.After(start.Add(time.Minute)) {
				continue
			}
			if r.EndedAt.After(prev) {
				prev = r.EndedAt
			}
		}
	}
	if prev.IsZero() {
		return now.Add(-def)
	}
	if now.Sub(prev) > max {
		return now.Add(-max)
	}
	return prev
}

// BuildDiaryFacts collects the facts section from ops.db and the state
// files. A part that cannot be read says so; it never fails as a whole.
func BuildDiaryFacts(in DiaryFactsInput) []DiarySection {
	if in.Loc == nil {
		in.Loc = time.Local
	}
	chans, names := in.channels()
	return []DiarySection{
		in.nodeSection(),
		chans,
		in.liquiditySection(names),
		in.proposalSection(names),
		in.decisionSection(names),
		in.predictionSection(names),
		in.budgetSection(),
		in.noticeSection(names),
		in.linkSection(),
	}
}

func unreadable(title string, err error) DiarySection {
	return DiarySection{title, []string{"- 読み取れませんでした: " + MDEscape(truncRunes(err.Error(), 120))}}
}

func capLines(lines []string) []string {
	if len(lines) > diaryMaxLines {
		n := len(lines) - diaryMaxLines
		return append(lines[:diaryMaxLines:diaryMaxLines], fmt.Sprintf("- ほか %d 件", n))
	}
	return lines
}

// fmtSat groups digits: 1234567 → 1,234,567.
func fmtSat(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

func signedSat(n int64) string {
	if n > 0 {
		return "+" + fmtSat(n)
	}
	return fmtSat(n)
}

func healthJA(l HealthLabel) string {
	switch l {
	case HealthHealthy:
		return "🟢 healthy"
	case HealthWatch:
		return "🟡 watch"
	case HealthDanger:
		return "🟠 danger"
	case HealthCritical:
		return "🔴 critical"
	}
	return "⚪ 未判定"
}

func (in DiaryFactsInput) nodeSection() DiarySection {
	const title = "ノード"
	ns, err := in.Store.NodeStatus(in.Now)
	if err != nil {
		return unreadable(title, err)
	}
	state := "オンライン・同期済み"
	switch {
	case ns.DataStale:
		state = "⚠ データが古い（collect が止まっている可能性）"
	case !ns.Online:
		state = "⚠ 応答なし"
	case !ns.Synced:
		state = "⚠ 同期していない"
	}
	s := DiarySection{Title: title, Lines: []string{
		fmt.Sprintf("- 状態: %s（7日の稼働率 %v%%）", state, ns.SyncedUptime7dPct)}}
	date, health, err := in.Store.LatestHealth()
	if err != nil {
		return s
	}
	n := map[HealthLabel]int{}
	for _, h := range health {
		n[h.Result.Label]++
	}
	s.Lines = append(s.Lines, fmt.Sprintf("- 健康状態: healthy %d / watch %d / danger %d / critical %d（%s の判定）",
		n[HealthHealthy], n[HealthWatch], n[HealthDanger], n[HealthCritical], date))
	return s
}

// localAt returns our side of a channel at the last snapshot up to ts, and
// when that snapshot was taken.
func (s *Store) localAt(chanID string, ts int64) (local, at int64, ok bool) {
	err := s.DB.QueryRow(`SELECT local_sat, ts FROM channel_snapshots WHERE chan_id=? AND ts<=?
		ORDER BY ts DESC LIMIT 1`, chanID, ts).Scan(&local, &at)
	return local, at, err == nil
}

// localFeeAt returns our fee on a channel at the last policy row up to ts.
func (s *Store) localFeeAt(chanID string, ts int64) (int64, bool) {
	var v int64
	err := s.DB.QueryRow(`SELECT fee_ppm FROM policy_snapshots WHERE chan_id=? AND side='local' AND ts<=?
		ORDER BY ts DESC LIMIT 1`, chanID, ts).Scan(&v)
	return v, err == nil
}

// flowBetween sums the forwards of a channel with from < ts <= to.
func (s *Store) flowBetween(chanID string, from, to int64) (out, in, fee, n int64, err error) {
	var outMsat, inMsat, feeMsat sql.NullInt64
	err = s.DB.QueryRow(`SELECT
		SUM(CASE WHEN chan_out=? THEN amt_out_msat ELSE 0 END),
		SUM(CASE WHEN chan_in=? THEN amt_in_msat ELSE 0 END),
		SUM(CASE WHEN chan_out=? THEN fee_msat ELSE 0 END), COUNT(*)
		FROM forwards WHERE (chan_out=? OR chan_in=?) AND ts>? AND ts<=?`,
		chanID, chanID, chanID, chanID, chanID, from, to).Scan(&outMsat, &inMsat, &feeMsat, &n)
	return outMsat.Int64 / 1000, inMsat.Int64 / 1000, feeMsat.Int64 / 1000, n, err
}

// channels returns the channel section and the display name of each channel.
// Aliases are text written by strangers: quoted, escaped and cut, always
// next to the channel id.
func (in DiaryFactsInput) channels() (DiarySection, map[string]string) {
	const title = "チャネル（期間中の動き）"
	names := map[string]string{}
	chans, err := in.Store.LatestChannels()
	if err != nil {
		return unreadable(title, err), names
	}
	date, health, _ := in.Store.LatestHealth()
	_, cands, _ := in.Store.Candidates(date, "")
	paid := liquidityCandidates(cands)
	since, now := in.Since.Unix(), in.Now.Unix()
	s := DiarySection{Title: title}
	for _, c := range chans {
		name := "「" + MDEscape(truncRunes(strings.TrimSpace(c.PeerAlias), 32)) + "」"
		if strings.TrimSpace(c.PeerAlias) == "" {
			name = "`" + c.ChanID + "`"
		}
		names[c.ChanID] = name
		pct := func(v int64) string {
			if c.CapacitySat <= 0 {
				return "?"
			}
			return fmt.Sprintf("%.0f%%", float64(v)*100/float64(c.CapacitySat))
		}
		h, scored := health[c.ChanID]
		head := fmt.Sprintf("- **%s** %s", name, healthJA(h.Result.Label))
		if !c.Active {
			head += "・⚠ 非アクティブ"
		}
		s.Lines = append(s.Lines, head)
		if scored && h.Result.Label != HealthHealthy {
			var rs []string
			for _, r := range h.Result.Reasons {
				rs = append(rs, ReasonJA(r))
			}
			s.Lines = append(s.Lines, "  - 判定の理由: "+strings.Join(rs, "／"))
		}
		bal := fmt.Sprintf("  - 自分側: %s sat（%s）", fmtSat(c.LocalSat), pct(c.LocalSat))
		// Forwards are polled together with the balances: counting from
		// snapshot to snapshot keeps both in step and loses no forward that
		// was collected just after a run ended.
		from := since
		if was, at, ok := in.Store.localAt(c.ChanID, since); ok {
			from = at
			if d := c.LocalSat - was; d != 0 {
				bal = fmt.Sprintf("  - 自分側: %s → %s（%s sat、いま %s sat）", pct(was), pct(c.LocalSat), signedSat(d), fmtSat(c.LocalSat))
			} else {
				bal += "・変化なし"
			}
		}
		flow := "  - フォワード: なし"
		if out, inn, fee, n, err := in.Store.flowBetween(c.ChanID, from, c.TS); err != nil {
			flow = "  - フォワード: 読み取れませんでした"
		} else if n > 0 {
			flow = fmt.Sprintf("  - フォワード: %d 件（出 %s・入 %s sat、収入 %s sat）", n, fmtSat(out), fmtSat(inn), fmtSat(fee))
		}
		s.Lines = append(s.Lines, bal, flow)
		if l := in.Store.failedOutJA(c.ChanID, since, now); l != "" {
			s.Lines = append(s.Lines, "  - 経路の試行（失敗）: "+l)
		}
		if scored {
			s.Lines = append(s.Lines, fmt.Sprintf("  - 最後のフォワード: 出 %s・入 %s", daysAgoJA(h.Metrics.DaysSinceFwdOut), daysAgoJA(h.Metrics.DaysSinceFwdIn)))
			ja, _ := Standby(h.Metrics, h.Result.Label, paid[c.ChanID])
			s.Lines = append(s.Lines, "  - 残高の調整: "+ja)
		}
		for _, l := range in.Store.ownerActions(c.ChanID, in.Now.Add(-7*24*time.Hour).Unix(), now) {
			s.Lines = append(s.Lines, "  - オーナーの操作（7日以内）: "+in.stamp(l.TS)+" "+liquidityJA(l.Kind)+" "+fmtSat(l.AmountSat)+" sat"+l.Detail)
		}
		if fee, ok := in.Store.localFeeAt(c.ChanID, now); ok {
			l := fmt.Sprintf("  - 手数料: %s ppm", fmtSat(fee))
			if was, ok := in.Store.localFeeAt(c.ChanID, since); ok && was != fee {
				l = fmt.Sprintf("  - 手数料: %s → %s ppm", fmtSat(was), fmtSat(fee))
			}
			s.Lines = append(s.Lines, l)
		}
		s.Lines = append(s.Lines, "  - ID: `"+c.ChanID+"`")
	}
	if len(chans) == 0 {
		s.Lines = []string{"- 開いているチャネルの記録がありません"}
	}
	return s, names
}

func chanName(names map[string]string, id string) string {
	if n, ok := names[id]; ok {
		return n
	}
	if id == "" {
		return ""
	}
	return "`" + strings.ReplaceAll(id, "`", "") + "`"
}

func (in DiaryFactsInput) stamp(ts int64) string {
	return time.Unix(ts, 0).In(in.Loc).Format("1/2 15:04")
}

// swapSyncLag is how late a swap may reach ops.db (execute quotes runs every
// 6 hours). The period starts that much earlier, so that a swap is rather
// shown twice (with its time) than never.
const swapSyncLag = 6 * 3600

func (in DiaryFactsInput) liquiditySection(names map[string]string) DiarySection {
	const title = "流動性の操作（Loop・リバランスなど）"
	rows, err := in.Store.DB.Query(`SELECT ts, kind, chan_id, amount_sat, cost_sat, estimated, origin
		FROM liquidity_costs WHERE ts>? AND ts<=? ORDER BY ts`, in.Since.Unix()-swapSyncLag, in.Now.Unix())
	if err != nil {
		return unreadable(title, err)
	}
	defer rows.Close()
	s := DiarySection{Title: title}
	for rows.Next() {
		var ts, amt, cost int64
		var est int
		var kind, ch, origin string
		if err := rows.Scan(&ts, &kind, &ch, &amt, &cost, &est, &origin); err != nil {
			return unreadable(title, err)
		}
		who := "lnops"
		if origin == OriginOwner {
			who = "オーナー"
		}
		label := liquidityJA(kind)
		approx := ""
		if est == 1 {
			approx = "見込み "
		}
		l := fmt.Sprintf("- %s %s（%s）: %s sat、費用 %s%s sat", in.stamp(ts), label, who, fmtSat(amt), approx, fmtSat(cost))
		if n := chanName(names, ch); n != "" {
			l += "、" + n
		}
		s.Lines = append(s.Lines, l)
	}
	if err := rows.Err(); err != nil {
		return unreadable(title, err)
	}
	s.Lines = capLines(s.Lines)
	return s
}

func actionJA(t string) string {
	if t == ActionFeePolicyUpdate {
		return "手数料の表の変更"
	}
	return ActionLabelJA(t)
}

func verdictJA(v string) string {
	switch v {
	case "executed":
		return "✅ 実行"
	case "dry_run":
		return "🧪 dry-run（記録だけ。実行していない）"
	case "pending_approval":
		return "⏳ オーナーの承認待ち"
	case "rejected":
		return "🚫 ガードレールが却下"
	case "human_rejected":
		return "🚫 オーナーが却下"
	case "skipped":
		return "見送り"
	case "error":
		return "⚠ 失敗"
	}
	return MDEscape(v)
}

// RunProposals returns the proposals of one run, processed or not.
func (q *Queue) RunProposals(runID string) []Proposal { return q.runProposals(runID) }

// RefreshProposals updates the proposals of the run in facts that were
// collected earlier (the agent submitted something after ops_end_run).
func RefreshProposals(in DiaryFactsInput, facts []DiarySection) []DiarySection {
	_, names := in.channels()
	n := in.proposalSection(names)
	for i := range facts {
		if facts[i].Title == n.Title {
			facts[i] = n
		}
	}
	return facts
}

// runProposals returns the proposals of one run, processed or not.
func (q *Queue) runProposals(runID string) []Proposal {
	var out []Proposal
	for _, dir := range []string{q.ProposalDir, filepath.Join(q.ProposalDir, "done")} {
		ents, _ := os.ReadDir(dir)
		_, start, _ := ParseRunID(runID)
		d1, d2 := start.Format("20060102-"), start.Add(OpenRunMaxAge).Format("20060102-")
		for _, e := range ents {
			if e.IsDir() || filepath.Ext(e.Name()) != ".json" ||
				(!strings.HasPrefix(e.Name(), d1) && !strings.HasPrefix(e.Name(), d2)) {
				continue
			}
			var p Proposal
			if ReadJSON(filepath.Join(dir, e.Name()), &p) == nil && p.RunID == runID {
				out = append(out, p)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// lastVerdict returns the newest ledger verdict of a proposal ("" if none).
func (s *Store) lastVerdict(id string) string {
	var v string
	_ = s.DB.QueryRow(`SELECT verdict FROM ledger WHERE proposal_id=? ORDER BY id DESC LIMIT 1`, id).Scan(&v)
	return v
}

func (in DiaryFactsInput) proposalSection(names map[string]string) DiarySection {
	s := DiarySection{Title: "この実行で出した提案"}
	for _, p := range in.Queue.runProposals(in.RunID) {
		st := "受付済み（15分以内に判定）"
		if p.Decision == DecisionSkip {
			st = "見送り"
		} else if v := in.Store.lastVerdict(p.ID); v != "" {
			st = verdictJA(v)
		}
		l := "- " + actionJA(p.Type)
		if p.Challenge {
			l = "- 🧪 挑戦枠: " + actionJA(p.Type)
		}
		if n := chanName(names, p.Target.ChanID); n != "" {
			l += " " + n
		}
		s.Lines = append(s.Lines, l+": "+st)
		if p.Prediction != nil {
			s.Lines = append(s.Lines, "  - 予測: "+MDEscape(PredictionJA(p.Prediction)))
		}
		if p.PredictionIfNothing != nil {
			s.Lines = append(s.Lines, "  - 何もしない場合の予測: "+MDEscape(PredictionJA(p.PredictionIfNothing)))
		}
		if IsChallengeSkip(p) {
			for _, a := range p.Alternatives {
				s.Lines = append(s.Lines, "  - 検討した案: "+MDEscape(truncRunes(a, 200)))
			}
			s.Lines = append(s.Lines, "  - 見送った理由: "+MDEscape(truncRunes(p.Rationale, 400)))
		}
		s.Lines = append(s.Lines, "  - ID: `"+p.ID+"`")
	}
	if len(s.Lines) == 0 {
		s.Lines = []string{"- なし"}
	}
	return s
}

// decisionSection: what became of earlier proposals during the period.
// charge-lnd's own fee changes (fpr-…) show as the channels' fees instead.
func (in DiaryFactsInput) decisionSection(names map[string]string) DiarySection {
	const title = "提案の結果（期間中に決まったもの）"
	led, err := in.Store.Ledger(in.Since.Unix()+1, 500)
	if err != nil {
		return unreadable(title, err)
	}
	mine := map[string]bool{}
	for _, p := range in.Queue.runProposals(in.RunID) {
		mine[p.ID] = true
	}
	s := DiarySection{Title: title}
	for _, e := range led { // newest first: the first row of an id is its state
		if mine[e.ProposalID] || strings.HasPrefix(e.ProposalID, "fpr-") {
			continue
		}
		mine[e.ProposalID] = true
		if e.Verdict == "skipped" || e.Verdict == "pending_approval" {
			continue
		}
		l := fmt.Sprintf("- %s %s", in.stamp(e.TS), actionJA(e.Type))
		if n := chanName(names, e.ChanID); n != "" {
			l += " " + n
		}
		l += ": " + verdictJA(e.Verdict)
		if e.Reason != "" && e.Verdict != "executed" && e.Verdict != "dry_run" {
			l += "（" + MDEscape(truncRunes(e.Reason, 100)) + "）"
		}
		s.Lines = append(s.Lines, l)
	}
	s.Lines = capLines(s.Lines)
	var n int
	if err := in.Store.DB.QueryRow(`SELECT COUNT(*) FROM ledger WHERE verdict='pending_approval'
		AND id IN (SELECT MAX(id) FROM ledger GROUP BY proposal_id)`).Scan(&n); err == nil {
		s.Lines = append(s.Lines, fmt.Sprintf("- いま承認待ち: %d 件", n))
	}
	return s
}

func (in DiaryFactsInput) predictionSection(names map[string]string) DiarySection {
	const title = "予測"
	read := func(where string, args ...any) ([]PredictionRow, error) {
		rows, err := in.Store.DB.Query(`SELECT `+predictionCols+` FROM predictions WHERE `+where+` ORDER BY due_ts`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []PredictionRow
		for rows.Next() {
			r, err := scanPrediction(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	}
	graded, err := read(`graded_ts>? AND graded_ts<=?`, in.Since.Unix(), in.Now.Unix())
	if err != nil {
		return unreadable(title, err)
	}
	due, err := read(`status=? AND due_ts>? AND due_ts<=?`, PredOpen, in.Now.Unix(), in.Now.Unix()+3*86400)
	if err != nil {
		return unreadable(title, err)
	}
	s := DiarySection{Title: title}
	line := func(r PredictionRow) string {
		p := r.prediction()
		pre := ""
		if r.Challenge {
			pre = "🧪 挑戦枠（実行した場合） "
			if r.Kind == PredIfNothing {
				pre = "🧪 挑戦枠（何もしない場合） "
			}
		}
		return pre + chanName(names, r.ChanID) + " " + MDEscape(PredictionJA(&p))
	}
	for _, r := range graded {
		res := map[string]string{PredHit: "⭕ 的中", PredMiss: "❌ 外れ"}[r.Status]
		if res == "" {
			res = "採点なし（void）"
		}
		l := "- " + res + ": " + line(r)
		if r.Actual != nil {
			l += " → 実績 " + fmtVal(*r.Actual)
		}
		s.Lines = append(s.Lines, l)
	}
	for _, r := range due {
		s.Lines = append(s.Lines, "- 期日 "+in.stamp(r.DueTS)+": "+line(r))
	}
	s.Lines = capLines(s.Lines)
	if len(s.Lines) == 0 {
		s.Lines = []string{"- 採点されたもの、3日以内に期日が来るものはなし"}
	}
	return s
}

func (in DiaryFactsInput) budgetSection() DiarySection {
	const title = "予算"
	b, err := in.Store.Budget(in.Limits.FixedMarginSat)
	if err != nil {
		return unreadable(title, err)
	}
	return DiarySection{title, []string{
		fmt.Sprintf("- lnops の分: 残り %s / %s sat（30日）", fmtSat(b.RemainingSat), fmtSat(b.MonthBudgetSat)),
		fmt.Sprintf("- オーナーの手動の費用: %s sat（30日、予算の外）", fmtSat(b.OwnerSpent30dSat)),
		fmt.Sprintf("- 90日の収支: %s sat（収入 %s − 全費用 %s）", signedSat(b.Net90dSat), fmtSat(b.Income90dSat), fmtSat(b.Cost90dSat)),
	}}
}

func (in DiaryFactsInput) noticeSection(names map[string]string) DiarySection {
	s := DiarySection{Title: "アラートと連絡"}
	within := func(t time.Time) bool { return t.After(in.Since) && !t.After(in.Now) }
	type item struct {
		ts   time.Time
		line string
	}
	var items []item
	dir := filepath.Join(in.Queue.StateDir, "alerts")
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		var a Alert
		if ReadJSON(filepath.Join(dir, e.Name()), &a) != nil || !within(a.TS) {
			continue
		}
		l := fmt.Sprintf("- %s ⚠ %s: %s", in.stamp(a.TS.Unix()), MDEscape(a.Kind), MDEscape(truncRunes(a.Message, 160)))
		if n := chanName(names, a.ChanID); n != "" {
			l += "（" + n + "）"
		}
		items = append(items, item{a.TS, l})
	}
	dir = filepath.Join(in.Queue.StateDir, "flags")
	ents, _ = os.ReadDir(dir)
	for _, e := range ents {
		var f Flag
		if ReadJSON(filepath.Join(dir, e.Name()), &f) != nil || f.Source != "agent" || !within(f.TS) {
			continue
		}
		items = append(items, item{f.TS, fmt.Sprintf("- %s エージェントから連絡: %s", in.stamp(f.TS.Unix()), MDEscape(truncRunes(f.Subject, 100)))})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].ts.Before(items[j].ts) })
	for _, it := range items {
		s.Lines = append(s.Lines, it.line)
	}
	s.Lines = capLines(s.Lines)
	if len(s.Lines) == 0 {
		s.Lines = []string{"- なし"}
	}
	return s
}

// linkSection links kb files that exist. Paths are relative to
// state/diary/; the agent never has to guess them.
func (in DiaryFactsInput) linkSection() DiarySection {
	s := DiarySection{Title: "関連ファイル（サーバー内）"}
	if in.KB == nil {
		return s
	}
	add := func(label, rel string) {
		p, err := in.KB.Resolve(rel)
		if err != nil {
			return
		}
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			s.Lines = append(s.Lines, fmt.Sprintf("- [%s](../../kb/%s)", label, rel))
		}
	}
	if job, start, ok := ParseRunID(in.RunID); ok && job == JobWeekly {
		add("週次レポート", WeeklyReportPath(start))
	}
	if exps, err := in.Store.Experiments("running", "ended"); err == nil {
		for _, e := range exps {
			path := e.KBPath
			if path == "" {
				path = "experiments/" + e.ID + ".md"
			}
			add("実験 "+MDEscape(e.ID), path)
		}
	}
	if chans, err := in.Store.LatestChannels(); err == nil {
		seen := map[string]bool{}
		for _, c := range chans {
			if rel := PeerFileName(c.PeerPubkey); !seen[rel] {
				seen[rel] = true
				add("ピアメモ "+MDEscape(truncRunes(c.PeerAlias, 32)), rel)
			}
		}
	}
	s.Lines = capLines(s.Lines)
	return s
}

func liquidityJA(kind string) string {
	if l, ok := map[string]string{"rebalance": "循環リバランス", "loop_out": "Loop Out", "loop_in": "Loop In",
		"open": "開設", "close": "クローズ"}[kind]; ok {
		return l
	}
	return MDEscape(kind)
}

// ownerActions returns the owner's liquidity actions on a channel.
func (s *Store) ownerActions(chanID string, from, to int64) []LiquidityCost {
	rows, err := s.DB.Query(`SELECT ts, kind, amount_sat,
			CASE WHEN kind<>'rebalance' THEN '' WHEN chan_id=? THEN '（送り先）' ELSE '（送り元）' END
		FROM liquidity_costs WHERE origin=? AND ts>? AND ts<=?
			AND (chan_id=? OR (kind='rebalance' AND detail LIKE ?)) ORDER BY ts`,
		chanID, OriginOwner, from, to, chanID, "from="+chanID+" %")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []LiquidityCost
	for rows.Next() {
		var l LiquidityCost
		if rows.Scan(&l.TS, &l.Kind, &l.AmountSat, &l.Detail) == nil {
			out = append(out, l)
		}
	}
	return out
}

func daysAgoJA(d int) string {
	switch {
	case d < 0:
		return "記録なし"
	case d == 0:
		return "今日"
	}
	return fmt.Sprintf("%d日前", d)
}

var reasonsJA = []struct {
	re *regexp.Regexp
	ja string
}{
	{regexp.MustCompile(`^no forward in either direction for (\d+) days$`), "どちら向きにも $1 日フォワードがない"},
	{regexp.MustCompile(`^no forward on record \(channel age (\d+) days\)$`), "フォワードの記録がない（開設から $1 日）"},
	{regexp.MustCompile(`^one-way flow: outbound forwards only \(inbound forwards: none on record\)$`), "片方向：出ていくフォワードだけ（入ってくるフォワードは記録なし）"},
	{regexp.MustCompile(`^one-way flow: outbound forwards only \(inbound forwards: none for (\d+) days\)$`), "片方向：出ていくフォワードだけ（入ってくるのは $1 日なし）"},
	{regexp.MustCompile(`^one-way flow: inbound forwards only \(outbound forwards: none on record\)$`), "片方向：入ってくるフォワードだけ（出ていくフォワードは記録なし）"},
	{regexp.MustCompile(`^one-way flow: inbound forwards only \(outbound forwards: none for (\d+) days\)$`), "片方向：入ってくるフォワードだけ（出ていくのは $1 日なし）"},
	{regexp.MustCompile(`^local ratio ([\d.]+) outside 10-90% for (\d+) days$`), "自分側の割合 $1 が 10〜90% の外に $2 日"},
	{regexp.MustCompile(`^local ratio ([\d.]+) outside 20-80% for (\d+) days$`), "自分側の割合 $1 が 20〜80% の外に $2 日"},
	{regexp.MustCompile(`^peer uptime ([\d.]+)% \(7d\)$`), "相手の稼働率 $1%（7日）"},
	{regexp.MustCompile(`^(\d+) stuck pending HTLC\(s\)$`), "止まった HTLC が $1 件"},
	{regexp.MustCompile(`^pending HTLC expires in (\d+) blocks$`), "HTLC の期限まで $1 ブロック"},
	{regexp.MustCompile(`^peer disabled its policy while online$`), "相手がオンラインのままポリシーを無効にしている"},
	{regexp.MustCompile(`^our policy is disabled while peer is online$`), "相手はオンラインなのに、こちらのポリシーが無効"},
	{regexp.MustCompile(`^channel inactive for ([\d.]+) h$`), "チャネルが $1 時間非アクティブ"},
}

// ReasonJA translates a health reason ("watch: ...") for the owner. Unknown
// reasons are kept in English.
func ReasonJA(r string) string {
	_, text, ok := strings.Cut(r, ": ")
	if !ok {
		text = r
	}
	for _, t := range reasonsJA {
		if t.re.MatchString(text) {
			return t.re.ReplaceAllString(text, t.ja)
		}
	}
	return MDEscape(text)
}

// failedOutJA summarises failed forwards that tried to leave through a
// channel: a sign that the network routes through it, even without a
// success ("" if none).
func (s *Store) failedOutJA(chanID string, from, to int64) string {
	rows, err := s.DB.Query(`SELECT reason, COUNT(*), COALESCE(SUM(amount_sat),0) FROM failed_htlcs
		WHERE chan_out=? AND ts>? AND ts<=? AND mark='' GROUP BY reason ORDER BY COUNT(*) DESC`, chanID, from, to)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var parts []string
	total := 0
	for rows.Next() {
		var reason string
		var n int
		var sat int64
		if rows.Scan(&reason, &n, &sat) != nil {
			continue
		}
		total += n
		label := map[string]string{"DOWNSTREAM_FAIL": "相手の先で失敗", "INSUFFICIENT_BALANCE": "⚠ こちらの残高不足",
			"FEE_INSUFFICIENT": "手数料が足りない（変更前の値で送られた可能性）",
			"CHANNEL_DISABLED": "⚠ こちらが無効", "UNKNOWN_NEXT_PEER": "相手が切断中",
			"TEMPORARY_CHANNEL_FAILURE": "一時的に送れない", "NO_DETAIL": "理由の記録なし"}[reason]
		if label == "" {
			label = MDEscape(reason)
		}
		p := fmt.Sprintf("%s %d", label, n)
		if sat > 0 {
			p += "（" + fmtSat(sat) + " sat）"
		}
		parts = append(parts, p)
	}
	if total == 0 {
		return ""
	}
	return fmt.Sprintf("%d 件（%s）", total, strings.Join(parts, "、"))
}
