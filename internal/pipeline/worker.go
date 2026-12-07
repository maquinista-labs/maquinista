package pipeline

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// WorkerSoulTemplate is the soul template the task-scheduler clones per
// implementor agent (EX-07; seeded by migration 035 alongside the reviewer,
// arbiter, fixer and merger souls).
const WorkerSoulTemplate = "pipeline-worker"

// HealerRole is the agents.role — and the tasks.metadata `role` value the
// bridge writes on heal-labeled claims (MAQ-221) — for scheduler-spawned
// heal tasks. DispatchOne's metadata override picks it up with no
// scheduler change.
const HealerRole = "healer"

// HealerSoulTemplate is the soul template cloned for healer agents, seeded
// by migration 048: small-scope pipeline-health remediation from doctor
// findings, EX-07 conventions with the suicide guard made absolute.
const HealerSoulTemplate = "pipeline-healer"

// SoulTemplateForRole maps a task's dispatch role to its soul template.
// implementor keeps the historical pipeline-worker name (the role came
// later than the soul); healer has a dedicated soul; unknown roles fall
// back to the worker template — spawning cheap is better than spawning
// nowhere.
func SoulTemplateForRole(role string) string {
	switch role {
	case HealerRole:
		return HealerSoulTemplate
	default:
		return WorkerSoulTemplate
	}
}

// WorkerRole is the default agents.role for scheduler-spawned implementors.
// tasks.metadata->>'role' overrides it (taskscheduler.DispatchOne).
const WorkerRole = "implementor"

// CompletionRolesSQL is the SQL IN-list of scheduler worker roles the
// end-of-turn lifecycle applies to: `maquinista tasks release`, the
// stuck-worker self-heal on a uq_agents_task_live reviewer-spawn failure
// (dispatch.go), the ADR-0008 turn-end nudge, and the orphan sweep. The
// heal queue (MAQ-221) minted healer as a peer of implementor; any
// end-of-turn transition that retires or nudges only the implementor
// wedges a heal task in 'review' forever — the live healer row blocks
// every reviewer spawn on uq_agents_task_live while the self-heal reads
// the blocker as "reviewer/fixer row — not ours" and merely retries.
const CompletionRolesSQL = "'" + WorkerRole + "', '" + HealerRole + "'"

// MintWorkerID mints <role>-<taskID>[-rN] ids for scheduler agents — same
// shape as dispatch's reviewer mint, exported so the cmd-side EnsureAgent
// adapter can use it without a cross-package dependency.
func MintWorkerID(ctx context.Context, pool *pgxpool.Pool, role, taskID string) (string, error) {
	return mintAgentID(ctx, pool, role, taskID)
}

// ResolveSoulExec resolves the dispatch role's soul template frozen exec
// contract (extras.default_runner + reasoning_class → runner override,
// model). Empty strings mean "use cfg.DefaultRunner" — agentspawn.SpawnFresh
// already implements that fallback, and ResolveSoulExec never fails on a
// missing key, only on pool/template-read errors.
func ResolveSoulExec(ctx context.Context, pool *pgxpool.Pool, role string) (runnerOverride, model string, err error) {
	return resolveTemplateExecFor(ctx, pool, SoulTemplateForRole(role))
}
