package notify

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Telegram inline buttons for proposals waiting for approval.
//
//	承認 (ap:<id>) → asks for confirmation: 実行する (ok:<id>) / やめる (no:<id>)
//	却下 (rj:<id>) → asks for the reason as a reply to a prompt message
//
// Callback data is stateless (the proposal id travels with the button), and
// the executor re-checks every approval against the guardrails, so a stale
// or repeated tap can never do more than the /approve command.

var proposalIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)

func validProposalID(id string) bool { return proposalIDRe.MatchString(id) }

type button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

func keyboard(rows ...[]button) map[string]any {
	if rows == nil {
		rows = [][]button{}
	}
	return map[string]any{"inline_keyboard": rows}
}

func approvalKeyboard(id string) map[string]any {
	return keyboard([]button{{"✅ 承認", "ap:" + id}, {"❌ 却下", "rj:" + id}})
}

func confirmKeyboard(id string) map[string]any {
	return keyboard([]button{{"実行する（承認）", "ok:" + id}, {"やめる", "no:" + id}})
}

const rejectPromptHead = "却下の理由を、このメッセージへの返信で送ってください"

var (
	promptIDRe  = regexp.MustCompile(`(?m)^ID: (\S+)$`)
	promptMsgRe = regexp.MustCompile(`(?m)^msg: (\d+)$`)
)

// resultJA explains an approval result in Japanese.
func resultJA(r string) string {
	switch r {
	case "dry_run":
		return "dry-run のため実行はせず、記録だけ残しました"
	case "executed":
		return "実行しました"
	case "error":
		return "実行に失敗しました（別の通知を確認してください）"
	}
	return r
}

func (w *Watcher) answer(ctx context.Context, cq *tgCallback, text string) {
	p := map[string]any{"callback_query_id": cq.ID}
	if text != "" {
		p["text"] = text
	}
	if err := w.N.tgCall(ctx, "answerCallbackQuery", p); err != nil {
		w.logf("telegram answer: %v", err)
	}
}

func (w *Watcher) setButtons(ctx context.Context, msgID int64, markup map[string]any) {
	if msgID == 0 {
		return
	}
	if err := w.N.tgCall(ctx, "editMessageReplyMarkup", map[string]any{
		"chat_id": w.N.C.Telegram.ChatID, "message_id": msgID, "reply_markup": markup}); err != nil {
		w.logf("telegram edit buttons: %v", err)
	}
}

func (w *Watcher) say(ctx context.Context, text string) {
	if err := w.N.telegramSend(ctx, text); err != nil {
		w.logf("telegram reply: %v", err)
	}
}

func (w *Watcher) handleCallback(ctx context.Context, cq *tgCallback) {
	kind, id, ok := strings.Cut(cq.Data, ":")
	if ok && kind == "dy" {
		w.answer(ctx, cq, "")
		w.sendDiary(ctx, id)
		return
	}
	if !ok || !validProposalID(id) {
		w.answer(ctx, cq, "不明なボタンです")
		return
	}
	msgID := cq.Message.MessageID
	switch kind {
	case "ap":
		w.setButtons(ctx, msgID, confirmKeyboard(id))
		w.answer(ctx, cq, "もう一度「実行する」を押すと承認します")
	case "no":
		w.setButtons(ctx, msgID, approvalKeyboard(id))
		w.answer(ctx, cq, "取り消しました")
	case "ok":
		// Answer first: executing (e.g. a Loop) can take longer than
		// Telegram waits for the answer.
		w.answer(ctx, cq, "承認を処理しています…")
		w.setButtons(ctx, msgID, keyboard())
		res, err := w.Cmd.Approve(ctx, id)
		if err != nil {
			w.say(ctx, id+": 承認できませんでした: "+err.Error())
			if strings.Contains(err.Error(), "no pending approval") {
				w.setButtons(ctx, msgID, keyboard()) // already handled
			} else {
				w.setButtons(ctx, msgID, approvalKeyboard(id))
			}
			return
		}
		w.say(ctx, fmt.Sprintf("%s: 承認しました → %s", id, resultJA(res)))
	case "rj":
		w.answer(ctx, cq, "理由を返信してください")
		prompt := rejectPromptHead + "（理由なしは「-」）。\nID: " + id + "\nmsg: " + strconv.FormatInt(msgID, 10)
		if err := w.N.telegramSendMarkup(ctx, prompt, map[string]any{
			"force_reply": true, "input_field_placeholder": "却下の理由"}); err != nil {
			w.logf("telegram reply: %v", err)
		}
	default:
		w.answer(ctx, cq, "不明なボタンです")
	}
}

// handleReasonReply rejects a proposal when the human replies to the
// reject prompt. It reports whether the message was such a reply.
func (w *Watcher) handleReasonReply(ctx context.Context, m *tgMessage) bool {
	r := m.ReplyToMessage
	if r == nil || !strings.HasPrefix(r.Text, rejectPromptHead) {
		return false
	}
	mm := promptIDRe.FindStringSubmatch(r.Text)
	if mm == nil || !validProposalID(mm[1]) {
		return false
	}
	id := mm[1]
	reason := strings.TrimSpace(m.Text)
	if reason == "" || strings.HasPrefix(reason, "/") {
		w.say(ctx, "理由が空です。もう一度、理由を返信してください（理由なしは「-」）")
		return true
	}
	if reason == "-" || reason == "ー" {
		reason = "(rejected on Telegram, no reason given)"
	}
	if err := w.Cmd.Reject(id, reason); err != nil {
		w.say(ctx, id+": 却下できませんでした: "+err.Error())
		return true
	}
	if mid := promptMsgRe.FindStringSubmatch(r.Text); mid != nil {
		n, _ := strconv.ParseInt(mid[1], 10, 64)
		w.setButtons(ctx, n, keyboard())
	}
	w.say(ctx, id+": 却下しました")
	return true
}
