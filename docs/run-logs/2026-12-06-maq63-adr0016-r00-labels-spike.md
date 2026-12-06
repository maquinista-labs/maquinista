# MAQ-63 — ADR-0016 R-00 spike: labels ride the Linear intake query (verdict: labels OK)

- **Date:** 06/12/2026
- **Task:** [MAQ-63](https://linear.app/brisaai/issue/MAQ-63/adr-0016-r-00-spike-labels-ride-the-linear-intake-query) — "ADR-0016 R-00 — spike: labels ride the Linear intake query"
- **Spec:** `ADRs/0016-repo-generic-pipeline.md` §Rollout, R-00 (landed on main with PR #71 / `b17b540` — the task's start gate)
- **This PR:** run-log only, per the task's own contract — R-00 is a no-code spike ("Out of scope: any provider code change"; AC #2 "no code change at all"). Same house pattern as the MAQ-62 run-log (PR #68): work happens out-of-repo (here: against the live Linear API), maquinista carries the reviewable record.

## Verdict

**Labels ride the intake query. R-00 falsification FAILED → release R-01+ (provider labels, repo registry, per-task worktrees, …) as phased in ADR-0016 §Rollout.** No ADR re-scope, no title/description-prefix fallback.

## The load-bearing assumption

ADR-0016 Decision §1–2 assumes the Linear intake query (`internal/pipeline/linear.go:113-130`, `TodoIssues`) can carry `labels { nodes { name } }` in the node field set **on the same query shape** that already filters `labels: { name: { eq: "pipeline" } }` — without touching the claim primitive (`ticket_issue_map` PK). If false, the repo pointer falls back to a title/description prefix and the ADR is re-scoped.

## Evidence (live workspace, team Maquinista `7ea685b9-02a1-404b-a5e1-0ba776d909e7`, 06/12/2026)

| Proof | Result |
|-------|--------|
| Exact `TodoIssues` query shape, extended field set (`nodes { id identifier title description url labels { nodes { name } } }`), filter unchanged (`team.id eq`, `state.name eq "Todo"`, `labels.name eq "pipeline"`) | **HTTP 200, zero GraphQL errors** — the extended field set rides the same query shape; filter and return field coexist (no Linear 400 of the `String!`-vs-`ID` family documented at `linear.go:120-122`) |
| Same query family (labels filter + extended field set, state constraint dropped) | **10 pipeline-labeled issues** returned with `labels.nodes[].name` populated — e.g. `MAQ-50 ['Feature','pipeline']`, `MAQ-51 ['Improvement','pipeline']`, `MAQ-64/66/67/68/69/70 ['pipeline']`. Multi-label issues prove `nodes` is a real list, not a scalar coercion |
| Todo intake snapshot | Empty at run time (all pipeline tickets claimed/moved) — the 200-with-empty-nodes response itself confirms the query executes cleanly end-to-end |
| Claim primitive untouched | `git diff origin/main -- internal/pipeline/linear.go internal/pipeline/provider.go internal/db/migrations/` is **empty**; whole-branch diff vs `origin/main` is this run-log file only. No commits, no migrations, no code change — AC #2 met by construction |

Reproduction one-liner (against `api.linear.app/graphql`, `Authorization: $MAQUINISTA_TICKETS_API_KEY`):

```graphql
query($t: ID!) { issues(filter: {
    team:   { id:   { eq: $t } },
    state:  { name: { eq: "Todo" } },
    labels: { name: { eq: "pipeline" } }
  }) { nodes { id identifier title description url labels { nodes { name } } } } }
```

## Acceptance criteria disposition

1. **Real-workspace query returns label names alongside the existing fields** — ✅ (table above).
2. **Claim flow / `ticket_issue_map` untouched (no code change at all)** — ✅ (diff vs `origin/main` is docs-only).
3. **Verdict comment on the issue: labels OK → release R-01+** — ✅ posted on MAQ-63 (06/12/2026), with this evidence and the PR link.

## Handoff

- **R-01 next:** `Issue` gains `Labels []string`, Linear query gains `labels { nodes { name } }` (fixture-pinned test, provider_test.go pattern) — unblocked by this verdict.
- Reviewer/merger: this PR is the record; the deliverable is the Linear verdict comment + the evidence above. Zero code to gate by construction.
