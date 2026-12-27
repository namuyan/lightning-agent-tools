package ops

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Fee policy (IMPL 17): the agent proposes a table of balance bands, the
// owner approves it, lnops renders a charge-lnd config from it and runs
// charge-lnd three times a day. The agent never writes the config itself.

// FeeRule is a fee for a band: a fixed fee_ppm (strategy "static", the
// default) or a fee between min_fee_ppm and max_fee_ppm that rises as our
// side empties (strategy "proportional", as in charge-lnd).
type FeeRule struct {
	Strategy  string `json:"strategy,omitempty"`
	FeePPM    *int64 `json:"fee_ppm,omitempty"`
	MinFeePPM *int64 `json:"min_fee_ppm,omitempty"`
	MaxFeePPM *int64 `json:"max_fee_ppm,omitempty"`
}

// FeeBand is one band: conditions on our side's ratio or balance. All
// given conditions must hold. Bands are checked top to bottom; the first
// match wins.
type FeeBand struct {
	Name               string   `json:"name"`
	MinRatio           *float64 `json:"min_ratio,omitempty"`
	MaxRatio           *float64 `json:"max_ratio,omitempty"`
	MinLocalBalanceSat *int64   `json:"min_local_balance_sat,omitempty"`
	MaxLocalBalanceSat *int64   `json:"max_local_balance_sat,omitempty"`
	FeeRule
}

// FeeOverride fixes the rule for one channel (checked before the bands).
type FeeOverride struct {
	ChanID string `json:"chan_id"`
	FeeRule
}

// FeePolicy is the table the owner approves.
type FeePolicy struct {
	Bands          []FeeBand     `json:"bands"`
	Default        FeeRule       `json:"default"`
	Overrides      []FeeOverride `json:"overrides,omitempty"`
	MinFeePPMDelta int64         `json:"min_fee_ppm_delta"`
}

// Fee policy limits (absolute).
const (
	FeePolicyMaxBands     = 8
	FeePolicyMinDeltaPPM  = 50
	FeePolicyMaxDeltaPPM  = 2000
	FeePolicyMaxOverrides = 20
)

var (
	bandNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	chanIDRe   = regexp.MustCompile(`^\d{6,20}$`)
)

// ParseFeePolicy decodes a policy strictly (unknown fields are errors).
func ParseFeePolicy(raw any) (FeePolicy, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return FeePolicy{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var p FeePolicy
	if err := dec.Decode(&p); err != nil {
		return FeePolicy{}, fmt.Errorf("policy: %v", err)
	}
	return p, nil
}

// SHA is a short hash of the canonical JSON of the policy.
func (p FeePolicy) SHA() string {
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

func (r FeeRule) validate(ve *ValidationError, where string, l Limits) {
	inRange := func(name string, v int64) {
		if v < l.FeeMinPPM || v > l.FeeMaxPPM {
			ve.add("%s: %s %d is outside the allowed range [%d, %d] ppm", where, name, v, l.FeeMinPPM, l.FeeMaxPPM)
		}
	}
	switch r.Strategy {
	case "", "static":
		if r.FeePPM == nil {
			ve.add("%s: fee_ppm is required (or use strategy \"proportional\" with min_fee_ppm and max_fee_ppm)", where)
		} else {
			inRange("fee_ppm", *r.FeePPM)
		}
		if r.MinFeePPM != nil || r.MaxFeePPM != nil {
			ve.add("%s: min_fee_ppm/max_fee_ppm are only for strategy \"proportional\"", where)
		}
	case "proportional":
		if r.MinFeePPM == nil || r.MaxFeePPM == nil {
			ve.add("%s: proportional needs min_fee_ppm and max_fee_ppm", where)
		} else {
			inRange("min_fee_ppm", *r.MinFeePPM)
			inRange("max_fee_ppm", *r.MaxFeePPM)
			if *r.MinFeePPM > *r.MaxFeePPM {
				ve.add("%s: min_fee_ppm %d is above max_fee_ppm %d", where, *r.MinFeePPM, *r.MaxFeePPM)
			}
		}
		if r.FeePPM != nil {
			ve.add("%s: fee_ppm is only for strategy \"static\"", where)
		}
	default:
		ve.add("%s: strategy must be \"static\" or \"proportional\" (got %q); others (disable, match_peer, cost, ...) are not allowed", where, r.Strategy)
	}
}

// Validate checks the absolute limits. open lists our open channels (nil
// skips the check of override channel ids).
func (p FeePolicy) Validate(l Limits, open map[string]bool) error {
	ve := &ValidationError{}
	if len(p.Bands) > FeePolicyMaxBands {
		ve.add("at most %d bands (got %d)", FeePolicyMaxBands, len(p.Bands))
	}
	seen := map[string]bool{}
	for i, b := range p.Bands {
		where := fmt.Sprintf("bands[%d]", i)
		if !bandNameRe.MatchString(b.Name) || b.Name == "default" || strings.HasPrefix(b.Name, "lnops") || strings.HasPrefix(b.Name, "override") {
			ve.add("%s: name must be 1-32 lowercase letters, digits or '-', not \"default\", \"lnops*\" or \"override*\" (got %q)", where, b.Name)
		} else if seen[b.Name] {
			ve.add("%s: duplicate name %q", where, b.Name)
		}
		seen[b.Name] = true
		if b.MinRatio == nil && b.MaxRatio == nil && b.MinLocalBalanceSat == nil && b.MaxLocalBalanceSat == nil {
			ve.add("%s: a band needs at least one condition (min_ratio, max_ratio, min_local_balance_sat, max_local_balance_sat)", where)
		}
		for _, r := range []*float64{b.MinRatio, b.MaxRatio} {
			if r != nil && (*r < 0 || *r > 1) {
				ve.add("%s: ratios are 0 to 1 (write 0.2, not 20)", where)
			}
		}
		if b.MinRatio != nil && b.MaxRatio != nil && *b.MinRatio >= *b.MaxRatio {
			ve.add("%s: min_ratio must be below max_ratio", where)
		}
		for _, v := range []*int64{b.MinLocalBalanceSat, b.MaxLocalBalanceSat} {
			if v != nil && *v < 0 {
				ve.add("%s: balances must be >= 0", where)
			}
		}
		if b.MinLocalBalanceSat != nil && b.MaxLocalBalanceSat != nil && *b.MinLocalBalanceSat >= *b.MaxLocalBalanceSat {
			ve.add("%s: min_local_balance_sat must be below max_local_balance_sat", where)
		}
		b.FeeRule.validate(ve, where, l)
	}
	p.Default.validate(ve, "default", l)
	if len(p.Overrides) > FeePolicyMaxOverrides {
		ve.add("at most %d overrides", FeePolicyMaxOverrides)
	}
	seenChan := map[string]bool{}
	for i, o := range p.Overrides {
		where := fmt.Sprintf("overrides[%d]", i)
		if !chanIDRe.MatchString(o.ChanID) {
			ve.add("%s: chan_id must be a decimal channel id", where)
		} else if open != nil && !open[o.ChanID] {
			ve.add("%s: channel %s is not one of our open channels", where, o.ChanID)
		}
		if seenChan[o.ChanID] {
			ve.add("%s: duplicate chan_id", where)
		}
		seenChan[o.ChanID] = true
		o.FeeRule.validate(ve, where, l)
	}
	if p.MinFeePPMDelta < FeePolicyMinDeltaPPM || p.MinFeePPMDelta > FeePolicyMaxDeltaPPM {
		ve.add("min_fee_ppm_delta must be %d to %d (smaller changes are skipped to save gossip)", FeePolicyMinDeltaPPM, FeePolicyMaxDeltaPPM)
	}
	return ve.orNil()
}

// FeeChannel is what the simulation needs about one channel.
type FeeChannel struct {
	ChanID      string `json:"chan_id"`
	CapacitySat int64  `json:"capacity_sat"`
	LocalSat    int64  `json:"local_sat"`
	RemoteSat   int64  `json:"remote_sat"`
	FeePPM      int64  `json:"fee_ppm"`
	Disabled    bool   `json:"disabled,omitempty"`    // our policy is disabled in the graph
	Ignore      bool   `json:"ignore,omitempty"`      // charge-lnd must not touch it
	IgnoreNote  string `json:"ignore_note,omitempty"` // why (A/B group A, fee_ppm experiment)
}

// FeeSim is the simulated result for one channel.
type FeeSim struct {
	ChanID     string  `json:"chan_id"`
	Band       string  `json:"band"`
	LocalRatio float64 `json:"local_ratio"`
	FeeNow     int64   `json:"fee_now"`
	FeeNew     int64   `json:"fee_new"`
	Change     bool    `json:"change"`
	Note       string  `json:"note,omitempty"`
}

func (r FeeRule) fee(ratio float64) int64 {
	if r.Strategy == "proportional" && r.MinFeePPM != nil && r.MaxFeePPM != nil {
		// charge-lnd: int(min + (1 - ratio) * (max - min)), clamped at 0.
		v := int64(float64(*r.MinFeePPM) + (1.0-ratio)*float64(*r.MaxFeePPM-*r.MinFeePPM))
		if v < 0 {
			v = 0
		}
		return v
	}
	if r.FeePPM != nil {
		return *r.FeePPM
	}
	return 0
}

func (b FeeBand) match(ratio float64, local int64) bool {
	if b.MaxRatio != nil && !(*b.MaxRatio >= ratio) {
		return false
	}
	if b.MinRatio != nil && !(*b.MinRatio <= ratio) {
		return false
	}
	if b.MaxLocalBalanceSat != nil && !(*b.MaxLocalBalanceSat >= local) {
		return false
	}
	if b.MinLocalBalanceSat != nil && !(*b.MinLocalBalanceSat <= local) {
		return false
	}
	return true
}

// Simulate applies the policy to the channels as charge-lnd would.
func (p FeePolicy) Simulate(chs []FeeChannel) []FeeSim {
	over := map[string]FeeRule{}
	for _, o := range p.Overrides {
		over[o.ChanID] = o.FeeRule
	}
	out := make([]FeeSim, 0, len(chs))
	for _, c := range chs {
		s := FeeSim{ChanID: c.ChanID, FeeNow: c.FeePPM, FeeNew: c.FeePPM}
		tot := c.LocalSat + c.RemoteSat
		if tot > 0 {
			s.LocalRatio = math.Round(float64(c.LocalSat)/float64(tot)*1000) / 1000
		}
		if c.Ignore {
			s.Band, s.Note = "ignore", c.IgnoreNote
			if s.Note == "" {
				s.Note = "A/B control group"
			}
			out = append(out, s)
			continue
		}
		var rule FeeRule
		if r, ok := over[c.ChanID]; ok {
			rule, s.Band = r, "override-"+c.ChanID
		} else {
			rule, s.Band = p.Default, "default"
			for _, b := range p.Bands {
				if b.match(s.LocalRatio, c.LocalSat) {
					rule, s.Band = b.FeeRule, b.Name
					break
				}
			}
		}
		nf := rule.fee(s.LocalRatio)
		d := nf - c.FeePPM
		if d < 0 {
			d = -d
		}
		switch {
		case nf == c.FeePPM:
		case d < p.MinFeePPMDelta:
			s.Note = fmt.Sprintf("%d ppm is below min_fee_ppm_delta", d)
		default:
			s.FeeNew, s.Change = nf, true
		}
		if !s.Change && nf != c.FeePPM {
			s.FeeNew = c.FeePPM
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ChanID < out[j].ChanID })
	return out
}

// HiddenBand is a protecting band (high fee when our side is nearly empty)
// that an override keeps from working on its channel.
type HiddenBand struct {
	ChanID   string
	Band     string
	MaxRatio float64
	BandFee  int64
	Fee      int64 // what the override gives there
}

// Text is the warning for the agent.
func (h HiddenBand) Text() string {
	return fmt.Sprintf("the override of channel %s comes before band %q: at local ratio %g it gives %d ppm instead of %d ppm, so the channel is less protected when it runs empty",
		h.ChanID, h.Band, h.MaxRatio, h.Fee, h.BandFee)
}

// TextJA is the warning for the owner.
func (h HiddenBand) TextJA() string {
	return fmt.Sprintf("⚠ …%s の専用の設定が %s 帯より先に効くので、自分側 %.0f%% のとき %d ppm になります（帯のままなら %d ppm）。枯渇を防ぐ力が弱まります。",
		short(h.ChanID), h.Band, h.MaxRatio*100, h.Fee, h.BandFee)
}

// HiddenBands lists the protecting bands that new or changed overrides (as
// compared with cur) hide.
func (p FeePolicy) HiddenBands(cur FeePolicy) []HiddenBand {
	key := func(r FeeRule) string { b, _ := json.Marshal(r); return string(b) }
	old := map[string]string{}
	for _, o := range cur.Overrides {
		old[o.ChanID] = key(o.FeeRule)
	}
	var out []HiddenBand
	for _, o := range p.Overrides {
		if old[o.ChanID] == key(o.FeeRule) {
			continue
		}
		for _, b := range p.Bands {
			if b.MaxRatio == nil || *b.MaxRatio > 0.2 || b.MinRatio != nil {
				continue
			}
			if bf, of := b.FeeRule.fee(*b.MaxRatio), o.FeeRule.fee(*b.MaxRatio); of < bf {
				out = append(out, HiddenBand{o.ChanID, b.Name, *b.MaxRatio, bf, of})
			}
		}
	}
	return out
}

func writeRule(b *strings.Builder, r FeeRule, delta int64) {
	if r.Strategy == "proportional" {
		fmt.Fprintf(b, "strategy = proportional\nmin_fee_ppm = %d\nmax_fee_ppm = %d\n", *r.MinFeePPM, *r.MaxFeePPM)
	} else {
		fmt.Fprintf(b, "strategy = static\nfee_ppm = %d\n", *r.FeePPM)
	}
	// Base fee is always 0; inbound fees and HTLC limits are left as they are.
	fmt.Fprintf(b, "base_fee_msat = 0\nmin_fee_ppm_delta = %d\n", delta)
}

// RenderChargeConfig renders the charge-lnd config. The policy must have
// passed Validate. ignore lists channels charge-lnd must not touch.
func (p FeePolicy) RenderChargeConfig(ignore []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Generated by lnops from the approved fee policy %s. Do not edit:\n# it is rewritten before every run.\n\n", p.SHA())
	if len(ignore) > 0 {
		ids := append([]string(nil), ignore...)
		sort.Strings(ids)
		fmt.Fprintf(&b, "[lnops-ignore]\nchan.id = %s\nstrategy = ignore\n\n", strings.Join(ids, ", "))
	}
	for _, o := range p.Overrides {
		fmt.Fprintf(&b, "[override-%s]\nchan.id = %s\n", o.ChanID, o.ChanID)
		writeRule(&b, o.FeeRule, p.MinFeePPMDelta)
		b.WriteString("\n")
	}
	for _, band := range p.Bands {
		fmt.Fprintf(&b, "[%s]\n", band.Name)
		if band.MinRatio != nil {
			fmt.Fprintf(&b, "chan.min_ratio = %g\n", *band.MinRatio)
		}
		if band.MaxRatio != nil {
			fmt.Fprintf(&b, "chan.max_ratio = %g\n", *band.MaxRatio)
		}
		if band.MinLocalBalanceSat != nil {
			fmt.Fprintf(&b, "chan.min_local_balance = %d\n", *band.MinLocalBalanceSat)
		}
		if band.MaxLocalBalanceSat != nil {
			fmt.Fprintf(&b, "chan.max_local_balance = %d\n", *band.MaxLocalBalanceSat)
		}
		writeRule(&b, band.FeeRule, p.MinFeePPMDelta)
		b.WriteString("\n")
	}
	b.WriteString("[default]\n")
	writeRule(&b, p.Default, p.MinFeePPMDelta)
	return b.String()
}

// FeePolicyRisk applies the guide limits to a policy change: the largest
// simulated fee change on today's balances (vs fee_step_max_pct) and the
// time since the last policy change (vs min_change_interval_hours).
func FeePolicyRisk(sims []FeeSim, lastChange, now time.Time, l Limits) Risk {
	r := Risk{Level: RiskGreen}
	if !lastChange.IsZero() && l.MinChangeHours > 0 {
		since := now.Sub(lastChange)
		if since < time.Duration(l.MinChangeHours)*time.Hour {
			h := math.Max(since.Hours(), 0.1)
			r.add(float64(l.MinChangeHours)/h,
				fmt.Sprintf("fee policy changed %.1f h ago; minimum interval is %d h", since.Hours(), l.MinChangeHours),
				fmt.Sprintf("前回の表の変更から %.1f 時間（目安 %d 時間）", since.Hours(), l.MinChangeHours))
		}
	}
	var worst *FeeSim
	worstStep := 0.0
	for i, s := range sims {
		if !s.Change {
			continue
		}
		var step float64
		if s.FeeNow > 0 {
			step = math.Abs(float64(s.FeeNew-s.FeeNow)) / float64(s.FeeNow) * 100
		} else if l.FeeStepFromZeroPPM > 0 {
			step = float64(s.FeeNew) / float64(l.FeeStepFromZeroPPM) * float64(l.FeeStepMaxPct)
		}
		if worst == nil || step > worstStep {
			worst, worstStep = &sims[i], step
		}
	}
	if worst != nil && l.FeeStepMaxPct > 0 {
		r.add(worstStep/float64(l.FeeStepMaxPct),
			fmt.Sprintf("fee step %.1f%% exceeds %d%% (chan %s, %d -> %d ppm)", worstStep, l.FeeStepMaxPct, worst.ChanID, worst.FeeNow, worst.FeeNew),
			fmt.Sprintf("変化幅 %.0f%%（目安 %d%%、…%s %d → %d ppm）", worstStep, l.FeeStepMaxPct, short(worst.ChanID), worst.FeeNow, worst.FeeNew))
	}
	return r
}

func short(chanID string) string {
	if len(chanID) > 4 {
		return chanID[len(chanID)-4:]
	}
	return chanID
}

func ruleJA(r FeeRule) string {
	if r.Strategy == "proportional" && r.MinFeePPM != nil && r.MaxFeePPM != nil {
		return fmt.Sprintf("%d〜%d ppm（残高に比例）", *r.MinFeePPM, *r.MaxFeePPM)
	}
	if r.FeePPM != nil {
		return fmt.Sprintf("%d ppm", *r.FeePPM)
	}
	return "?"
}

func bandCondJA(b FeeBand) string {
	var c []string
	if b.MinRatio != nil {
		c = append(c, fmt.Sprintf("比率 %g 以上", *b.MinRatio))
	}
	if b.MaxRatio != nil {
		c = append(c, fmt.Sprintf("比率 %g 以下", *b.MaxRatio))
	}
	if b.MinLocalBalanceSat != nil {
		c = append(c, fmt.Sprintf("自分側 %d sat 以上", *b.MinLocalBalanceSat))
	}
	if b.MaxLocalBalanceSat != nil {
		c = append(c, fmt.Sprintf("自分側 %d sat 以下", *b.MaxLocalBalanceSat))
	}
	return strings.Join(c, "、")
}

// TableJA lists the policy in Japanese, one line per band.
func (p FeePolicy) TableJA() []string {
	var out []string
	for _, o := range p.Overrides {
		out = append(out, fmt.Sprintf("・固定 …%s: %s", short(o.ChanID), ruleJA(o.FeeRule)))
	}
	for _, b := range p.Bands {
		out = append(out, fmt.Sprintf("・%s（%s）: %s", b.Name, bandCondJA(b), ruleJA(b.FeeRule)))
	}
	out = append(out, "・default（それ以外）: "+ruleJA(p.Default))
	out = append(out, fmt.Sprintf("・%d ppm 未満の変化は更新しない", p.MinFeePPMDelta))
	return out
}

// SimLinesJA lists the simulated fees in Japanese.
func SimLinesJA(sims []FeeSim) []string {
	var out []string
	for _, s := range sims {
		line := fmt.Sprintf("・…%s（比率 %.2f、%s）: %d", short(s.ChanID), s.LocalRatio, s.Band, s.FeeNow)
		if s.Change {
			line += fmt.Sprintf(" → %d ppm", s.FeeNew)
		} else {
			line += " ppm（変更なし）"
		}
		out = append(out, line)
	}
	return out
}

// FeePolicyStatePath is the agent-readable copy of the approved policy.
func FeePolicyStatePath(stateDir string) string {
	return stateDir + "/feepolicy/policy.json"
}

// FeePolicyLastRunPath is the summary of the last charge-lnd run.
func FeePolicyLastRunPath(stateDir string) string {
	return stateDir + "/feepolicy/last_run.json"
}

// FeePolicyRecord is the approved policy as stored by the executor.
type FeePolicyRecord struct {
	Policy     FeePolicy `json:"policy"`
	SHA        string    `json:"sha"`
	ProposalID string    `json:"proposal_id"`
	ApprovedAt time.Time `json:"approved_at"`
	// Source is "human" when the owner wrote the table (execute fee-policy
	// propose); empty for a table the agent proposed. The fee changes of
	// an owner's table void the agent's predictions on those channels.
	Source string `json:"source,omitempty"`
}

// LoadFeePolicy reads a stored policy; ok is false when there is none.
func LoadFeePolicy(path string) (FeePolicyRecord, bool, error) {
	var r FeePolicyRecord
	if path == "" {
		return r, false, nil
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return r, false, nil
	}
	if err := ReadJSON(path, &r); err != nil {
		return r, false, err
	}
	return r, true, nil
}

// FeePolicyRun is the summary of one charge-lnd run (state/feepolicy/last_run.json).
type FeePolicyRun struct {
	At      time.Time `json:"at"`
	DryRun  bool      `json:"dry_run"`
	Skipped string    `json:"skipped,omitempty"`
	SHA     string    `json:"sha,omitempty"`
	Changes []FeeSim  `json:"changes"`
	Error   string    `json:"error,omitempty"`
}

// FeePolicyConflict explains why a proposal cannot work while a fee policy
// is active, or returns "". charge-lnd rewrites the outbound fee of every
// channel it is not told to ignore three times a day, so a single fee_update
// would be undone within hours (and its prediction graded on the undone
// state). Outbound fees go through the table instead: an override for the
// channel. fee_ppm experiments are refused for the same reason.
func FeePolicyConflict(p Proposal) string {
	if p.Decision == DecisionSkip {
		return ""
	}
	switch {
	case p.Type == ActionFeeUpdate:
		return "a fee policy is active: charge-lnd sets outbound fees and would undo a single fee_update within hours; propose a fee_policy_update with an override for this channel instead"
	case p.Type == ActionExperimentStart:
		if v, _ := p.Action["variable"].(string); v == "fee_ppm" {
			return "a fee policy is active: charge-lnd sets outbound fees, so a fee_ppm experiment would be undone within hours; use inbound_fee_ppm or max_htlc_msat, or test fees with a fee_policy_update override"
		}
	}
	return ""
}
