// Package sidecar is the per-agent supervisor from plans/reference/maquinista-v2.md §7.
//
// A SidecarRunner owns two things for exactly one agent:
//   - the pty driver: consumes agent_inbox rows, pipes content into the pty,
//     acks or fails the row based on the driver's return.
//   - the JSONL transcript tail: observes the runner's output, and inserts one
//     agent_outbox row per completed assistant response.
//
// Both concerns used to live in separate processes (the bot's in-process
// bridge from task 1.6 and the monitor from task 1.5). A sidecar collapses
// them into a single goroutine per live agent so claim/lease state stays
// coherent across crash and restart (a crashed sidecar leaves rows in
// 'processing'; lease expiry on the next tick reclaims them exactly once).
//
// The monitor's standalone process is kept for parity-validation during the
// task-1.5 ↔ task-1.7 rollout; task 1.9 retires it.
package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
)

// activeInbox tracks the inbox row currently being driven to the PTY so that
// outbox rows appended by consumeTranscript carry the correct in_reply_to
// foreign key. The relay uses this to fan out responses to the origin channel
// (e.g. Telegram) even for agents that have no topic_agent_bindings.
type activeInbox struct {
	mu sync.RWMutex
	id *uuid.UUID
}

// PtyDriver pipes `text` into the agent's interactive pty. The input is a
// full user turn; the driver is responsible for chunking large inputs and
// appending an Enter keystroke.
type PtyDriver interface {
	Drive(ctx context.Context, text string) error
}

// PtyDriverFunc adapts a function to PtyDriver.
type PtyDriverFunc func(ctx context.Context, text string) error

func (f PtyDriverFunc) Drive(ctx context.Context, text string) error { return f(ctx, text) }

// TranscriptEvent is one observed turn emitted by the runner. Only assistant
// text + thinking entries become outbox rows (matching task 1.5's gate so
// parity is byte-for-byte).
type TranscriptEvent struct {
	Role    string // 'assistant' | 'user' | …
	Kind    string // 'text' | 'thinking' | 'tool_use' | 'tool_result'
	Text    string
	TurnEnd bool // true on the final assistant event of a turn
}

// TranscriptTailer streams observed transcript events until ctx is cancelled
// or the tailer errors. Closes ch on exit.
type TranscriptTailer interface {
	Tail(ctx context.Context, ch chan<- TranscriptEvent) error
}

// Config bundles sidecar knobs.
type Config struct {
	AgentID  string
	WorkerID string
	Lease    time.Duration
	Poll     time.Duration
	// FirstTokenTimeout is the LLM-boundary first-token bound (MAQ-324):
	// after driving a prompt into a task-scoped agent, the sidecar watches
	// the transcript watermark this long and repairs a hung model call in
	// place (ESC cancel + same-prompt re-drive). 0 disables the watch.
	FirstTokenTimeout time.Duration
	// FirstTokenRetries is how many consecutive stalled windows the watch
	// repairs in place before giving up to the freeze watchdog (and filing
	// the stall events). See firsttoken.go.
	FirstTokenRetries int
	// SubmitConfirmTimeout bounds the drive-path report that the first
	// submit actually started the turn: transcript growth must be observed
	// within this window after the drive's submit phase (MAQ-342). 0
	// disables the confirmation probe; the first-token watch still owns the
	// recovery.
	SubmitConfirmTimeout time.Duration
	// OnClaim is called just after an inbox row is claimed and before it is
	// driven to the PTY. The monitor's OutboxSink reads this mapping to stamp
	// in_reply_to on outbox rows so the relay can route responses back to
	// the origin Telegram topic. Optional.
	OnClaim func(agentID, inboxID string)
}

// DefaultConfig returns production defaults. The first-token watch bounds
// come from the shared env pair so one line tunes every sidecar.
func DefaultConfig(agentID string) Config {
	timeout, retries := FirstTokenWatchFromEnv()
	return Config{
		AgentID:              agentID,
		WorkerID:             fmt.Sprintf("sidecar-%s-%s", agentID, uuid.New().String()[:8]),
		Lease:                5 * time.Minute,
		Poll:                 10 * time.Second,
		FirstTokenTimeout:    timeout,
		FirstTokenRetries:    retries,
		SubmitConfirmTimeout: SubmitConfirmFromEnv(),
	}
}

// SidecarRunner drives one agent's inbox/outbox loop.
type SidecarRunner struct {
	pool    *pgxpool.Pool
	cfg     Config
	driver  PtyDriver
	tailer  TranscriptTailer
	current activeInbox // last inbox row driven; stamped on outbox rows
}

// New constructs a sidecar. Both driver and tailer are required.
func New(pool *pgxpool.Pool, cfg Config, driver PtyDriver, tailer TranscriptTailer) *SidecarRunner {
	return &SidecarRunner{pool: pool, cfg: cfg, driver: driver, tailer: tailer}
}

// Run blocks until ctx is cancelled. Spawns the transcript tailer as a
// goroutine and drives the inbox claim/drive/ack loop on the main goroutine.
func (s *SidecarRunner) Run(ctx context.Context) error {
	if s.driver == nil || s.tailer == nil {
		return errors.New("sidecar: driver and tailer required")
	}

	events := make(chan TranscriptEvent, 32)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := s.tailer.Tail(ctx, events); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("sidecar %s: tailer: %v", s.cfg.AgentID, err)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		s.consumeTranscript(ctx, events)
	}()

	inboxErr := s.runInboxLoop(ctx)
	wg.Wait()
	return inboxErr
}

func (s *SidecarRunner) runInboxLoop(ctx context.Context) error {
	// A dedicated raw LISTEN connection (not a pool slot) owned by
	// db.NotifyLoop. It reconnects if PostgreSQL terminates the backend, and
	// exits only when this sidecar's ctx is cancelled (agent retired /
	// daemon shutdown).
	return db.NotifyLoop{
		ConnConfig: s.pool.Config().ConnConfig,
		Channels:   []string{"agent_inbox_new"},
		Poll:       s.cfg.Poll,
		Drain: func(ctx context.Context) {
			// Drain all eligible rows for this agent.
			for {
				processed, perr := s.processOneInbox(ctx)
				if perr != nil {
					log.Printf("sidecar %s: inbox: %v", s.cfg.AgentID, perr)
					break
				}
				if !processed {
					break
				}
			}
		},
	}.Run(ctx)
}

func (s *SidecarRunner) processOneInbox(ctx context.Context) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	rows, err := mailbox.ClaimInbox(ctx, tx, s.cfg.AgentID, s.cfg.WorkerID, s.cfg.Lease, 1)
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	row := rows[0]

	// Record the active inbox row before driving so that any outbox rows
	// appended by consumeTranscript during this turn carry the correct
	// in_reply_to. The relay needs this to fan out responses to the origin
	// Telegram chat for agents without topic_agent_bindings.
	s.current.mu.Lock()
	id := row.ID
	s.current.id = &id
	s.current.mu.Unlock()

	// Notify the caller (e.g. OutboxSink via activeInboxMap) which inbox row
	// is now in flight. Must happen before Drive so any outbox rows written
	// during the turn carry the correct in_reply_to.
	if s.cfg.OnClaim != nil {
		s.cfg.OnClaim(s.cfg.AgentID, row.ID.String())
	}

	text := inboxPromptText(row)
	// MAQ-324: capture the transcript watermark BEFORE the drive, so the
	// first-token watch can tell "the model responded" (any watermark
	// advance — including one racing the drive) from "hung before the first
	// token" (no advance within the bound).
	baseline := s.transcriptWatermark(ctx)
	driveErr := s.driver.Drive(ctx, text)
	driveEnded := time.Now()

	// MAQ-342: a parked prompt is known NOW, not after a window. Put the
	// named event on the ledger before the row retries so the leg cannot sit
	// silent until the freeze watchdog. Done outside the fail/ack tx: the
	// event must persist even if the inbox transition loses a race, and the
	// notification helper takes its own connection.
	if driveErr != nil {
		var parked *SubmitParkedError
		if errors.As(driveErr, &parked) {
			s.recordSubmitParked(ctx, parked, row.Attempts)
		}
	}

	tx2, err := s.pool.Begin(ctx)
	if err != nil {
		return true, err
	}
	defer tx2.Rollback(ctx)
	if driveErr != nil {
		if ferr := mailbox.FailInbox(ctx, tx2, row.ID, driveErr.Error()); ferr != nil {
			return true, ferr
		}
	} else if aerr := mailbox.AckInbox(ctx, tx2, row.ID); aerr != nil {
		log.Printf("sidecar %s: ack %s: %v", s.cfg.AgentID, row.ID, aerr)
	}
	if err := tx2.Commit(ctx); err != nil {
		return true, err
	}
	// First-token watch (MAQ-324) runs AFTER the ack commit: the row is done
	// (the lease question is settled), and the watch — which may re-drive the
	// same prompt after an ESC cancel — serializes against the next claim
	// simply by blocking this sidecar's inbox loop for its duration.
	if driveErr == nil {
		// MAQ-342: measure the submit before the (much longer) first-token
		// window. A VM drive whose Enter was lost never grows the transcript.
		s.reportSubmitGrowth(ctx, baseline, driveEnded)
		s.watchFirstToken(ctx, text, baseline)
	}
	return true, nil
}

func (s *SidecarRunner) consumeTranscript(ctx context.Context, events <-chan TranscriptEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			if ev.Role != "assistant" {
				continue
			}
			if ev.Kind != "text" && ev.Kind != "thinking" {
				continue
			}
			if ev.Text == "" {
				continue
			}
			s.appendOutbox(ctx, ev)
		}
	}
}

func (s *SidecarRunner) appendOutbox(ctx context.Context, ev TranscriptEvent) {
	content, err := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Role string `json:"role,omitempty"`
	}{Type: "text", Text: ev.Text, Role: ev.Role})
	if err != nil {
		return
	}

	// Snapshot the active inbox id under the read lock. This stamps the
	// outbox row with the inbox message that triggered this response so the
	// relay can route replies back to the origin Telegram chat.
	s.current.mu.RLock()
	inReplyTo := s.current.id
	s.current.mu.RUnlock()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		log.Printf("sidecar %s: outbox begin: %v", s.cfg.AgentID, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := mailbox.AppendOutbox(ctx, tx, mailbox.OutboxMessage{
		AgentID:   s.cfg.AgentID,
		InReplyTo: inReplyTo,
		Content:   content,
	}); err != nil {
		log.Printf("sidecar %s: outbox append: %v", s.cfg.AgentID, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		log.Printf("sidecar %s: outbox commit: %v", s.cfg.AgentID, err)
	}
}

func extractInboxText(content []byte) string {
	var body struct {
		Text  string `json:"text"`
		Parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(content, &body); err != nil {
		return string(content)
	}
	if body.Text != "" {
		return body.Text
	}
	for _, p := range body.Parts {
		if p.Type == "text" && p.Text != "" {
			return p.Text
		}
	}
	return string(content)
}

// CoordinatorAgentID is the one persistent intake agent seeded by migration
// 064. Its prompt contract reads the origin header below to stamp tasks:
// the LLM cannot reconstruct a Telegram chat/thread or inbox UUID from the
// message text alone.
const CoordinatorAgentID = "coordinator"

// inboxPromptText prefixes the origin envelope for the coordinator only, and
// only for a real user ask carrying an origin channel. The thread is optional
// because dashboard asks have no Telegram thread; the inbox id is still the
// idempotency key, so dropping the envelope there would create duplicate
// tasks on a retried ask. Other agents keep the historical text-only drive
// (the envelope is intake metadata, not an A2A protocol directive — ADR-0018
// D1 still governs routed content). System/catch-up rows (resume, task
// scheduler) and relayed A2A messages must not look like asks: their content
// is already the prompt, not a chat ask to classify.
func inboxPromptText(row mailbox.InboxRow) string {
	text := extractInboxText(row.Content)
	if row.AgentID != CoordinatorAgentID || row.FromKind != "user" {
		return text
	}
	if row.OriginChannel == nil || *row.OriginChannel == "" {
		return text
	}
	channel := *row.OriginChannel
	threadID := ""
	if row.OriginThreadID != nil {
		threadID = *row.OriginThreadID
	}
	chatID := ""
	if row.OriginChatID != nil {
		chatID = fmt.Sprintf("%d", *row.OriginChatID)
	}
	envelope := fmt.Sprintf(
		"[origin: channel=%s chat_id=%s thread_id=%s inbox_id=%s]",
		channel, chatID, threadID, row.ID.String())
	return envelope + "\n\n" + text
}
