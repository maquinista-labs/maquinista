# ADR-0016: Repo-generic pipeline — the target repo becomes task data

- **Status:** Proposed
- **Date:** 2026-12-06
- **Deciders:** repo owner
- **Scope:** `internal/pipeline` (bridge intake, worktree provisioning, merge
  gate profile, merge queue), `internal/pipeline/linear.go` (provider),
  config surface, docs (`arch/pipeline.md`), the run-log state surface
  (`internal/db/migrations`, closure ritual, dashboard/CLI read paths) and
  ops conventions (maquinista-ops ticket authoring). Extends ADR-0005 /
  ADR-0006 / ADR-0013; supersedes nothing.

## Context

The pipeline (ADR-0005) grew up dogfooding on its own repo. From the very
first day the deployment assumption leaked into one global knob: **which repo
a ticket targets is deployment config, not task data**.

- `internal/pipeline/worktree.go:27-41` — `WorktreeRepo()` resolves the repo
  root from `MAQUINISTA_TICKETS_REPO` (global env) or falls back to the git
  root of the orchestrator's own cwd. One value per deployment.
- `internal/pipeline/bridge.go:51` — the bridge bakes that single value into
  its config at startup (`Repo: os.Getenv(WorktreeRepoEnv)`).
- `internal/pipeline/worktree.go:63` (`EnsureIssueWorktree`) provisions every
  claimed ticket as a sibling worktree of that one repo:
  `<repoBase>.<slug>`, branch `<slug>`, base `origin/main` (fallbacks local
  main → remote set → git-symbolic-ref), per `arch/pipeline.md` §worktrees.

Meanwhile everything *downstream of the worktree* is already worktree-relative
and repo-agnostic:

- Merge queue: branch/base are derived from the task worktree itself
  (`internal/pipeline/merge.go:218-229`, `merge.go:703-711`) via
  `defaultBranch` = remote head, `"main"` fallback (`merge.go:237-239`).
- gh legs (`pr view/merge/checks`) run cwd-relative inside the worktree
  (`internal/gh/runner.go:42,51,80,214,252`).
- Review criteria are already per-repo by file convention: `MAQUINISTA.md` at
  the task worktree root, 4000-char cap (`internal/pipeline/reviewcriteria.go:24-26`,
  `arch/pipeline.md` §review criteria).
- Merger soul wording is repo-agnostic ("rebase onto origin/main, gate on
  `gh pr checks`, squash-merge" — `internal/db/migrations/035_seed_pipeline_souls.sql:94`).

Three structural gaps remain, exposed by the first foreign-repo ticket
(MAQ-62, targeting `otaviocarvalho/arapuka`, 06/12/2026):

1. **The ticket carries no repo pointer.** `Issue` (provider seam, ADR-0006)
   is `ID / Key / Title / Description / URL` only
   (`internal/pipeline/provider.go:64-70`); the Linear intake query fetches
   exactly those fields (`internal/pipeline/linear.go:125-129`). The target
  repo can therefore only exist as prose in the description — the MAQ-62
  workaround was a hand-written instruction in a ticket comment
  ("clone FORA do worktree do maquinista").
2. **The merge gate is Go-shaped and deliberately not configurable.**
   `runBuildGate` (`go build ./...`) + `runTestGate` (touched packages) with a
   fixed allowlisted env (`internal/pipeline/mergegate.go:175-260`,
   `gateEnv` :397-417); on a non-Go worktree both legs pass vacuously
   (`arch/pipeline.md` merge-gate section). The header comment states the
   law: "Deliberately no config knob: a gate that could be switched off in
   the deployment would not be a gate" (`mergegate.go:26-27`). A foreign repo
   gets a vacuous green — the review round is the only real gate it sees.
3. **Process evidence has no model for foreign repos.** The closure ritual
   writes a run-log to `docs/run-logs/` and rides the code PR — a ritual that
   assumes the code PR lives here. PR #68 (the MAQ-62 run-log, 06/12) had to
   improvise a filename convention and justify a worktree that "carries no
   code diff by definition": under today's model a foreign task costs TWO
   PRs (deliverable in the target repo + run-log here), and the evidence doc
   duplicates state — verdicts, review rounds, PR URLs — that the database
   already records.

Consequence in production (MAQ-62, observed 06/12/2026): the ticket is claimed,
a maquinista worktree `maq62` is provisioned against the WRONG repo, the
implementor must be re-instructed in prose to clone elsewhere, and at merge
time the queue reads branch/base off the wrong-repo worktree while the PR
lives on another remote — merge legs can park in `pending_approval` and the
final merge falls to a human operator.

The direction this ADR serves is already decided elsewhere: one shared
pipeline deployment with many external clients (ADR-0013, divided into
ADR-0014 Brisar and ADR-0015 Hermes) implies many *target repos*, not one.
Tenant isolation (ADR-0014 P3) may later carve out separate deployments —
that is explicitly NOT this ADR (see Option C and Revisit Triggers).

## Options Considered

| Option | What | Pros | Cons | Effort |
|---|---|---|---|---|
| **A. Repo as task data: issue carries a repo pointer; deployment carries a repo registry** | Extend `Issue` with labels; intake convention `repo:<slug>`; `MAQUINISTA_REPOS` registry maps slug → path (+ default base, gate profile); `EnsureIssueWorktree` provisions the sibling worktree of the TASK's repo; missing pointer defaults to the deployment repo | Machine-checkable; zero-config back-compat (unset = today bit-for-bit); per-repo gate profile rides the same registry; one pipeline, many repos | Provider + bridge + worktree + gate + merge all touched (small, contained); ops convention for ticket authors changes | ~4 dev days |
| **B. Parse repo from ticket body prose** | Formalize the MAQ-62 workaround: a `repo:` line convention parsed from the description | No provider change; trivially fast | Prose contract, silently rots; non-machine-checkable at claim time; wrong-repo worktree still provisioned before the parse is trusted | 0.5 dev day |
| **C. One deployment per repo** | Run N orchestrators, `MAQUINISTA_TICKETS_REPO` set per deployment | Zero code | N bots / N DBs / N tmux servers; fragmented ticket teams and capacity; contradicts the shared-deployment direction of ADR-0013–0015 | 0 (recurring ops tax) |
| **D. Repo registry in Postgres + per-tenant gh credentials** | Repos as DB rows tied to tenants (ADR-0014 P3), per-repo gh creds | The end-state: tenant isolation, credential scoping, per-repo history | Overkill pre-P3; credentials plumbing is P3's job (egress + secrets model); YAGNI guard (ADR-0002) applies to the registry table until a second real tenant demands it | 1.5–2 dev days |

## Decision

**Option A.** The target repo becomes a first-class field of the task,
resolved through a small deployment-level registry. ADR-0005's merge mode,
ADR-0006's provider seam and ADR-0013's shared-deployment contract stay
untouched; this generalizes them.

1. **Provider carries labels.** `Issue` gains `Labels []string`; the Linear
   intake query adds `labels { nodes { name } }` alongside the existing
   fields (canonical `Column` sync already maps names — same mechanism
   family). The provider seam (ADR-0006) keeps other providers unaffected.
2. **Intake convention: `repo:<slug>` label.** The slug identifies the repo
   in the registry. Labels are already the intake filter mechanism (the
   `pipeline` label gates intake, `internal/pipeline/linear.go:127`) — the
   pointer stays in the same family instead of inventing a project-field
   protocol. Deployment repo = the entry with no label required.
3. **Repo registry (config, not DB):** `MAQUINISTA_REPOS` (JSON, inline env
   or file path) — slug → `{ path, base (default "origin/main"), gate }`.
   `gate: "go"` is the default (current build+test legs);
   `gate: "none"` must be **explicit and loud** — setting it logs and writes
   a task observation at claim time, so a per-repo gate opt-out is a visible
   per-task fact, not a silent config flip. This respects the no-kill-switch
   law (`mergegate.go:26-27`): the law bans a *global* off-switch, not a
   deliberate, loudly-logged per-repo profile chosen by the operator.
4. **Worktree provisioning resolves per task.** `EnsureIssueWorktree` takes
   the task's repo path (from the pointer → registry) instead of the global
   `WorktreeRepo()`. The sibling convention is unchanged, now per repo:
   `<foreignRepoBase>.<slug>`. A label present in the ticket but missing
   from the registry = claim refusal → `pending_approval` with a precise
   observation (needs human to add the registry entry) — **never guess**.
   No label = deployment repo default (today's behavior, back-compat).
5. **Merge-leg mismatch guard.** When enqueueing a merge, compare the
   worktree's `origin` URL against the PR's repo (`pr_url`/`gh pr view
   --json baseRefName,headRepository`); mismatch → parked
   `pending_approval` + observation naming both. Cheap insurance for
   mislabeled tickets during the transition; the normal path keeps deriving
   branch/base from the worktree (`merge.go:218-239`), which is already
   correct once the worktree is the right repo.
6. **Ops convention:** maquinista-ops documents the `repo:<slug>` label for
   ticket authors; tickets for the deployment repo stay label-free (the
   common case stays zero-friction).
7. **Run-log placement: Postgres state, not a PR.** The run-log is pipeline
   process evidence — authored and reviewed, but state nonetheless;
   ADR-0005's own law says the DB is the system of record, and the industry
   pattern agrees (CI keeps logs system-side and posts links; see
   References). New `task_run_logs` table (migration, add-only): task FK,
   repo slug, target PR URL, branch, verdict summary, markdown body,
   `created_at`. Capture rides the guarded done-transition — exactly-once,
   same law as EX-06 notifications. Consequences per repo class:
   - **Foreign task: ZERO maquinista PRs.** One deliverable PR in the target
     repo; the bridge is links (PR body references the Linear ticket; the
     ticket carries the verdict). The run-log never becomes a repo artifact.
   - **Native task: DB row is the source of truth; `docs/run-logs/` becomes
     a derived export** riding the (already-existing) code PR, generated via
     `maquinista runlog export` — the greppable archive is kept, no new PR
     ceremony is invented, and row/file cannot drift (file is generated).
   - **Review consumption:** dispatch includes the run-log row in the
     reviewer's context (same channel as `task_context`); verdict
     transitions stay DB-guarded. Evidence review survives as review input.
   - **Read paths:** dashboard task-detail view renders the rows (the
     browsable index — the Zuul log-server analog; hook point for MAQ-58)
     plus `maquinista runlog list/show` for the terminal. Existing
     `docs/run-logs/` files are a frozen archive; no backfill.

Rejected options, one line each:

- **B (prose parsing):** a contract that cannot be validated at claim time
  is how the wrong-repo worktree got provisioned in the first place.
- **C (deployment per repo):** fragmenting the deployment to avoid a
  four-day change is the ops tax recurring forever; kept only as the
  isolation story if ADR-0014 P3 tenant separation lands.
- **D (DB registry now):** right destination, wrong phase — grow into it
  from Option A's resolver seam when P3 credentials/tenancy demand it; the
  resolver interface is built so the registry source can swap config→DB
  without touching call sites.
- **(item 7) Run-log as a maquinista PR** (what PR #68 improvised): doubles
  the PR ceremony for every foreign task and keeps evidence out of the
  system of record.
- **(item 7) Run-log as Linear-only content:** escapes the review gate and
  the dashboard; unqueryable long-form, no per-repo rollups.

## Consequences

- One pipeline deployment serves any number of target repos; MAQ-62-style
  tickets stop needing prose workarounds and human merge legs.
- Ticket authors gain one convention (the `repo:` label); everything else
  about filing is unchanged.
- Foreign repos get an explicit gate profile instead of a vacuous green; the
  maquinista repo's own gate is byte-identical (default `go`).
- Foreign tasks cost exactly ONE PR (the target repo's); everything on the
  maquinista side is DB state, linkable from the ticket and the PR body.
- The run-log moves into the system of record: queryable, TTL-able, rendered
  by the dashboard; `docs/run-logs/` stops growing for foreign work and
  survives only as the native-task archive export.
- Zero-config deployments are unchanged: no `MAQUINISTA_REPOS`, no labels →
  identical behavior to today (verified by R-07's back-compat leg).
- Cost: registry config surface + label plumbing + one state table + one new
  failure mode (unknown-slug refusal), all loudly observable by design.

## Tasks

- **R-00 — spike, falsify the load-bearing assumption (~0.5 h):** verify the
  Linear intake query returns `labels { nodes { name } }` on the same query
  shape (curl the real workspace; provider claim primitive
  `ticket_issue_map` untouched). If labels cannot ride the intake query,
  fall back to title/description prefix and re-scope this ADR.
- **R-01 — provider labels (~0.5 d):** `Issue.Labels` + Linear query
  extension; fixture-pinned test (provider_test.go pattern).
- **R-02 — repo registry (~0.5 d):** parse/validate `MAQUINISTA_REPOS`
  (inline JSON or `@file`); resolve slug → {path, base, gate}; zero-config
  = deployment repo default; unknown slug = typed error.
- **R-03 — per-task worktree provisioning (~0.5 d):** `EnsureIssueWorktree`
  resolves the repo from the task pointer; sibling convention per repo;
  unknown-slug claim → `pending_approval` + observation (never guess);
  label-free = today.
- **R-04 — per-repo gate profile (~1 d):** registry `gate` field drives
  merge-gate legs: `go` (default, current), `none` (explicit, logs + task
  observation at claim). Non-Go worktrees without a profile keep the
  vacuous-pass + loud-log behavior until declared in the registry.
- **R-05 — merge mismatch guard (~0.5 d):** worktree origin vs PR repo
  comparison at enqueue; mismatch → `pending_approval` + observation.
- **R-06 — docs + ops (~0.5 d):** `arch/pipeline.md` (worktree provisioning,
  merge queue, gate profile sections); maquinista-ops skill: ticket
  convention `repo:<slug>`, registry authoring, MAQUINISTA.md per foreign
  repo (review criteria already per-repo).
- **R-07 — dogfood pilot (~0.5 d):** file a foreign-repo ticket (arapuka
  follow-up), prove claim → foreign sibling worktree → PR → merge unattended;
  back-compat leg: existing label-free maquinista tickets behave identically.
- **R-08 — run-log state (~1 d):** migration `NNN_task_run_logs.sql`; row
  capture inside the guarded done-transition (exactly-once);
  `maquinista runlog export/list/show`; dispatch feeds the row to the
  reviewer context; maquinista-ops + `arch/pipeline.md` updated (foreign
  task = one PR, native task = row + export). Re-verify the industry
  pattern references here.

## Effort Estimate

| Item | Effort |
|---|---|
| R-00 spike | 0.5 h |
| R-01 provider | 0.5 d |
| R-02 registry | 0.5 d |
| R-03 worktree | 0.5 d |
| R-04 gate profile | 1 d |
| R-05 merge guard | 0.5 d |
| R-06 docs/ops | 0.5 d |
| R-07 pilot | 0.5 d |
| R-08 run-log state | 1 d |
| **Total** | **~5 dev days** |

**Load-bearing assumption to falsify (R-00):** the Linear intake query can
carry labels on the same query shape without touching the claim primitive
(`ticket_issue_map` PK). Cheap to falsify (one curl); failure mode = title/
description prefix fallback, re-scope.

## Revisit Triggers

- **ADR-0014 P3 tenant isolation lands** → grow the registry into a DB table
  with per-tenant repos + per-tenant gh credentials (Option D; resolver seam
  already isolates the change).
- **A second non-Go repo joins** and needs a real gate → gate profiles
  beyond `go|none` (per-language profiles or per-repo command allowlists).
- **MAQ-61 brisar-bridge files cross-repo tickets at scale** → if label
  authoring becomes the friction point, revisit project-field routing.
- **Linear labels hit their per-team cap or collision pain** → switch the
  pointer family to projects.
- **Dashboard task-detail view slips** (MAQ-58 dependency) → run-log reads
  stay CLI-first; no file-based fallback gets invented.
- **Foreign evidence needs a shareable public link** (outside Linear) →
  evaluate signed dashboard URLs or a Linear attachment export — never a
  return to file-based run-logs.

## References

- `internal/pipeline/worktree.go:27-41,63` — `WorktreeRepo()` global knob +
  sibling provisioning (read 06/12/2026)
- `internal/pipeline/bridge.go:51` — bridge bakes repo at startup
- `internal/pipeline/provider.go:64-70`, `internal/pipeline/linear.go:125-129`
  — `Issue` fields + intake query (no repo pointer today)
- `internal/pipeline/merge.go:218-239,703-711` — worktree-relative branch/base
- `internal/gh/runner.go:42,51,80,214,252` — cwd-relative gh legs
- `internal/pipeline/mergegate.go:26-27,175-260,397-417` — gate legs,
  `gateEnv` allowlist, no-config-knob law
- `internal/pipeline/reviewcriteria.go:24-26` — per-repo `MAQUINISTA.md`
- `internal/db/migrations/035_seed_pipeline_souls.sql:94` — merger soul,
  repo-agnostic wording
- `arch/pipeline.md` — worktrees, merge queue, merge-gate sections
- MAQ-62 (Linear, MAQ team) — first foreign-repo ticket, binding evidence
  (filed + claimed 06/12/2026)
- PR #68 (maquinista-labs/maquinista, branch `maq62`) — the improvised
  foreign-repo run-log that motivated item 7 (read 06/12/2026)
- Industry pattern survey (06/12/2026, session log; stable product docs —
  re-verify URLs during R-08, not silently trusted): GitHub Actions keeps
  workflow logs system-side with ~90-day retention and the repo receives
  only status checks; Zuul publishes job logs to a dedicated log server and
  posts the URL on the change; agent platforms (Devin, Cursor) link the
  session from the PR body; Google SRE (ch. 15) keeps postmortems in a
  central ops system, never the product repo
- **R-08 re-verification (06/12/2026, task MAQ-71):** claims re-proven;
  two URLs moved under the docs' new IA and are pinned here — GitHub
  Actions: logs served system-side per run
  (docs.github.com/en/actions/monitoring-and-troubleshooting-workflows/troubleshooting-workflows);
  the 90-day default-retention statement moved off the old URL (the
  artifacts concept page docs.github.com/en/actions/concepts/workflows-and-actions/workflow-artifacts
  is now a landing stub) — claim holds, pin not stable. Zuul:
  zuul-ci.org/docs/zuul/latest/job-content.html#returning-the-log-url —
  `zuul_return` sets `zuul.log_url`: the log lives on the log server, the
  change carries the URL (the dedicated log-server operator page moved
  under the latest docs tree; mechanism verified). Devin:
  docs.devin.ai (work-with-devin/stacked-prs.md documents PR-linked
  session workflows). Cursor: docs.cursor.com live. Google SRE ch. 15:
  sre.google/sre-book/postmortem-culture/ (postmortems as central,
  blameless written artifacts — never the product repo)
- ADR-0005 (Linear-PR pipeline), ADR-0006 (ticket-provider abstraction),
  ADR-0013/0014/0015 (external clients / shared deployment)
