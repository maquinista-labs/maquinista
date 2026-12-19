// First-token stall watch (MAQ-324). The LLM boundary had no timeout: a leg
// whose prompt was driven into a live pane can hang forever BEFORE the model
// emits its first token — the TUI keeps its spinner, the transcript never
// grows, no outbox row and no turn end ever lands. The only recovery was the
// freeze watchdog (`MAQUINISTA_WATCHDOG_IDLE`, minutes later), whose respawn
// path burns a `review_round` on reviewer legs (rounds were designed for
// reviewer iteration, not infra retries — the MAQ-318 shape: a task parked
// needs-human with zero work done).
//
// The watch closes the gap at the drive path itself. After the sidecar
// drives a prompt into a TASK-SCOPED agent (human chat panes keep today's
// behavior), it polls the agent's transcript watermark
// (`agents.last_transcript_at`, the MAQ-9 channel the freeze arms already
// trust) for up to `MAQUINISTA_FIRST_TOKEN_TIMEOUT` (default 2m — a healthy
// endpoint's first token lands in seconds). A window that expires with zero
// growth is a first-token stall, and the retry is cheap and IN PLACE:
//
//  1. interrupt the pane (ESC byte — pi and the claude/opencode family
//     cancel an in-flight model request on it),
//  2. re-drive the SAME prompt text into the SAME pane — same agent id, same
//     round, nothing in the state machine moves,
//  3. re-arm the watch.
//
// After `MAQUINISTA_FIRST_TOKEN_RETRIES` (default 2) consecutive stalled
// windows the watch gives up and makes the stall LOUD — a task_context
// observation row with cause `first_token_stall` per stall, one Pipeline
// 🆘-grade note, and one ADR-0017 operator card (deduped per agent while
// open) — then leaves the leg to the freeze watchdog, whose respawn of a
// never-streamed reviewer no longer burns a round (see pipeline/freeze.go:
// the same cause classifies the retire and dispatch re-issues the round).
// The card resolves the moment the leg recovers (a later window sees growth)
// or the watchdog retires the agent.
//
// Drivers without interrupt support (test fakes, future substrings) get
// observation-only stalls: a re-drive without the ESC cancel would queue
// behind the hung request, so the watch reports and stands down instead of
// pretending to retry.
package sidecar

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// First-token watch bounds (MAQ-324).
const (
	// DefaultFirstTokenTimeout is the LLM-boundary first-token bound: a
	// task leg whose transcript shows no growth this long after a drive is
	// stalling before the first token (MAQUINISTA_FIRST_TOKEN_TIMEOUT).
	// Generous by design — a false stall costs one ESC cancel + one
	// duplicate prompt; a missed stall costs a review round.
	DefaultFirstTokenTimeout = 2 * time.Minute
	// DefaultFirstTokenRetries is how many consecutive stalled windows the
	// watch repairs in place before giving up to the freeze watchdog
	// (MAQUINISTA_FIRST_TOKEN_RETRIES). Three windows total (initial + 2
	// retries) spans ~6m at the default bound — still well inside the
	// freeze watchdog's reach, so the backstop ordering holds.
	DefaultFirstTokenRetries = 2
	// FirstTokenTimeoutEnv / FirstTokenRetriesEnv tune the watch.
	FirstTokenTimeoutEnv = "MAQUINISTA_FIRST_TOKEN_TIMEOUT"
	FirstTokenRetriesEnv = "MAQUINISTA_FIRST_TOKEN_RETRIES"

	// DefaultSubmitConfirmTimeout is how soon after a drive the sidecar
	// expects the transcript to grow — the evidence that the first submit
	// actually started a turn (MAQ-342). A healthy endpoint's first token
	// lands in seconds; a VM leg whose text was submitted but whose Enter
	// was swallowed never grows its transcript at all.
	DefaultSubmitConfirmTimeout = 20 * time.Second
	// SubmitConfirmTimeoutEnv tunes the submit-confirmation window
	// (MAQUINISTA_SUBMIT_CONFIRM_TIMEOUT).
	SubmitConfirmTimeoutEnv = "MAQUINISTA_SUBMIT_CONFIRM_TIMEOUT"

	// StallCardKind is the ADR-0017 operator-card kind the give-up path
	// files (deduped per agent while open, resolved on recovery or retire).
	// The value is owned by the pipeline cause ledger (one source of truth
	// across the filing and resolving sides); this alias keeps call sites
	// in this package readable.
	StallCardKind = pipeline.StallCardKind

	// escKey is the interrupt byte: pi and the claude/opencode TUI family
	// cancel the in-flight model request on ESC. Sent literally through the
	// sandbox Instance seam (tmux `send-keys -l` passes the control byte
	// through; the firecracker guest PTY writer emits the same byte).
	escKey = "\x1b"
)

// interruptibleRunners names the runner types whose in-flight request
// answers ESC. Runners outside the set (brisar-bridge, custom) get
// observation-only stalls — the watch reports but never pretends a re-drive
// into an uninterruptible surface is a repair.
var interruptibleRunners = map[string]bool{
	"pi":         true,
	"claude":     true,
	"openclaude": true,
	"opencode":   true,
}

// Interrupter is the optional PtyDriver capability the first-token retry
// needs: cancel whatever the pane is currently doing (the ESC byte for the
// TUI runners). Drivers that cannot interrupt an in-flight request must not
// implement it — the watch treats its absence as "observe, don't retry".
type Interrupter interface {
	Interrupt(ctx context.Context) error
}

// FirstTokenWatchFromEnv resolves the first-token watch bounds from
// MAQUINISTA_FIRST_TOKEN_TIMEOUT / MAQUINISTA_FIRST_TOKEN_RETRIES, falling
// back to the documented defaults on absent or malformed values (the same
// shape as the freeze arms' FreezeBoundsFromEnv).
func FirstTokenWatchFromEnv() (timeout time.Duration, retries int) {
	timeout, retries = DefaultFirstTokenTimeout, DefaultFirstTokenRetries
	if v := strings.TrimSpace(os.Getenv(FirstTokenTimeoutEnv)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			timeout = d
		} else {
			log.Printf("sidecar: first-token watch: invalid %s %q, using %s", FirstTokenTimeoutEnv, v, timeout)
		}
	}
	if v := strings.TrimSpace(os.Getenv(FirstTokenRetriesEnv)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			retries = n
		} else {
			log.Printf("sidecar: first-token watch: invalid %s %q, using %d", FirstTokenRetriesEnv, v, retries)
		}
	}
	return timeout, retries
}

// SubmitConfirmFromEnv resolves the drive-path transcript-growth window
// from MAQUINISTA_SUBMIT_CONFIRM_TIMEOUT, falling back to the documented
// default on absent or malformed values.
func SubmitConfirmFromEnv() time.Duration {
	timeout := DefaultSubmitConfirmTimeout
	if v := strings.TrimSpace(os.Getenv(SubmitConfirmTimeoutEnv)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			timeout = d
		} else {
			log.Printf("sidecar: submit confirm: invalid %s %q, using %s", SubmitConfirmTimeoutEnv, v, timeout)
		}
	}
	return timeout
}

// firstTokenPollInterval is the watermark poll cadence inside one watch
// window: a quarter of the bound, clamped to [50ms, 3s] — tiny bounds (tests)
// stay responsive, production bounds never query faster than the monitor's
// throttled watermark writes can matter (30s touch throttle ≪ 120s bound).
func firstTokenPollInterval(timeout time.Duration) time.Duration {
	p := timeout / 4
	if p < 50*time.Millisecond {
		p = 50 * time.Millisecond
	}
	if p > 3*time.Second {
		p = 3 * time.Second
	}
	return p
}

// watermark is the agent's transcript-liveness reading: set=true carries a
// timestamp; the zero value means "never streamed" (a fresh leg's norm).
// after is NULL-aware: any watermark beats never, and only strictly-later
// timestamps count as growth.
type watermark struct {
	t   time.Time
	set bool
}

func (w watermark) after(o watermark) bool {
	if !w.set {
		return false
	}
	return !o.set || w.t.After(o.t)
}

// transcriptWatermark reads the agent's current watermark. Best-effort: a
// failed read returns the unset watermark, which can only ever make the
// watch MORE patient for one poll (an unset baseline is beaten by any
// later write).
func (s *SidecarRunner) transcriptWatermark(ctx context.Context) watermark {
	var ts *time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT last_transcript_at FROM agents WHERE id = $1`, s.cfg.AgentID,
	).Scan(&ts); err != nil {
		return watermark{}
	}
	if ts == nil {
		return watermark{}
	}
	return watermark{t: *ts, set: true}
}

// legInfo is the agents-row slice the watch needs: whether the leg is
// task-scoped (the watch arms only for those), plus the card/note fields.
type legInfo struct {
	taskID, runner, role, session, window, cwd string
}

func (s *SidecarRunner) legInfo(ctx context.Context) (legInfo, bool) {
	var li legInfo
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(task_id, ''), runner_type, role,
		       tmux_session, tmux_window, COALESCE(cwd, '')
		FROM agents WHERE id = $1
	`, s.cfg.AgentID).Scan(&li.taskID, &li.runner, &li.role, &li.session, &li.window, &li.cwd)
	return li, err == nil
}

// watchFirstToken runs the stall watch for one driven prompt. Called after
// the inbox row is acked (the drive succeeded); baseline was captured BEFORE
// the drive, so any watermark advance — including one that raced the drive —
// is growth. Blocks the sidecar's inbox loop for at most (retries+1) windows:
// a leg that never got a first token cannot usefully process another prompt,
// and serialization is what keeps a retry from racing a newer drive.
func (s *SidecarRunner) watchFirstToken(ctx context.Context, text string, baseline watermark) {
	timeout := s.cfg.FirstTokenTimeout
	if timeout <= 0 {
		return // watch disabled
	}
	li, ok := s.legInfo(ctx)
	if !ok || li.taskID == "" {
		return // human chat pane (or vanished row): watchdog-only, as before
	}
	canInterrupt := false
	if _, isInterrupter := s.driver.(Interrupter); isInterrupter && interruptibleRunners[li.runner] {
		canInterrupt = true
	}
	poll := firstTokenPollInterval(timeout)
	for attempt := 1; ; attempt++ {
		if s.awaitGrowth(ctx, baseline, timeout, poll) {
			s.resolveStallCards(ctx)
			return
		}
		final := attempt > s.cfg.FirstTokenRetries || !canInterrupt
		s.recordStall(ctx, li, attempt, timeout, final, canInterrupt)
		if final {
			return
		}
		s.interruptAndRedrive(ctx, text)
	}
}

// awaitGrowth polls the watermark until it advances past baseline, the bound
// lapses, or the sidecar's context dies. true = the model produced output
// (first token landed).
func (s *SidecarRunner) awaitGrowth(ctx context.Context, baseline watermark, timeout, poll time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if s.transcriptWatermark(ctx).after(baseline) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(poll):
		}
	}
}

// reportSubmitGrowth is the MAQ-342 drive-path measurement: within
// SubmitConfirmTimeout of the drive's submit phase completing, the transcript
// must grow. Growth is the ground truth that the submit reached the runner; a
// pane can show the text as taken while the turn never starts, and the old
// code could not tell either from silence until the 2-minute stall watch. The
// probe is report-only (the recovery is watchFirstToken's): it fails LOUD in
// the journal with the window and lets the existing watch own the retry. Only
// task-scoped legs are measured — human chat panes keep the old shape.
func (s *SidecarRunner) reportSubmitGrowth(ctx context.Context, baseline watermark, driveEnded time.Time) {
	timeout := s.cfg.SubmitConfirmTimeout
	if timeout <= 0 {
		return
	}
	li, ok := s.legInfo(ctx)
	if !ok || li.taskID == "" {
		return
	}
	remaining := timeout - time.Since(driveEnded)
	if remaining < 0 {
		remaining = 0
	}
	if s.awaitGrowth(ctx, baseline, remaining, firstTokenPollInterval(timeout)) {
		log.Printf("sidecar %s: submit confirmed — transcript grew within %s of the drive", s.cfg.AgentID, timeout)
		return
	}
	log.Printf("sidecar %s: submit UNCONFIRMED — no transcript growth within %s of the drive; handing the leg to the first-token watch", s.cfg.AgentID, timeout)
}

// interruptAndRedrive is the in-place repair: ESC cancels the hung request,
// a beat lets the TUI settle, then the SAME text re-enters the SAME pane.
// No mailbox row, no new agent id, no round — the state machine never sees
// it happen.
func (s *SidecarRunner) interruptAndRedrive(ctx context.Context, text string) {
	intr := s.driver.(Interrupter)
	if err := intr.Interrupt(ctx); err != nil {
		log.Printf("sidecar %s: first-token stall: interrupt: %v (re-driving anyway)", s.cfg.AgentID, err)
	}
	time.Sleep(500 * time.Millisecond)
	if err := s.driver.Drive(ctx, text); err != nil {
		log.Printf("sidecar %s: first-token stall: re-drive: %v", s.cfg.AgentID, err)
	}
}

// recordStall writes one stall event: a task_context observation row with
// cause first_token_stall (the ledger every doctor/audit surface reads),
// plus — only on give-up — the Pipeline note and the operator card. The
// observation rows never collide with the freeze ledger: the respawn-budget
// scan LIKE-matches 'watchdog: …' notes, which these are not.
func (s *SidecarRunner) recordStall(ctx context.Context, li legInfo, attempt int, timeout time.Duration, final, canInterrupt bool) {
	bound := pipeline.DurHuman(timeout)
	attempts := fmt.Sprintf("attempt %d/%d", attempt, s.cfg.FirstTokenRetries+1)
	var action string
	switch {
	case final && !canInterrupt:
		action = "driver cannot interrupt an in-flight request — no in-place retry possible; " + pipeline.FirstTokenStallGiveUpClause
	case final:
		action = "in-place retries exhausted — " + pipeline.FirstTokenStallGiveUpClause + " (its respawn of a never-streamed leg re-issues the round, no round burned)"
	default:
		action = "interrupting the hung request (ESC) and re-driving the same prompt in place"
	}
	content := fmt.Sprintf("first-token stall: no transcript activity within %s after drive — the model never emitted a first token; %s; %s",
		bound, attempts, action)
	log.Printf("sidecar %s: %s", s.cfg.AgentID, content)
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ($1, $2, 'observation', $3, $4)
	`, li.taskID, s.cfg.AgentID, content, pipeline.CauseFirstTokenStall); err != nil {
		log.Printf("sidecar %s: stall observation row: %v", s.cfg.AgentID, err)
	}
	if !final {
		return
	}
	// Give-up: the event must be observable beyond the ledger (MAQ-324 AC 3)
	// — one Pipeline note + one operator card, both deduped downstream.
	pipeline.NotifyTaskf(ctx, s.pool, li.taskID,
		"⏱️ First-token stall — %s: the model hung before its first token — no activity for %s after %d drive attempt(s); in-place retries are spent. The pipeline re-dispatches the same round as an infrastructure retry; anything this abandoned leg emits later is ignored. No action needed.",
		pipeline.TaskTitle(ctx, s.pool, li.taskID), bound, attempt)
	s.fileStallCard(ctx, li, attempt, timeout, bound)
}

// fileStallCard claims the ADR-0017 card for this stalled leg. The partial
// unique index (kind, dedup_key) WHERE status='open' is the dedup: a second
// give-up for the same agent while its card is open is a no-op. Resolved by
// the watch itself on recovery, or by any guarded retire (pipeline's
// retireFrozenAgentTx) — a dead leg can never produce its first token.
func (s *SidecarRunner) fileStallCard(ctx context.Context, li legInfo, attempt int, timeout time.Duration, bound string) {
	detail := fmt.Sprintf("first-token stall (MAQ-324): %s drove a prompt, the model never emitted a first token "+
		"(no transcript growth within %s); %d drive attempt(s), in-place retries spent. "+
		"The freeze watchdog respawns never-streamed legs WITHOUT burning a review round (bounded per round: exhaustion stops the task as an explicit infrastructure failure, not Needs Human). "+
		"Recurring cards across -rN respawns on one task = systemic model-endpoint outage for this runner/model.",
		s.cfg.AgentID, bound, attempt)
	meta := fmt.Sprintf(`{"task_id":%q,"runner":%q,"attempts":%d,"timeout_secs":%d}`,
		li.taskID, li.runner, attempt, int(timeout.Seconds()))
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO operator_cards
			(kind, dedup_key, agent_id, agent_handle, tmux_session, tmux_window,
			 window_name, role, runner_type, cwd, detail, metadata)
		VALUES ($1, $2, $2, '', $3, $4, $4, $5, $6, $7, $8, $9::jsonb)
		ON CONFLICT (kind, dedup_key) WHERE status = 'open' DO NOTHING
	`, StallCardKind, s.cfg.AgentID, li.session, li.window, li.role, li.runner, li.cwd, detail, meta); err != nil {
		log.Printf("sidecar %s: stall card: %v", s.cfg.AgentID, err)
	}
}

// resolveStallCards resolves the agent's open stall card — the leg recovered
// (its first token landed) and the card's premise stopped holding.
func (s *SidecarRunner) resolveStallCards(ctx context.Context) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE operator_cards
		SET    status = 'resolved', resolved_by = 'sidecar:first-token-landed', resolved_at = NOW()
		WHERE  kind = $1 AND agent_id = $2 AND status = 'open'
	`, StallCardKind, s.cfg.AgentID)
	if err != nil {
		log.Printf("sidecar %s: stall card resolve: %v", s.cfg.AgentID, err)
		return
	}
	if tag.RowsAffected() > 0 {
		log.Printf("sidecar %s: first token landed — open %s card resolved", s.cfg.AgentID, StallCardKind)
	}
}
