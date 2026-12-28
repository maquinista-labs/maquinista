// Package completion is the host side of the MAQ-303 guest→host completion
// channel (protocol.PortDone 5005): a VM pipeline agent — no NIC, no
// DATABASE_URL (ADR-0014/0021) — signals done by sending ONE JSON envelope
// over vsock; this package turns it into the EXISTING guarded state
// transition instead of a one-off (repo law). ADR-0008 as amended by
// MAQ-303 admits the transport; the verb semantics are unchanged and the
// silent-success escape stays forbidden — the envelope IS the verb.
//
// Two envelope types, two transitions:
//
//	done      → db.MarkDone (the guarded done transition: claim-checked
//	            UPDATE, task_context result row, release; pipeline tasks
//	            re-enter 'review'), optionally recording the envelope's PR
//	            url guarded (never overwrites an existing pr_url);
//	pr_create → enqueue a durable `guest_open_pr` intent on the task
//	            outbox; the drainer (internal/pipeline RunOutboxDrain)
//	            executes `gh pr create` HOST-side in the task worktree —
//	            at-least-once, adopt-first, attempts-capped (arch/outbox.md).
//	            The token never crosses to the guest.
//
// MAQ-491 adds one host-side side effect to the done path: a merger/resolve
// session's proof is the merge proposal, so the handler posts it on the
// task's PR through the injected GhRunner (pipeline.PostMergeProposalComment)
// — the guest never needs GitHub access. The same host helper is also called
// by the merger and resolve verdict passes, so a normal guest session that
// never emits a `done` envelope still gets its proposal posted. The post is
// task-idempotent and its failure is surfaced, never silent.
//
// Exactly-once: the idempotency key is (task, agent id, envelope seq). The
// ledger no-ops duplicate envelopes (lost-ack retries); the DB guards are
// the second belt — MarkDone's claim check, RecordGuestPRURL's
// only-if-empty, and the outbox partial-unique index all no-op a replay
// even if this process restarted with a cold ledger.
//
// The guest is untrusted: every field is length-capped in
// protocol.ParseDoneEnvelope, unknown types are refused, and the serving
// listener (internal/sandbox/firecracker completion.go) caps the line and
// deadlines the connection before any of this runs.
package completion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

// Handler serves completion envelopes for the orchestrator. Safe for
// concurrent use (one listener per live VM; VMs complete independently).
type Handler struct {
	pool *pgxpool.Pool
	gh   pipeline.GhRunner
	seen ledger
}

// NewHandler builds the handler over the daemon's pool. The optional
// GhRunner is the host-side PR transport for the merger/resolve proposal
// comment (MAQ-491); nil keeps the completion channel's original behavior
// (no GitHub access from this process).
func NewHandler(pool *pgxpool.Pool, gh ...pipeline.GhRunner) *Handler {
	h := &Handler{pool: pool, seen: newLedger(maxLedgerKeys)}
	if len(gh) > 0 {
		h.gh = gh[0]
	}
	return h
}

// maxLedgerKeys bounds the dedupe ledger. Entries are ~80 bytes; the cap
// bounds a hostile guest's ability to grow host memory with unique
// (task, seq) spam. FIFO eviction keeps the OLDEST keys — the ones a
// slow-retrying sender is most likely to still replay — and the DB guards
// make an evicted-key replay harmless anyway (every transition here is
// guarded/no-op on replay); the ledger is the fast belt, not the truth.
const maxLedgerKeys = 100_000

// dedupeKey is the exactly-once key: (task, agent id, envelope seq).
type dedupeKey struct {
	task  string
	agent string
	seq   int64
}

// ledger is the process-local exactly-once set with FIFO eviction.
type ledger struct {
	mu    sync.Mutex
	seen  map[dedupeKey]struct{}
	order []dedupeKey
	cap   int
}

func newLedger(cap int) ledger {
	return ledger{seen: make(map[dedupeKey]struct{}), cap: cap}
}

// mark records the key; reports whether it was already present (duplicate).
func (l *ledger) mark(k dedupeKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.seen[k]; ok {
		return true
	}
	if l.cap > 0 && len(l.order) >= l.cap {
		old := l.order[0]
		l.order = l.order[1:]
		delete(l.seen, old)
	}
	l.seen[k] = struct{}{}
	l.order = append(l.order, k)
	return false
}

// HandleLine processes one envelope line from the VM owned by agentID and
// returns the ack line (JSON, no trailing newline — the listener adds it).
// It never panics into the caller's stack and never returns nil.
func (h *Handler) HandleLine(agentID string, line []byte) (ack []byte) {
	env, err := protocol.ParseDoneEnvelope(line)
	if err != nil {
		return refusedAck(fmt.Sprintf("envelope refused: %v", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	key := dedupeKey{task: env.Task, agent: agentID, seq: env.Seq}
	switch env.Type {
	case protocol.EnvelopeDone:
		return h.handleDone(ctx, agentID, env, key)
	case protocol.EnvelopePRCreate:
		return h.handlePRCreate(ctx, agentID, env, key)
	default:
		// ParseDoneEnvelope admits only the two types; unreachable, kept
		// for exhaustiveness.
		return refusedAck(fmt.Sprintf("unknown envelope type %q", env.Type))
	}
}

// taskRow is the pre-read the handler guards on (the request-time
// stale-guard: unknown tasks are refused with an honest ack instead of an
// FK error from deep inside the transition; the caller sees the current
// status so a re-delivery after a completed transition answers with the
// moved-on state).
type taskRow struct {
	status    string
	claimedBy string // '' when unclaimed
	prURL     string // '' when none
}

func (h *Handler) readTask(ctx context.Context, taskID string) (taskRow, error) {
	var r taskRow
	err := h.pool.QueryRow(ctx, `
		SELECT status, COALESCE(claimed_by, ''), COALESCE(pr_url, '')
		FROM tasks WHERE id = $1`, taskID).
		Scan(&r.status, &r.claimedBy, &r.prURL)
	return r, err
}

// handleDone performs the done transition (db.MarkDone — the guarded code
// path shared with scripts/maquinista-done) and records the envelope's PR
// url when carried. The ack reports the task's post-transition status so a
// lost-ack retry (duplicate envelope) still learns where the task landed.
// The dedupe key is consumed only after the guarded transition lands — a
// refused envelope (unknown task or dirty-tree veto) must not swallow a
// corrected retry.
func (h *Handler) handleDone(ctx context.Context, agentID string, env protocol.DoneEnvelope, key dedupeKey) []byte {
	if _, err := h.readTask(ctx, env.Task); err != nil {
		return refusedAck(fmt.Sprintf("task %q: not found", env.Task))
	}
	// MAQ-485: a poisoned PR number is never recordable. Refuse the envelope
	// BEFORE MarkDone and before consuming the dedupe key so the agent can
	// retry with the real URL; silently dropping the bad URL would leave the
	// task complete but its PR unlinked (or worse, link /pull/0).
	if env.PR != "" {
		if err := db.ValidatePRURLNumber(env.PR); err != nil {
			return refusedAck(fmt.Sprintf("invalid pr: %v", err))
		}
	}
	summary := env.Proof
	if env.PR != "" {
		summary += "\nPR: " + env.PR
	}
	if err := db.MarkDone(h.pool, env.Task, agentID, summary); err != nil {
		// ADR-0031 VG-1: a tracked-dirty worktree refuses the done verb. The
		// task is untouched (still claimed, same round); the refusal is
		// returned to the guest AND named in the ADR-0008 nudge. The dedupe
		// key is deliberately NOT consumed so the corrected retry (same seq)
		// processes once the agent commits.
		var refusal *db.DoneRefusedError
		if errors.As(err, &refusal) {
			pipeline.FireDoneRefusalNudge(ctx, h.pool, env.Task, agentID, refusal.DirtyFiles)
			return refusedAck(err.Error())
		}
		log.Printf("completion: done transition failed for %s (agent %s): %v", env.Task, agentID, err)
		return refusedAck(fmt.Sprintf("done transition failed: %v", err))
	}
	if env.PR != "" {
		fired, err := db.RecordGuestPRURL(ctx, h.pool, env.Task, env.PR)
		if err != nil {
			// The completion itself landed; the PR record failing must not
			// turn the ack into a refusal (the agent would retry a done
			// that already fired). Log for the operator; the pipeline's
			// PR-link writeback still reconciles the row (MAQ-318).
			log.Printf("completion: pr record failed for %s: %v", env.Task, err)
		} else if fired {
			notifyGuestPR(ctx, h.pool, env.Task, env.PR, agentID)
		}
	}
	// MAQ-491: a merger/resolve session's done envelope carries the merge
	// proposal as its proof. Post it on the PR from the HOST — the guest has
	// no GitHub credential. Runs BEFORE the dedupe key is consumed so a lost
	// ack / failed post can heal on the same-seq retry; the comment marker
	// makes the replay a no-op. The done transition has already landed, so a
	// post failure is surfaced (logged + Pipeline note), never a refusal.
	// The result-row check keeps a wrong-agent envelope (MarkDone no-op) from
	// posting a proposal for a transition it did not own; a replayed envelope
	// still finds the row the original transition wrote.
	if h.doneLanded(ctx, env.Task, agentID) {
		pipeline.PostMergeProposalComment(ctx, h.pool, h.gh, env.Task, agentID, env.Proof)
	}
	if h.seen.mark(key) {
		return mustJSON(protocol.DoneAck{OK: true, Duplicate: true})
	}
	row, err := h.readTask(ctx, env.Task)
	if err != nil {
		return mustJSON(protocol.DoneAck{OK: true})
	}
	return mustJSON(protocol.DoneAck{OK: true, Status: row.status, PR: row.prURL})
}

// doneLanded reports whether this agent's done transition wrote its result
// row (now or on the original delivery a replay is retrying). A wrong-agent
// envelope no-ops MarkDone and must not trigger side effects that belong to
// the task's actual completion.
func (h *Handler) doneLanded(ctx context.Context, taskID, agentID string) bool {
	var ok bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND agent_id = $2 AND kind = 'result'
		)`, taskID, agentID).Scan(&ok); err != nil {
		log.Printf("completion: result-row check for %s (agent %s): %v", taskID, agentID, err)
		return false
	}
	return ok
}

// handlePRCreate enqueues the durable guest_open_pr intent. Queueing, not
// executing: the drainer owns the gh call (host token, worktree,
// adopt-first retry, attempts escape). A task that already records a PR is
// answered ok with the existing url — nothing owed. Dedupe marks only past
// the existence pre-check (same rule as handleDone).
func (h *Handler) handlePRCreate(ctx context.Context, agentID string, env protocol.DoneEnvelope, key dedupeKey) []byte {
	row, err := h.readTask(ctx, env.Task)
	if err != nil {
		return refusedAck(fmt.Sprintf("task %q: not found", env.Task))
	}
	if h.seen.mark(key) {
		return mustJSON(protocol.DoneAck{OK: true, Duplicate: true})
	}
	if row.prURL != "" {
		return mustJSON(protocol.DoneAck{OK: true, Status: row.status, PR: row.prURL})
	}
	payload, err := json.Marshal(db.GuestPROptions{Title: env.Title, Body: env.Body})
	if err != nil {
		return refusedAck(fmt.Sprintf("payload: %v", err))
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return refusedAck(fmt.Sprintf("queue tx: %v", err))
	}
	if err := db.EnqueueOutboxIntentPayload(ctx, tx, env.Task, pipeline.OutboxKindGuestOpenPr, payload); err != nil {
		tx.Rollback(ctx)
		return refusedAck(fmt.Sprintf("queue intent: %v", err))
	}
	if err := tx.Commit(ctx); err != nil {
		return refusedAck(fmt.Sprintf("queue commit: %v", err))
	}
	log.Printf("completion: queued guest_open_pr for %s (agent %s)", env.Task, agentID)
	return mustJSON(protocol.DoneAck{OK: true, Status: row.status})
}

// guestPROptions rides the intent payload as db.GuestPROptions: the
// envelope's optional pr_create title/body, stored on the intent row and
// honored by the drainer branch.

func refusedAck(err string) []byte {
	return mustJSON(protocol.DoneAck{OK: false, Error: err})
}

func mustJSON(a protocol.DoneAck) []byte {
	b, err := json.Marshal(a)
	if err != nil {
		// DoneAck is a flat struct of scalars; marshal cannot fail. A
		// defensive fallback keeps the contract (never nil) honest.
		return []byte(`{"ok":false,"error":"ack marshal failed"}`)
	}
	return b
}

// notifyGuestPR is the PR-opened notification for guest-carried PRs —
// pipeline.NotifyTaskf (the task-stamped seam, MAQ-37) so the note lands on
// the same surfaces as every other PR-opened event. The wording says the
// claim is still held: the done envelope completes the task, this note does
// not.
func notifyGuestPR(ctx context.Context, pool *pgxpool.Pool, taskID, url, agentID string) {
	pipeline.NotifyTaskf(ctx, pool, taskID,
		"📤 PR opened — %s: guest agent recorded it (vsock completion channel, %s) — task completes when the done envelope lands.\n🔗 PR: %s",
		pipeline.TaskTitle(ctx, pool, taskID), agentID, url)
}
