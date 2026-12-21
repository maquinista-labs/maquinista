package bot

// Pipeline comment verbs (MAQ-11): an allowed user approves a
// ready_to_merge task from a surface he already has open. Telegram form:
// `/approve <task-ref> [head|reround]` as a bot command, or a bare
// `approve <task-ref> [head|reround]` typed in the Pipeline topic (the short
// id from the merge-proposal note; a full uuid resolves too). Both route
// into pipeline.ApproveRefWithOptions — the same arm the CLI uses — so the
// merge rides the standard queue flow and the synthetic pipeline agent never
// needs a sidecar (without the intercept, an in-topic `approve …` would
// strand in its inbox forever).
//
// MAQ-364 makes the decision explicit: `head` (the default) accepts the
// current branch and moves pending_approval → ready_to_merge; `reround`
// re-dispatches the implementor (pending_approval → ready). There is no
// implicit third path.
//
// Authorization is the stock isAuthorized gate (ALLOWED_USERS) applied in
// handleUpdate; nothing here re-checks and nothing accepts approvals from
// anyone else.

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// ApproveFunc runs the shared approve verb for a task reference (full uuid
// or prefix); actor is the display identity recorded in the task
// observation. done=false with a nil error is the documented no-op. Injected
// by cmd_start, which owns the provider + gh wiring. Kept for callers that
// only support the accept-head default.
type ApproveFunc func(ctx context.Context, taskRef, actor string) (done bool, status string, err error)

// ApproveDecisionFunc is ApproveFunc with the explicit MAQ-364 decision
// ("head" or "reround"). Set it alongside ApproveFunc; the text / command
// forms prefer it.
type ApproveDecisionFunc func(ctx context.Context, taskRef, actor, decision string) (done bool, status string, err error)

// SetApproveFunc injects the approve backend. Call before Run; nil (never
// set) makes the verb reply "not wired" instead of acting.
func (b *Bot) SetApproveFunc(fn ApproveFunc) {
	b.approveFn = fn
}

// SetApproveDecisionFunc injects the decision-aware backend. When set it
// takes precedence over ApproveFunc for both the text and command forms.
func (b *Bot) SetApproveDecisionFunc(fn ApproveDecisionFunc) {
	b.approveDecisionFn = fn
}

// approveTextRe matches the in-topic verb: `approve <task-ref>
// [head|reround]`. Case insensitive, optional slash.
var approveTextRe = regexp.MustCompile(`(?i)^/?approve\s+(\S+)(?:\s+(head|reround))?$`)

// handlePipelineApproveText intercepts `approve <ref> [decision]` typed into
// the Pipeline topic. Returns false when the text isn't the verb or the
// thread isn't the Pipeline topic — the caller falls through to the normal
// routing ladder (the verb must never hijack a regular agent conversation).
func (b *Bot) handlePipelineApproveText(msg *tgbotapi.Message) bool {
	if msg == nil || strings.TrimSpace(msg.Text) == "" {
		return false
	}
	m := approveTextRe.FindStringSubmatch(strings.TrimSpace(msg.Text))
	if m == nil {
		return false
	}
	if !b.isPipelineTopic(b.getPool(), strconv.Itoa(getThreadID(msg))) {
		return false
	}
	b.runApprove(msg, m[1], strings.ToLower(m[2]))
	return true
}

// isPipelineTopic reports whether threadID carries an owner binding for the
// synthetic pipeline notifier agent. Fails closed (false) on errors — a DB
// blip must not hijack the routing ladder.
func (b *Bot) isPipelineTopic(pool *pgxpool.Pool, threadID string) bool {
	if pool == nil || threadID == "" || threadID == "0" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var one int
	err := pool.QueryRow(ctx, `
		SELECT 1 FROM topic_agent_bindings
		WHERE agent_id = $1 AND thread_id = $2 AND binding_type = 'owner'
		LIMIT 1
	`, pipeline.NotifyAgentID, threadID).Scan(&one)
	return err == nil
}

// handleApproveCommand is the /approve form: explicit, allowed-user gated,
// usable from any topic. The optional second argument is the MAQ-364
// decision (head or reround).
func (b *Bot) handleApproveCommand(msg *tgbotapi.Message) {
	fields := strings.Fields(strings.TrimSpace(msg.CommandArguments()))
	if len(fields) == 0 {
		b.reply(msg.Chat.ID, getThreadID(msg), "Usage: /approve <task-id-prefix> [head|reround]")
		return
	}
	if len(fields) > 2 {
		b.reply(msg.Chat.ID, getThreadID(msg), "Usage: /approve <task-id-prefix> [head|reround]")
		return
	}
	decision := ""
	if len(fields) == 2 {
		decision = strings.ToLower(fields[1])
		if decision != "head" && decision != "reround" {
			b.reply(msg.Chat.ID, getThreadID(msg), "Unknown approve decision — use head (accept current head) or reround (another implementor round).")
			return
		}
	}
	b.runApprove(msg, fields[0], decision)
}

// runApprove acks immediately and runs the verb async — the rematerialization
// and merge gate can take minutes and the update loop must not stall. Merge
// outcomes reach this topic through the standard pipeline notifier; the
// async part only reports no-op and error cases the notifier can't see.
func (b *Bot) runApprove(msg *tgbotapi.Message, taskRef, decision string) {
	chatID := msg.Chat.ID
	threadID := getThreadID(msg)

	if b.approveDecisionFn == nil && b.approveFn == nil {
		b.reply(chatID, threadID, "Approve is not wired (no merge backend in this process).")
		return
	}

	actor := actorName(msg.From)
	what := "accept the current head"
	if decision == "reround" {
		what = "request another round"
	}
	b.reply(chatID, threadID, fmt.Sprintf("🍴 Approve received for %s — %s…", taskRef, what))

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		var done bool
		var status string
		var err error
		if b.approveDecisionFn != nil {
			done, status, err = b.approveDecisionFn(ctx, taskRef, actor, decision)
		} else {
			done, status, err = b.approveFn(ctx, taskRef, actor)
		}
		if err != nil {
			log.Printf("approve %s (by %s): %v", taskRef, actor, err)
			b.reply(chatID, threadID, fmt.Sprintf("⚠️ Approve for %s failed: %v", taskRef, err))
			return
		}
		if !done {
			b.reply(chatID, threadID,
				fmt.Sprintf("ℹ️ %s is in status %q — approve was a no-op (ready_to_merge merges; pending_approval needs head or reround).", taskRef, status))
			return
		}
		// Success: the verb's own notifyf lands here (accepted head,
		// reround, merged / conflict / failed note) — no duplicate ack.
	}()
}

// RejectFunc runs the shared reject verb for a task reference (full uuid or
// prefix); done=false with a nil error is the documented no-op. actor is the
// display identity recorded in the task observation; reason is optional.
// Injected by cmd_start, which owns the pipeline wiring.
type RejectFunc func(ctx context.Context, taskRef, actor, reason string) (done bool, status string, err error)

// SetRejectFunc injects the reject backend. Call before Run; nil (never set)
// makes the verb reply "not wired" instead of acting.
func (b *Bot) SetRejectFunc(fn RejectFunc) {
	b.rejectFn = fn
}

// rejectTextRe matches the in-topic verb: `reject <task-ref> [reason]`.
// Case insensitive, optional slash. The reason captures the rest of the line.
var rejectTextRe = regexp.MustCompile(`(?i)^/?reject\s+(\S+)(?:\s+(.+))?$`)

// handlePipelineRejectText intercepts `reject <ref> [reason]` typed into the
// Pipeline topic. Same fail-closed topic gate as the approve verb; returns
// false when the text isn't the verb or the thread isn't the Pipeline topic.
func (b *Bot) handlePipelineRejectText(msg *tgbotapi.Message) bool {
	if msg == nil || strings.TrimSpace(msg.Text) == "" {
		return false
	}
	m := rejectTextRe.FindStringSubmatch(strings.TrimSpace(msg.Text))
	if m == nil {
		return false
	}
	if !b.isPipelineTopic(b.getPool(), strconv.Itoa(getThreadID(msg))) {
		return false
	}
	b.runReject(msg, m[1], strings.TrimSpace(m[2]))
	return true
}

// handleRejectCommand is the /reject form: explicit, allowed-user gated,
// usable from any topic. `<task-ref> [reason...]`.
func (b *Bot) handleRejectCommand(msg *tgbotapi.Message) {
	fields := strings.Fields(strings.TrimSpace(msg.CommandArguments()))
	if len(fields) == 0 {
		b.reply(msg.Chat.ID, getThreadID(msg), "Usage: /reject <task-id-prefix> [reason]")
		return
	}
	reason := ""
	if len(fields) > 1 {
		reason = strings.Join(fields[1:], " ")
	}
	b.runReject(msg, fields[0], reason)
}

// runReject acks immediately and runs the verb async (the same pattern as
// runApprove): the transition's own notifyf carries the outcome.
func (b *Bot) runReject(msg *tgbotapi.Message, taskRef, reason string) {
	chatID := msg.Chat.ID
	threadID := getThreadID(msg)
	if b.rejectFn == nil {
		b.reply(chatID, threadID, "Reject is not wired (no pipeline backend in this process).")
		return
	}
	b.reply(chatID, threadID, fmt.Sprintf("⛔ Reject received for %s — rejecting…", taskRef))
	actor := actorName(msg.From)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		done, status, err := b.rejectFn(ctx, taskRef, actor, reason)
		if err != nil {
			log.Printf("reject %s (by %s): %v", taskRef, actor, err)
			b.reply(chatID, threadID, fmt.Sprintf("⚠️ Reject for %s failed: %v", taskRef, err))
			return
		}
		if !done {
			b.reply(chatID, threadID, fmt.Sprintf("ℹ️ %s is in status %q — reject was a no-op (only pending_approval rejects).", taskRef, status))
		}
	}()
}

// actorName renders a Telegram user as an audit identity: @username, else
// the display name, else the numeric id.
func actorName(u *tgbotapi.User) string {
	if u == nil {
		return "unknown"
	}
	if u.UserName != "" {
		return "@" + u.UserName
	}
	if name := strings.TrimSpace(u.FirstName + " " + u.LastName); name != "" {
		return name
	}
	return strconv.FormatInt(u.ID, 10)
}
