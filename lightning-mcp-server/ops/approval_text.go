package ops

import (
	"fmt"
	"sort"
	"strings"
)

// ActionLabelJA returns a Japanese label for an action type.
func ActionLabelJA(t string) string {
	switch t {
	case ActionFeeUpdate:
		return "手数料の変更"
	case ActionInboundFeeUpdate:
		return "インバウンド手数料の変更"
	case ActionMaxHTLCUpdate:
		return "max_htlc の変更"
	case ActionRebalance:
		return "循環リバランス"
	case ActionLoopOut:
		return "Loop Out"
	case ActionLoopIn:
		return "Loop In"
	case ActionOpenChannel:
		return "チャネルの開設"
	case ActionCloseChannel:
		return "チャネルの閉鎖"
	case ActionExperimentStart:
		return "実験の開始"
	case ActionExperimentStop:
		return "実験の終了"
	case ActionChallengeSkip:
		return "提案なし"
	}
	return t
}

func fmtVal(v any) string {
	if f, ok := toFloat(v); ok && f == float64(int64(f)) {
		return fmt.Sprintf("%d", int64(f))
	}
	return fmt.Sprintf("%v", v)
}

// ActionLinesJA lists the action as "key: current → new" lines.
func ActionLinesJA(p Proposal) []string {
	keys := make([]string, 0, len(p.Action))
	for k := range p.Action {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		line := "・" + k + ": "
		if cur, ok := p.Current[k]; ok {
			line += fmtVal(cur) + " → "
		}
		out = append(out, line+fmtVal(p.Action[k]))
	}
	return out
}

// PredictionJA describes a prediction in Japanese.
func PredictionJA(pr *Prediction) string {
	if pr == nil {
		return ""
	}
	op := "以上"
	if pr.Op == PredAtMost {
		op = "以下"
	}
	conf := map[string]string{"low": "低", "medium": "中", "high": "高"}[pr.Confidence]
	if conf == "" {
		conf = pr.Confidence
	}
	return fmt.Sprintf("%d日以内に %s が %v %s（確信度：%s）", pr.ByDays, pr.Metric, fmtVal(pr.Value), op, conf)
}

// IfNothingJA is the line of the challenge slot's second prediction.
func IfNothingJA(p Proposal) string {
	if pr := PredictionJA(p.PredictionIfNothing); pr != "" {
		return "何もしない場合の予測: " + pr + "\n"
	}
	return ""
}

// ChallengeHeadJA tells the owner what approving a challenge does. real is
// true when it changes the node although proposals are in dry-run.
func ChallengeHeadJA(p Proposal, real bool) string {
	if !p.Challenge {
		return ""
	}
	if real {
		return "🧪 挑戦枠の提案\n⚠ 承認すると本番の手数料に反映されます（手数料の表は dry-run の対象外）。\n\n"
	}
	return "🧪 挑戦枠の提案\nいまは dry-run なので、承認しても記録だけで実行されません。\n\n"
}

// ApprovalTextJA is the Telegram message for a proposal waiting for
// approval. The agent's summary is untrusted text: it is sent as plain
// text and labelled as the agent's.
func ApprovalTextJA(p Proposal, reason string, risk *Risk) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s の提案\nID: %s\n", ActionLabelJA(p.Type), p.ID)
	if risk != nil {
		b.WriteString(risk.LineJA() + "\n")
	}
	if p.Target.ChanID != "" {
		fmt.Fprintf(&b, "チャネル: %s\n", p.Target.ChanID)
	}
	if p.Target.PeerPubkey != "" && p.Target.ChanID == "" {
		fmt.Fprintf(&b, "相手: %s…\n", p.Target.PeerPubkey[:min(16, len(p.Target.PeerPubkey))])
	}
	if lines := ActionLinesJA(p); len(lines) > 0 {
		b.WriteString("\n内容（現在 → 提案）:\n" + strings.Join(lines, "\n") + "\n")
	}
	if risk != nil && len(risk.Notes) > 0 {
		b.WriteString("\n判断材料（サーバーの計算）:\n・" + strings.Join(risk.Notes, "\n・") + "\n")
	}
	if s := strings.TrimSpace(p.SummaryJA); s != "" {
		b.WriteString("\nエージェントの説明:\n" + s + "\n")
	} else {
		b.WriteString("\nエージェントの説明（英語）:\n" + p.Rationale + "\n")
	}
	if pr := PredictionJA(p.Prediction); pr != "" {
		b.WriteString("\n予測: " + pr + "\n")
	}
	b.WriteString(IfNothingJA(p))
	if p.ReviewAfter != "" {
		b.WriteString("見直し: " + p.ReviewAfter + "\n")
	}
	if reason != "" {
		b.WriteString("\n判定: " + reason + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
