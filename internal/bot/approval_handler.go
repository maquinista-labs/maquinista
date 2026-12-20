package bot

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/maquinista-labs/maquinista/internal/listener"
)

// ApprovalHandler posts pending_approval tasks to the #approvals topic with inline keyboards.
type ApprovalHandler struct {
	bot *Bot
}

// NewApprovalHandler creates an approval handler wired to the bot.
func NewApprovalHandler(b *Bot) *ApprovalHandler {
	return &ApprovalHandler{bot: b}
}

// HandlePendingApproval is called by the park fan-out's card leg
// (MAQ-333) — and by the EventRouter, should a deployment ever wire it —
// when a task transitions to pending_approval.
func (h *ApprovalHandler) HandlePendingApproval(ev listener.TaskEvent) {
	topicID := h.bot.config.ApprovalsTopicID
	if topicID == 0 {
		log.Printf("approval: TRAMUNTANA_APPROVALS_TOPIC_ID not configured, skipping task %s", ev.TaskID)
		return
	}

	// Fetch full task details.
	detail, err := h.bot.minuanoBridge.Show(ev.TaskID)
	if err != nil {
		log.Printf("approval: failed to fetch task %s: %v", ev.TaskID, err)
		return
	}

	// Format message.
	project := ""
	if detail.Task.ProjectID != nil {
		project = *detail.Task.ProjectID
	}

	body := detail.Task.Body
	if len(body) > 300 {
		body = body[:300] + "..."
	}

	text := fmt.Sprintf("🆘 Approval required — %s\nProject: %s\n\n%s",
		detail.Task.Title, project, body)
	text = h.decorateLinks(ev.TaskID, text)

	// Build inline keyboard. MAQ-364: approve is an explicit decision —
	// accept the current head (→ ready_to_merge) or request another round
	// (→ ready, implementor re-dispatched).
	kb := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Accept current head", "approval_head:"+ev.TaskID),
			tgbotapi.NewInlineKeyboardButtonData("Another round", "approval_reround:"+ev.TaskID),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Revise", "approval_revise:"+ev.TaskID),
			tgbotapi.NewInlineKeyboardButtonData("Reject", "approval_reject:"+ev.TaskID),
		),
	)

	// Find the chat ID for the approvals topic.
	chatID := h.bot.findChatIDForTopic(int(topicID))
	if chatID == 0 {
		log.Printf("approval: no chat ID found for approvals topic %d", topicID)
		return
	}

	if _, err := h.bot.sendMessageWithKeyboard(chatID, int(topicID), text, kb); err != nil {
		log.Printf("approval: failed to send approval message for %s: %v", ev.TaskID, err)
		return
	}
	// MAQ-333 AC 4: the journal line proving the card leg fired for a park.
	log.Printf("approval: card posted for task %s (chat %d, topic %d)", ev.TaskID, chatID, topicID)
}

// decorateLinks appends the Linear issue and PR URLs to an approval card —
// the same decoration the Pipeline-topic notes already get (pipeline's
// decorateTaskNote, MAQ-37): a parked card without links forces the reviewer
// to hunt for the PR on GitHub and the issue on Linear by hand. Best-effort
// by the card's contract: an unavailable DB or an unreadable task row logs
// and degrades to the undecorated text.
func (h *ApprovalHandler) decorateLinks(taskID, text string) string {
	pool := h.bot.getPool()
	if pool == nil {
		return text
	}
	var ticketURL, prURL *string
	if err := pool.QueryRow(context.Background(),
		`SELECT metadata->>'ticket_url', pr_url FROM tasks WHERE id = $1`,
		taskID).Scan(&ticketURL, &prURL); err != nil {
		log.Printf("approval: decorate %s: %v", taskID, err)
		return text
	}
	var b strings.Builder
	b.WriteString(text)
	if ticketURL != nil && *ticketURL != "" {
		b.WriteString("\n🎫 Ticket: " + *ticketURL)
	}
	if prURL != nil && *prURL != "" {
		b.WriteString("\n🔗 PR: " + *prURL)
	}
	return b.String()
}

// PostApprovalCard posts the Approvals-topic card for one parked task —
// the park fan-out's third leg (pipeline.ApprovalCardPoster, MAQ-333).
// Best-effort by contract: HandlePendingApproval logs failures and returns
// nothing, so a card problem can never fail the park transition it reports.
func (h *ApprovalHandler) PostApprovalCard(taskID string) {
	h.HandlePendingApproval(listener.TaskEvent{TaskID: taskID, Status: "pending_approval"})
}

// processApprovalCallback handles approval inline keyboard callbacks.
func (b *Bot) processApprovalCallback(cq *tgbotapi.CallbackQuery) {
	parts := strings.SplitN(cq.Data, ":", 2)
	if len(parts) < 2 {
		return
	}
	action, taskID := parts[0], parts[1]

	switch action {
	case "approval_approve", "approval_head", "approval_reround":
		userID := strconv.FormatInt(cq.From.ID, 10)
		args := []string{"approve", taskID, "--by", userID}
		verdict := "Accepted current head"
		sqlStatus := "the branch was accepted; the card moved to Ready to Merge"
		if action == "approval_reround" {
			args = append(args, "--reround")
			verdict = "Another round requested"
			sqlStatus = "the implementor was re-dispatched on the same worktree/PR"
		} else if action == "approval_head" {
			args = append(args, "--head")
		}
		_, err := b.minuanoBridge.Run(args...)
		if err != nil {
			b.answerCallback(cq.ID, fmt.Sprintf("Error: %v", err))
			return
		}

		username := cq.From.UserName
		if username == "" {
			username = cq.From.FirstName
		}

		// Edit the original message.
		if cq.Message != nil {
			edit := tgbotapi.NewEditMessageText(
				cq.Message.Chat.ID,
				cq.Message.MessageID,
				fmt.Sprintf("%s by %s — %s.\n\nTask: %s", verdict, username, sqlStatus, taskID),
			)
			b.api.Send(edit)
		}
		b.answerCallback(cq.ID, verdict)

	case "approval_reject":
		// Send a prompt asking for optional rejection reason.
		if cq.Message != nil {
			kb := tgbotapi.NewInlineKeyboardMarkup(
				tgbotapi.NewInlineKeyboardRow(
					tgbotapi.NewInlineKeyboardButtonData("Skip (no reason)", "approval_reject_final:"+taskID+":"),
				),
			)
			reply := tgbotapi.NewEditMessageTextAndMarkup(
				cq.Message.Chat.ID,
				cq.Message.MessageID,
				fmt.Sprintf("Rejecting task %s.\nReply with a reason, or tap Skip:", taskID),
				kb,
			)
			b.api.Send(reply)
		}
		b.setPendingInput(cq.From.ID, "approval_reject_reason:"+taskID,
			cq.Message.Chat.ID, getThreadIDFromCallback(cq))

	case "approval_reject_final":
		// Parse: approval_reject_final:<taskID>:<reason>
		subParts := strings.SplitN(taskID, ":", 2)
		actualTaskID := subParts[0]
		reason := ""
		if len(subParts) > 1 {
			reason = subParts[1]
		}

		args := []string{"reject", actualTaskID}
		if reason != "" {
			args = append(args, "--reason", reason)
		}
		_, err := b.minuanoBridge.Run(args...)
		if err != nil {
			b.answerCallback(cq.ID, fmt.Sprintf("Error: %v", err))
			return
		}

		if cq.Message != nil {
			msg := fmt.Sprintf("Rejected. Task: %s", actualTaskID)
			if reason != "" {
				msg += "\nReason: " + reason
			}
			edit := tgbotapi.NewEditMessageText(
				cq.Message.Chat.ID,
				cq.Message.MessageID,
				msg,
			)
			b.api.Send(edit)
		}
		b.answerCallback(cq.ID, "Rejected")

	case "approval_revise":
		b.answerCallback(cq.ID, "Revise: send your feedback in this topic.")
		// Set pending input to route next message to planner
		if cq.Message != nil {
			b.setPendingInput(cq.From.ID, "approval_revise:"+taskID,
				cq.Message.Chat.ID, getThreadIDFromCallback(cq))
		}
	}
}

// getThreadIDFromCallback extracts thread ID from a callback query message.
func getThreadIDFromCallback(cq *tgbotapi.CallbackQuery) int {
	if cq.Message != nil {
		return getThreadID(cq.Message)
	}
	return 0
}

// findChatIDForTopic finds the chat ID associated with a topic.
// It looks through stored group chat IDs in state.
func (b *Bot) findChatIDForTopic(topicID int) int64 {
	// Try to find from existing state bindings.
	for _, userID := range b.state.AllUserIDs() {
		threadIDStr := strconv.Itoa(topicID)
		if chatID, ok := b.state.GetGroupChatID(userID, threadIDStr); ok && chatID != 0 {
			return chatID
		}
	}
	// Fallback: use first allowed group
	if len(b.config.AllowedGroups) > 0 {
		return b.config.AllowedGroups[0]
	}
	return 0
}
