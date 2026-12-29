package ops

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
)

// Circular rebalances (IMPL 18). The server quotes and pays, the agent only
// decides whether to refill and how much, the owner approves.

const (
	// RebalanceKeepRatio: after a rebalance the source must keep at least
	// this share on our side, and the target must not exceed it. Absolute.
	RebalanceKeepRatio = 0.5
	// rebalanceMinCapPPM keeps a very cheap quote from giving a ceiling so
	// tight that a base fee breaks it.
	rebalanceMinCapPPM = 100
	// noOutflowRatio is the guide ratio shown when the target channel had no
	// outflow at all (always red).
	noOutflowRatio = 99
)

// RebalanceQuoter returns the fee (ppm) of the cheapest known circular route
// of amtSat out through from and back in through to. ok is false when there
// is no route.
type RebalanceQuoter func(from, to ChannelMetrics, amtSat int64) (ppm int64, ok bool)

// RebalanceMaxPPM is the absolute ceiling: the most a rebalance into a
// channel that sells at targetFeePPM may cost.
func (l Limits) RebalanceMaxPPM(targetFeePPM int64) int64 {
	return int64(math.Floor(float64(targetFeePPM) * l.RebalanceFeeFactor))
}

// RebalanceCapPPM is the fee ceiling a candidate carries: the quote times
// RebalanceQuoteFactor, but never above the absolute ceiling.
func (l Limits) RebalanceCapPPM(targetFeePPM, quotePPM int64) int64 {
	c := int64(math.Ceil(float64(quotePPM) * l.RebalanceQuoteFactor))
	if c < rebalanceMinCapPPM {
		c = rebalanceMinCapPPM
	}
	return min64(c, l.RebalanceMaxPPM(targetFeePPM))
}

// RebalanceFigures are the numbers behind the risk level of a rebalance.
type RebalanceFigures struct {
	AmountSat int64
	MaxPPM    int64
	QuotePPM  int64
	Quoted    bool // false: QuotePPM is the ceiling, for lack of a quote

	SourceFeePPM int64
	TargetFeePPM int64

	SourceLocalSat, SourceCapacitySat int64
	TargetLocalSat, TargetCapacitySat int64
	SourceAlias, TargetAlias          string

	Outflow30dSat int64 // out through the target channel
	Record        RebalanceRecord
	Probes        ProbeSummary // shown only
}

// CostRate is (expected cost + what the source channel would have sold the
// same sat for) ÷ what the target channel sells them for. Above 1 the
// rebalance loses money even if everything is sold.
func (f RebalanceFigures) CostRate() float64 {
	if f.TargetFeePPM <= 0 {
		return noOutflowRatio
	}
	return float64(f.QuotePPM+f.SourceFeePPM) / float64(f.TargetFeePPM)
}

// StockDays is how long the target's balance after the refill lasts at the
// average outflow of the last 30 days. ok is false without any outflow.
func (f RebalanceFigures) StockDays() (float64, bool) {
	if f.Outflow30dSat <= 0 {
		return 0, false
	}
	return float64(f.TargetLocalSat+f.AmountSat) / (float64(f.Outflow30dSat) / 30), true
}

func pct(a, b int64) int64 {
	if b <= 0 {
		return 0
	}
	return int64(math.Round(float64(a) * 100 / float64(b)))
}

// CleanAlias makes a node alias (text chosen by its owner) safe to show:
// one line, no control characters, at most 32 characters.
func CleanAlias(alias, def string) string {
	return aliasOr(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) || isBidi(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(alias, "")), def)
}

func aliasOr(alias, def string) string {
	alias = strings.Join(strings.Fields(alias), " ")
	if alias == "" {
		return def
	}
	if r := []rune(alias); len(r) > 32 {
		alias = string(r[:32])
	}
	return alias
}

// RebalanceRisk checks the two guide limits: is it worth the cost (cost
// rate), and will it be sold (stock days).
func RebalanceRisk(f RebalanceFigures, l Limits) Risk {
	r := Risk{Level: RiskGreen}
	if g := float64(l.RebalanceCostGuidePct) / 100; g > 0 {
		c := f.CostRate()
		r.add(c/g,
			fmt.Sprintf("cost rate %.0f%% (quote %d ppm + source fee %d ppm vs target fee %d ppm); guide %d%%",
				c*100, f.QuotePPM, f.SourceFeePPM, f.TargetFeePPM, l.RebalanceCostGuidePct),
			fmt.Sprintf("原価率 %.0f%%（目安 %d%%）", c*100, l.RebalanceCostGuidePct))
	}
	days, sells := f.StockDays()
	if g := float64(l.RebalanceStockGuideDays); g > 0 {
		if sells {
			r.add(days/g,
				fmt.Sprintf("stock lasts %.0f days at the 30 d outflow; guide %d days", days, l.RebalanceStockGuideDays),
				fmt.Sprintf("在庫 %.0f 日分（目安 %d 日）", days, l.RebalanceStockGuideDays))
		} else {
			r.add(noOutflowRatio, "no outflow through the target channel in 30 days", "送り先は30日間の流出なし")
		}
	}

	src, dst := aliasOr(f.SourceAlias, "送り元"), aliasOr(f.TargetAlias, "送り先")
	r.Notes = append(r.Notes,
		fmt.Sprintf("送り元 %s: 自分側 %d%% → %d%%", src, pct(f.SourceLocalSat, f.SourceCapacitySat),
			pct(f.SourceLocalSat-f.AmountSat, f.SourceCapacitySat)),
		fmt.Sprintf("送り先 %s: 自分側 %d%% → %d%%", dst, pct(f.TargetLocalSat, f.TargetCapacitySat),
			pct(f.TargetLocalSat+f.AmountSat, f.TargetCapacitySat)))
	if f.Quoted {
		r.Notes = append(r.Notes, fmt.Sprintf("費用の見積もり: %d ppm（約 %d sat）、上限 %d ppm（%d sat）",
			f.QuotePPM, f.AmountSat*f.QuotePPM/1_000_000, f.MaxPPM, f.AmountSat*f.MaxPPM/1_000_000))
	} else {
		r.Notes = append(r.Notes, fmt.Sprintf("費用の見積もり: 取れず（上限 %d ppm ＝ %d sat で計算）",
			f.MaxPPM, f.AmountSat*f.MaxPPM/1_000_000))
	}
	r.Notes = append(r.Notes, fmt.Sprintf("原価率: %.0f%%（見積もり＋送り元の売値 %d ppm、送り先の売値 %d ppm）",
		f.CostRate()*100, f.SourceFeePPM, f.TargetFeePPM))
	if sells {
		r.Notes = append(r.Notes, fmt.Sprintf("在庫日数: 補充後 %.0f 日分（直近30日の流出 %d sat）", days, f.Outflow30dSat))
	} else {
		r.Notes = append(r.Notes, "在庫日数: 直近30日の流出なし")
	}
	r.Notes = append(r.Notes, f.Record.LineJA())
	if s := f.Probes.LineJA(); s != "" {
		r.Notes = append(r.Notes, s)
	}
	return r
}

// ---------------------------------------------------------------- records

// RebalancePart is one settled part of a circular payment.
type RebalancePart struct {
	Ref       string
	TS        int64
	From, To  string
	AmountSat int64
	CostSat   int64
}

// RecordRebalance stores the actual cost of a settled part and returns whose
// cost it is (the first record wins, see UpsertLiquidityCost).
func (s *Store) RecordRebalance(p RebalancePart, origin string) (string, error) {
	return s.UpsertLiquidityCost(LiquidityCost{
		Ref: p.Ref, TS: p.TS, Kind: ActionRebalance, ChanID: p.To, AmountSat: p.AmountSat, CostSat: p.CostSat,
		Detail: fmt.Sprintf("from=%s to=%s", p.From, p.To), Origin: origin,
	})
}

const inflightPrefix = "rebalance-inflight:"

// ReserveRebalance books the worst-case cost of a payment before it is sent,
// so that it counts against the budget even if this process dies or the
// payment stays in flight. ReleaseRebalance removes it once the result is
// known (the actual cost is then in RecordRebalance rows).
func (s *Store) ReserveRebalance(hash, toChan string, amountSat, maxCostSat, ts int64, origin string) error {
	_, err := s.UpsertLiquidityCost(LiquidityCost{Ref: inflightPrefix + hash, TS: ts, Kind: ActionRebalance,
		ChanID: toChan, AmountSat: amountSat, CostSat: maxCostSat, Estimated: true, Detail: "in flight (worst case)",
		Origin: origin})
	return err
}

// ReleaseRebalance removes a reservation.
func (s *Store) ReleaseRebalance(hash string) error {
	_, err := s.DB.Exec(`DELETE FROM liquidity_costs WHERE ref=?`, inflightPrefix+hash)
	return err
}

// InflightRebalance is a payment whose result lnops has not seen yet.
type InflightRebalance struct {
	Hash   string
	TS     int64
	Origin string
}

// InflightRebalances lists the open reservations.
func (s *Store) InflightRebalances() ([]InflightRebalance, error) {
	rows, err := s.DB.Query(`SELECT ref, ts, origin FROM liquidity_costs WHERE substr(ref, 1, ?) = ?`,
		len(inflightPrefix), inflightPrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InflightRebalance
	for rows.Next() {
		var r InflightRebalance
		if err := rows.Scan(&r.Hash, &r.TS, &r.Origin); err != nil {
			return nil, err
		}
		r.Hash = strings.TrimPrefix(r.Hash, inflightPrefix)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RebalanceRecord is the history of rebalances into one channel (90 days,
// the agent's and the owner's).
type RebalanceRecord struct {
	Payments int64 `json:"payments"` // settled parts
	Failed   int64 `json:"failed"`   // proposals of lnops that did not go through
	CostSat  int64 `json:"cost_sat"`
	// FeeSat is what forwards out of the channel earned within 30 days
	// after any of those rebalances.
	FeeSat int64 `json:"fee_earned_after_sat"`
}

// RecoveryRate is fees earned after ÷ cost. ok is false without any cost.
func (r RebalanceRecord) RecoveryRate() (float64, bool) {
	if r.CostSat <= 0 {
		return 0, false
	}
	return float64(r.FeeSat) / float64(r.CostSat), true
}

// LineJA is the one-line Japanese summary for Telegram.
func (r RebalanceRecord) LineJA() string {
	if r.Payments == 0 && r.Failed == 0 {
		return "過去90日の補充: なし"
	}
	s := fmt.Sprintf("過去90日の補充: 成功 %d、失敗 %d", r.Payments, r.Failed)
	if v, ok := r.RecoveryRate(); ok {
		s += fmt.Sprintf("、回収率 %.1f（得た手数料 %d ÷ 費用 %d sat）", v, r.FeeSat, r.CostSat)
	}
	return s
}

// RebalanceRecord reads the history of rebalances into chanID.
func (s *Store) RebalanceRecord(chanID string, now time.Time) (RebalanceRecord, error) {
	var r RebalanceRecord
	since := now.Add(-90 * 24 * time.Hour).Unix()
	if err := s.DB.QueryRow(`SELECT COUNT(*), COALESCE(SUM(cost_sat),0) FROM liquidity_costs
		WHERE kind='rebalance' AND chan_id=? AND estimated=0 AND ts>=?`, chanID, since).
		Scan(&r.Payments, &r.CostSat); err != nil {
		return r, err
	}
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM ledger WHERE type='rebalance' AND verdict='error'
		AND chan_id=? AND ts>=?`, chanID, since).Scan(&r.Failed); err != nil {
		return r, err
	}
	err := s.DB.QueryRow(`SELECT COALESCE(SUM(f.fee_msat),0)/1000 FROM forwards f WHERE f.chan_out=? AND f.ts>=?
		AND EXISTS (SELECT 1 FROM liquidity_costs c WHERE c.kind='rebalance' AND c.chan_id=f.chan_out
			AND c.estimated=0 AND c.ts>=? AND f.ts>=c.ts AND f.ts<c.ts+30*86400)`, chanID, since, since).Scan(&r.FeeSat)
	return r, err
}
