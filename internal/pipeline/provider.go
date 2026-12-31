// Package pipeline implements the ticket-system ↔ maquinista bridge
// (ADR-0005, ADR-0006): intake (ticket-system issues → task rows) and sync
// (Postgres task state transitions → board, with retry). Agents never talk
// to the ticket system directly — the determinism boundary is the tasks
// state machine. Provider-neutral by design: ticket-system specifics live in
// the provider implementation (linear.go for Linear), the core below speaks
// only TicketProvider + canonical Columns.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Column is a canonical pipeline column (ADR-0006): the provider-free name
// stored in ticket_issue_map.pending_state / last_synced_state. Providers
// map these to their own column identifiers via TicketProvider.Columns.
type Column int

const (
	ColInProgress Column = iota
	ColInReview
	ColChangesRequested
	ColNeedsHuman
	ColReadyToMerge
	ColDone
	// ColBacklog is the board's parking lane for a terminal infrastructure
	// failure (MAQ-466). The task is dead but the work is not: the promoter
	// reads Backlog, and the bridge reads Todo, so this is the only column
	// that lets a failed infra card re-enter intake without a hand repair.
	ColBacklog
)

// String returns the canonical column name. These are the stored values, so
// they are stable API: existing rows in ticket_issue_map depend on them.
func (c Column) String() string {
	switch c {
	case ColInProgress:
		return "In Progress"
	case ColInReview:
		return "In Review"
	case ColChangesRequested:
		return "Changes Requested"
	case ColNeedsHuman:
		return "Needs Human"
	case ColReadyToMerge:
		return "Ready to Merge"
	case ColDone:
		return "Done"
	case ColBacklog:
		return "Backlog"
	default:
		return ""
	}
}

// columnFromName resolves a stored canonical name back to its Column.
func columnFromName(name string) (Column, bool) {
	for c := ColInProgress; c <= ColBacklog; c++ {
		if c.String() == name {
			return c, true
		}
	}
	return 0, false
}

// Issue is the slice of a ticket-system issue the bridge needs. Key is the
// human-facing key (e.g. "MAQ-2"); ID is the provider's stable identifier —
// the ticket_issue_map primary key, so the INSERT is the claim.
type Issue struct {
	ID          string
	Key         string
	Title       string
	Description string
	URL         string
	// Priority is the board priority (Linear: 1..4; 0 means "No priority").
	// Intake self-heals a missing priority by claiming at the default and
	// recording that fact on the task (MAQ-434): rejecting the card instead
	// stranded it in Todo with no task, indistinguishable from a dead bridge.
	Priority int
	// UpdatedAt is the provider's last-update stamp for the card. Intake
	// uses it to distinguish a deliberate board move back to Todo (stamped
	// after the mapped task parked) from a card that merely has not been
	// mirrored yet. Zero when a provider does not surface timestamps.
	UpdatedAt time.Time
	// CreatedAt is the provider's creation stamp. Backlog admission uses it
	// for deterministic oldest-first ordering (idle-fill p3, then p1/p2).
	// Zero when a provider does not surface timestamps.
	CreatedAt time.Time
	// Labels carries the issue's label names when the provider surfaces them
	// on intake (ADR-0016 R-01: Linear rides `labels { nodes { name } }` on
	// the existing query; the `repo:<slug>` pointer travels here). Nil for
	// label-free issues and for providers without label intake — the seam
	// (ADR-0006) is otherwise untouched; claim reads it for queue-class
	// routing (MAQ-221: the heal label marks doctor findings).
	Labels []string
}

// PipelineLabelName is the machine-claimable pipeline queue label. Together
// with HealLabelName it marks a card as promotable intake (ADR-0017).
const PipelineLabelName = "pipeline"

// HasLabel reports whether the issue carries a label by name (nil-safe:
// providers without label intake never match).
func (i Issue) HasLabel(name string) bool {
	for _, l := range i.Labels {
		if l == name {
			return true
		}
	}
	return false
}

// RepoSlug returns the `repo:<slug>` pointer carried by the issue's labels
// (ADR-0016). labeled=false means label-free — the deployment repo default.
func (i Issue) RepoSlug() (slug string, labeled bool) {
	return RepoSlugFromLabels(i.Labels)
}

// MachineQueue reports whether the issue carries a machine-claimable queue
// label (`pipeline` or `heal`). Operator and untyped cards are not intake.
func (i Issue) MachineQueue() bool {
	return i.HasLabel(PipelineLabelName) || i.HasLabel(HealLabelName)
}

// ValidateIntakeIssue is the intake validator (MAQ-366/MAQ-434): a card may
// only be claimed when it carries a machine queue label. A missing board
// priority (Linear priority 0/"No priority") is NOT a rejection reason:
// silently refusing those cards left them in Todo with no task forever, the
// exact "Todo + pipeline label, no task" bridge-stall the ops validator
// reports. Intake self-heals the missing priority by claiming at the default
// (claimIssue records an observation + metadata flag), so the card can never
// masquerade as a dead bridge. The error names the missing queue label so the
// intake log is actionable.
func ValidateIntakeIssue(iss Issue) error {
	if !iss.MachineQueue() {
		return fmt.Errorf("card %s is not promotable: missing the `%s` queue label (or `%s`)", iss.Key, PipelineLabelName, HealLabelName)
	}
	return nil
}

// BacklogSpecMinChars is the Backlog readiness floor ADR-0023 inherited from
// the external promoter. It is a parity constant, not a tunable policy: the
// engine is now the one owner of admission readiness (MAQ-482), so widening or
// lowering this changes what the board admits and must be an explicit task.
const BacklogSpecMinChars = 500

// backlogSpecSections is the frozen readiness shape: a Backlog card must carry
// all three sections. Matching is line-based and markdown-tolerant (heading
// markers, emphasis, numbering and a trailing colon are ignored), so the same
// prose passes as a level-2 heading, a bold label, or a numbered list item.
var backlogSpecSections = []string{"problem", "acceptance criteria", "out of scope"}

// ValidateBacklogIssue is the Backlog admission readiness validator
// (MAQ-482). It is the engine-native replacement for the external promoter's
// spec gate: the card must describe a Problem, Acceptance criteria and Out of
// scope, and the description must clear the same ~500-character floor.
// ValidateIntakeIssue stays the Todo queue-label guard; this sibling owns the
// spec opinion so Backlog admission and intake share one engine boundary
// instead of a second, external writer.
func ValidateBacklogIssue(iss Issue) error {
	desc := strings.TrimSpace(iss.Description)
	if desc == "" {
		return fmt.Errorf("card %s has no ready spec: description is empty (needs Problem / Acceptance criteria / Out of scope, at least %d chars)", iss.Key, BacklogSpecMinChars)
	}
	for _, section := range backlogSpecSections {
		if !hasSpecSection(desc, section) {
			return fmt.Errorf("card %s has no ready spec: missing the %q section (needs Problem / Acceptance criteria / Out of scope, at least %d chars)", iss.Key, section, BacklogSpecMinChars)
		}
	}
	if n := utf8.RuneCountInString(desc); n < BacklogSpecMinChars {
		return fmt.Errorf("card %s has no ready spec: description has %d chars, need at least %d (Problem / Acceptance criteria / Out of scope)", iss.Key, n, BacklogSpecMinChars)
	}
	return nil
}

// hasSpecSection reports whether desc has a standalone heading for section.
func hasSpecSection(desc, section string) bool {
	for _, line := range strings.Split(desc, "\n") {
		if normalizeSpecHeading(line) == section {
			return true
		}
	}
	return false
}

// normalizeSpecHeading turns "## 2. Acceptance criteria:" or "**Problem**"
// into its section name, leaving prose and body text alone.
func normalizeSpecHeading(line string) string {
	line = strings.TrimSpace(line)
	line = strings.Trim(line, "#*_` \t:")
	line = strings.TrimSpace(line)
	// Optional ordered-list prefix ("1." / "2)"). Only strip when the prefix
	// is numeric, so a prose line is not mistaken for a section heading.
	if i := strings.IndexAny(line, ".)"); i > 0 {
		prefix := line[:i]
		numeric := true
		for _, r := range prefix {
			if r < '0' || r > '9' {
				numeric = false
				break
			}
		}
		if numeric {
			line = line[i+1:]
		}
	}
	line = strings.TrimSpace(line)
	line = strings.Trim(line, "#*_` \t:")
	return strings.ToLower(strings.Join(strings.Fields(line), " "))
}

// TicketProvider abstracts the ticket/kanban system (ADR-0006). Adding a new
// tracker means one implementation of this interface plus one NewProvider
// case; the core bridge, sync, schema and config never change.
type TicketProvider interface {
	// IntakeIssues returns the issues waiting for the pipeline in teamID —
	// the intake queue (for Linear: workflow state "Todo" + label "pipeline").
	IntakeIssues(ctx context.Context, teamID string) ([]Issue, error)

	// BacklogIssues returns the refill lane (ADR-0023): workflow state
	// "Backlog" + label "pipeline", with priority/readiness decided by the
	// caller. Promotion does not re-read Todo here; claimReady owns that.
	BacklogIssues(ctx context.Context, teamID string) ([]Issue, error)

	// PromoteIssue moves one Backlog card into toState (canonical board state,
	// e.g. "Todo"). It is a board WRITE: the caller (promoteBacklog) owns the
	// audit row, repeat window and capacity decision. Providers that cannot
	// write board state must return ErrUnsupported.
	PromoteIssue(ctx context.Context, issueID, toState string) error

	// Columns resolves canonical columns to provider column IDs for teamID.
	// Canonical columns missing on the board are absent from the map; the
	// sync loop backs off when asked to push one, mirroring a renamed column.
	Columns(ctx context.Context, teamID string) (map[Column]string, error)

	// SetIssueColumn moves an issue to the column with the given provider ID.
	SetIssueColumn(ctx context.Context, issueID, columnID string) error

	// AddIssueLink posts a link (the task's PR URL) onto the issue — for
	// Linear, a comment. Exactly-once delivery is the CALLER's job: the
	// sync loop dedups on ticket_issue_map.pr_url_synced, so the provider
	// implementation must be safe to call again after a failure.
	AddIssueLink(ctx context.Context, issueID, url string) error
}

// ErrUnsupported is returned by an optional provider capability that this
// deployment cannot implement (e.g. a tracker with no board-write API). The
// caller logs it once and keeps the capability off.
var ErrUnsupported = errors.New("pipeline: provider does not support this operation")

// ErrIssueGone is reported by IssueArchivalProbe implementations when the
// issue no longer exists (deleted) — a permanent, unfixable state for any
// writeback targeting it (MAQ-329: drain, never retry).
var ErrIssueGone = errors.New("pipeline: issue gone")

// IssueArchivalProbe is the optional TicketProvider extension powering
// writeback hard-reject classification (MAQ-329). After a writeback failure
// (AddIssueLink), the sync loop asks whether the mapped card can ever accept
// the write, so a permanent rejection is drained instead of retried on every
// tick. The motivating shape: an ARCHIVED Linear card answers "Entity not
// found: Issue" on every mutation while issue(id:) still resolves — readable
// but not writable (MAQ-269: one row retried every 10 s for ~2 days).
// Providers that cannot probe simply don't implement it; the sync loop keeps
// its retry-on-next-tick contract for them.
type IssueArchivalProbe interface {
	// IssueArchived reports whether the issue is archived. ErrIssueGone
	// means the issue does not exist (deleted) — equally unwritable. Any
	// other error is a probe failure (transport, auth) and must NOT be read
	// as an archival verdict: the caller then treats the original write
	// failure as transient and retries.
	IssueArchived(ctx context.Context, issueID string) (bool, error)
}

// IssuePrioritizer is the optional TicketProvider extension powering the
// terminal-infrastructure requeue priority repair (MAQ-489). A failed infra
// stop is mirrored to Backlog so the promoter/intake can retry it; if the
// card carries no board priority it is invisible to both the p1/p2 promoter
// and the p3 idle-fill lane and is shelfware until a human re-ranks it.
// Sync reads the current priority before rewriting it (so a human re-triage
// is preserved) and then floors work with a pushed artifact at p2.
// Providers without a priority API simply don't implement it; sync falls
// back to the priority captured at claim time and, with no writer, leaves
// the card's priority untouched.
type IssuePrioritizer interface {
	// IssuePriority returns the card's current board priority (0 = no
	// priority). An error is a provider/transport failure; the caller falls
	// back to metadata rather than guessing.
	IssuePriority(ctx context.Context, issueID string) (int, error)
	// SetIssuePriority writes the card priority. It is safe to call again
	// after a failure: the sync loop's state bookkeeping makes the requeue
	// retry until both the priority and the column write succeed.
	SetIssuePriority(ctx context.Context, issueID string, priority int) error
}

// OperatorIssue is one card in the operator-queue watcher's snapshot
// (ADR-0017 §2/§4, OC-2): the issue slice plus the board state and the
// timestamps the aging/anomaly grace windows need. It is deliberately
// provider-neutral: the watcher never talks Linear, it asks the provider for
// this shape.
type OperatorIssue struct {
	Issue
	State     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// BoardStateSource is the optional TicketProvider extension powering the G8
// board reconciler (MAQ-483). It returns machine-labelled cards in the open
// board lanes (everything except Done) with their current state, so the
// reconciler can compare the board to the engine's tasks rows. Providers
// without this capability skip reconciliation; the DB remains the source of
// admission truth either way.
type BoardStateSource interface {
	BoardIssues(ctx context.Context, teamID string) ([]OperatorIssue, error)
}

// OperatorQueueSource is the optional TicketProvider extension powering the
// operator-watcher leg (ADR-0017 OC-2). The snapshot must contain (a) every
// Todo issue with its labels, so the anomaly guard can see untyped cards,
// and (b) every operator-labelled issue in any state, so closures reach the
// ledger. Providers without the capability simply skip the watcher — the
// bridge intake is unchanged.
type OperatorQueueSource interface {
	OperatorQueueIssues(ctx context.Context, teamID string) ([]OperatorIssue, error)
}

// IssueCommenter is the optional TicketProvider extension powering the park
// fan-out (MAQ-34): posting a comment onto an issue. Providers that cannot
// comment simply don't implement it; the fan-out probes for the capability
// at runtime (same stance as CommentFetcher).
type IssueCommenter interface {
	// CommentOnIssue posts body as a comment on the issue. Exactly-once
	// delivery is the CALLER's job (the fan-out's episode marker dedups).
	CommentOnIssue(ctx context.Context, issueID, body string) error
}

// IssueComment is the slice of a ticket-system comment the comment verbs
// need (MAQ-11). Author is the best identity the provider exposes — email
// when public, else the display name.
type IssueComment struct {
	ID        string
	IssueID   string
	Body      string
	Author    string
	CreatedAt time.Time
}

// CommentFetcher is the optional TicketProvider extension powering comment
// actions (MAQ-11: approve a ready_to_merge task from a ticket comment).
// Providers that cannot surface comments simply don't implement it; the
// comment-approve pass probes for the capability at runtime.
type CommentFetcher interface {
	// RecentComments returns comments created after `since` on the given
	// issues. Returning a subset (or comments outside the window) is safe —
	// the caller consumes by comment id and ignores what it cannot act on.
	RecentComments(ctx context.Context, issueIDs []string, since time.Time) ([]IssueComment, error)
}

// NewProvider resolves a provider by name (MAQUINISTA_TICKETS_PROVIDER).
// It is the single factory/registry decision from ADR-0006: the native board
// needs the engine's Postgres pool, while the external Linear provider keeps
// its API-key path. A nil pool is refused for native rather than degrading to
// a provider that would panic on its first query.
func NewProvider(name, apiKey string, pool *pgxpool.Pool) (TicketProvider, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "linear"
	}
	switch name {
	case "linear":
		return newLinearProvider(apiKey), nil
	case "native":
		if pool == nil {
			return nil, fmt.Errorf("pipeline: ticket provider %q requires a database pool", name)
		}
		return newNativeProvider(pool), nil
	default:
		return nil, fmt.Errorf("pipeline: unknown ticket provider %q (supported: native, linear)", name)
	}
}
