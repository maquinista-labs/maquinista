package bot

// Telegram side of the MAQ-445 operator quick actions. The buttons are
// rendered by the origin projector and delivered by the dispatcher; this file
// only translates a callback into the shared pipeline registry — the exact
// same registry the dashboard endpoint calls. No bot-local decision logic.

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// processOperatorActionCallback handles
// `opact:<verb>:<task-id>:<status-token><episode-token>` callbacks. The
// episode token is a short fingerprint of the status_since the card rendered;
// the pipeline executor rejects the callback when the task has moved to a new
// episode, even if the status text is the same.
func (b *Bot) processOperatorActionCallback(cq *tgbotapi.CallbackQuery) {
	raw := strings.TrimPrefix(cq.Data, "opact:")
	parts := strings.SplitN(raw, ":", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		b.answerCallback(cq.ID, "Malformed operator action")
		return
	}
	verb, taskID := parts[0], parts[1]
	expected, expectedEpisode := "", ""
	if len(parts) == 3 && parts[2] != "" {
		switch parts[2][0] {
		case 'p':
			expected = "pending_approval"
		case 'c':
			expected = "changes_requested"
		case 'f':
			expected = "failed"
		}
		if expected != "" && len(parts[2]) > 1 {
			expectedEpisode = parts[2][1:]
		}
	}
	pool := b.getPool()
	if pool == nil {
		b.answerCallback(cq.ID, "Database unavailable")
		return
	}

	deps := pipeline.OperatorActionDeps{}
	if b.approveDecisionFn != nil {
		// Use the daemon-wired approve arm (provider + gh + rematerialize);
		// the callback itself stays a thin adapter over the shared registry.
		deps.Approve = func(ctx context.Context, taskRef, actor string) (bool, string, error) {
			return b.approveDecisionFn(ctx, taskRef, actor, "head")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	res, err := pipeline.ExecuteOperatorAction(ctx, pool, deps, pipeline.OperatorActionRequest{
		TaskID:          taskID,
		Verb:            verb,
		Actor:           actorName(cq.From),
		Source:          "telegram",
		ExpectedStatus:  expected,
		ExpectedEpisode: expectedEpisode,
	})
	if err != nil {
		log.Printf("operator action %s/%s by %s: %v", taskID, verb, actorName(cq.From), err)
		b.answerCallback(cq.ID, fmt.Sprintf("%s failed: %v", verb, err))
		return
	}

	msg := res.Message
	if msg == "" {
		msg = fmt.Sprintf("%s: %s", verb, res.Result)
	}
	b.answerCallback(cq.ID, msg)
	if cq.Message != nil {
		verdict := "ℹ️"
		switch {
		case res.Changed:
			verdict = "✅"
		case res.Duplicate:
			verdict = "↩️"
		}
		b.reply(cq.Message.Chat.ID, getThreadID(cq.Message),
			fmt.Sprintf("%s Operator action `%s` for %s — %s", verdict, res.Verb, res.TaskID, msg))
	}
}
