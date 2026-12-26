// ADR-0031 VG-5: evasion telemetry for the objective completion gates.
//
// The ADR's Revisit Triggers need evidence: are rounds deleting test
// witnesses to pass VG-4, and are pattern-gate retries cycling on the same
// gate? This package records one per-task event per gate interaction — gate
// name, outcome, commit, and the fixer attempt where relevant — in the
// existing task_context ledger. It starts no daemon and changes no task
// state: the pipeline writes the event alongside the transition it already
// makes, and `maquinista verify evasion` aggregates the recent rows into the
// rates the ADR thresholds are defined over.
package telemetry

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// KindGateEvent is the task_context row kind carrying one gate
	// interaction. Content is a JSON Event.
	KindGateEvent = "gate_event"

	// Gate names. The merge-gate legs mirror the pipeline step vocabulary;
	// done is the VG-1 completion veto.
	GateDone             = "done"
	GateBuild            = "build"
	GateTest             = "test"
	GatePseudoAssertion  = "pseudo-assertion"
	GateAssertionRemoval = "assertion-removal"
)

// Outcomes. A gate leg records pass/reject/error when it runs; the routing
// layer then records retry/park/review for the state-machine transition it
// chose. A clear (explicit reviewer/human D4 clear) and a done bypass are
// recorded as bypasses: the gate's finding exists but did not block.
const (
	OutcomePass   = "pass"
	OutcomeReject = "reject"
	OutcomeError  = "error"
	OutcomeRetry  = "retry"
	OutcomePark   = "park"
	OutcomeReview = "review"
	OutcomeBypass = "bypass"
	OutcomeClear  = "clear"
	OutcomeRefuse = "refuse"
)

// Event is one gate interaction. Attempt is the fixer/gate attempt count when
// the routing layer knows it; SHA pins the event to the tree that was judged.
type Event struct {
	Gate    string `json:"gate"`
	Outcome string `json:"outcome"`
	SHA     string `json:"sha,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// Execer is the Exec surface shared by *pgxpool.Pool and pgx.Tx, so a gate
// event can commit atomically with the transition that produced it.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Record appends one gate event to task_context. Recording failures are the
// caller's to decide: the pipeline logs and keeps the transition, because
// telemetry must never make a gate block or a state transition fail.
func Record(ctx context.Context, exec Execer, taskID, agentID string, ev Event) error {
	if taskID == "" {
		return fmt.Errorf("gate event: empty task id")
	}
	if ev.Gate == "" || ev.Outcome == "" {
		return fmt.Errorf("gate event: missing gate or outcome: %+v", ev)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("gate event: marshal: %w", err)
	}
	_, err = exec.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, $3, $4)
	`, taskID, agentID, KindGateEvent, string(raw))
	if err != nil {
		return fmt.Errorf("gate event: insert: %w", err)
	}
	return nil
}

// Counts is the per-gate outcome tally. Interactions is the denominator for
// any rate; the outcome fields are independent buckets.
type Counts struct {
	Interactions int
	Pass         int
	Reject       int
	Error        int
	Retry        int
	Park         int
	Review       int
	Bypass       int
	Clear        int
	Refuse       int
}

// Add files one outcome into the matching bucket.
func (c *Counts) Add(outcome string) {
	c.Interactions++
	switch outcome {
	case OutcomePass:
		c.Pass++
	case OutcomeReject:
		c.Reject++
	case OutcomeError:
		c.Error++
	case OutcomeRetry:
		c.Retry++
	case OutcomePark:
		c.Park++
	case OutcomeReview:
		c.Review++
	case OutcomeBypass:
		c.Bypass++
	case OutcomeClear:
		c.Clear++
	case OutcomeRefuse:
		c.Refuse++
	}
}

// TaskRetry names one task/gate pair whose fixer retry budget has been used,
// so the report can point at cycling rather than only a global count.
type TaskRetry struct {
	TaskID  string
	Gate    string
	Retries int
}

// Report is the recent-task evasion view. Tasks counts distinct tasks with at
// least one gate interaction, not every task in the window. The rate methods
// (Removals, RetryCount, BypassCount) count distinct tasks too, so Percent is
// always a share of the same denominator and can never exceed 100%.
type Report struct {
	Days    int
	Tasks   int
	Total   Counts
	Gates   map[string]*Counts
	Retries []TaskRetry

	removalTasks map[string]struct{}
	retryTasks   map[string]struct{}
	bypassTasks  map[string]struct{}
}

// Querier is the Query surface shared by *pgxpool.Pool (and test fakes).
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Collect aggregates gate_event rows from the last days window.
func Collect(ctx context.Context, q Querier, days int) (Report, error) {
	if days <= 0 {
		days = 7
	}
	r := Report{
		Days:         days,
		Gates:        map[string]*Counts{},
		removalTasks: map[string]struct{}{},
		retryTasks:   map[string]struct{}{},
		bypassTasks:  map[string]struct{}{},
	}
	rows, err := q.Query(ctx, `
		SELECT task_id, content FROM task_context
		WHERE kind = $1 AND created_at >= NOW() - make_interval(days => $2)
		ORDER BY created_at, id
	`, KindGateEvent, days)
	if err != nil {
		return r, err
	}
	defer rows.Close()

	tasks := map[string]struct{}{}
	retries := map[string]map[string]int{}
	for rows.Next() {
		var taskID, content string
		if err := rows.Scan(&taskID, &content); err != nil {
			return r, err
		}
		var ev Event
		if err := json.Unmarshal([]byte(content), &ev); err != nil {
			// A malformed row (e.g. a hand-written legacy row) must not take
			// the whole report down; the valid rows still describe the window.
			continue
		}
		tasks[taskID] = struct{}{}
		if r.Gates[ev.Gate] == nil {
			r.Gates[ev.Gate] = &Counts{}
		}
		r.Gates[ev.Gate].Add(ev.Outcome)
		r.Total.Add(ev.Outcome)
		switch {
		case ev.Gate == GateAssertionRemoval && ev.Outcome == OutcomeReject:
			r.removalTasks[taskID] = struct{}{}
		case ev.Outcome == OutcomeRetry:
			r.retryTasks[taskID] = struct{}{}
		case ev.Outcome == OutcomeBypass || ev.Outcome == OutcomeClear:
			r.bypassTasks[taskID] = struct{}{}
		}
		if ev.Outcome == OutcomeRetry {
			if retries[taskID] == nil {
				retries[taskID] = map[string]int{}
			}
			retries[taskID][ev.Gate]++
		}
	}
	if err := rows.Err(); err != nil {
		return r, err
	}
	r.Tasks = len(tasks)
	for taskID, byGate := range retries {
		for gate, n := range byGate {
			r.Retries = append(r.Retries, TaskRetry{TaskID: taskID, Gate: gate, Retries: n})
		}
	}
	// Stable order for the human report and JSON callers.
	sortRetries(r.Retries)
	return r, nil
}

func sortRetries(rs []TaskRetry) {
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0; j-- {
			a, b := rs[j-1], rs[j]
			if a.Retries > b.Retries || (a.Retries == b.Retries && a.TaskID < b.TaskID) {
				break
			}
			rs[j-1], rs[j] = b, a
		}
	}
}

// Removals is the number of tasks with at least one rejected assertion-removal
// gate run (before any explicit clear).
func (r Report) Removals() int {
	return len(r.removalTasks)
}

// RetryCount is the number of tasks with at least one gate rejection that
// routed the task back to a fixer round — the cycling signal.
func (r Report) RetryCount() int { return len(r.retryTasks) }

// BypassCount is the number of tasks with at least one gate finding that did
// not block: VG-1 silent-success bypasses plus explicit VG-4 clears.
func (r Report) BypassCount() int { return len(r.bypassTasks) }

// Percent renders n as a share of the tasks observed; a report over zero
// tasks is 0%, never a divide-by-zero.
func (r Report) Percent(n int) float64 {
	if r.Tasks == 0 {
		return 0
	}
	return float64(n) * 100 / float64(r.Tasks)
}
