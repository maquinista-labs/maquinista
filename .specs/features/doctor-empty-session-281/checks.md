# MAQ-281 doctor card (empty session_id, pane maquinista:@214) — checks

Run: `make vet && go build ./... && MAQUINISTA_SKIP_DOCKER_TESTS=1 go test ./...`
in worktree `/home/barceloneta/code/maquinista.maq281`, branch `maq281`,
HEAD `670e628`; DB proofs are psql one-liners against the live
`maquinistadb` (`$DATABASE_URL`), read-only SELECTs — no manual state flips
anywhere.

## Premise gone (the finding no longer holds)

- [x] Card subject row left the live set:
      `SELECT status, session_id, last_seen FROM agents WHERE id='healer-56bc2239-2eb7-4455-a3a5-4e141fd059fd-r2'`
      → `dead | NULL | 14:40:06+01`; pane `maquinista:@214` absent from
      `tmux list-windows`.
- [x] The doctor resolved the card itself, gone arm:
      `SELECT status, resolved_by, resolved_at FROM operator_cards WHERE dedup_key='healer-56bc2239-2eb7-4455-a3a5-4e141fd059fd-r2'`
      → `resolved | doctor:agent-gone | 2026-12-07 14:41:09.073509+01`.
- [x] Live set is clean right now:
      `SELECT count(*) FROM agents WHERE status IN ('running','idle','working','spawning') AND (session_id IS NULL OR session_id='')`
      → `0`.

## Sanctioned path healed the chain (no manual binding)

- [x] Successor rows of the card's task bound sessions through the normal
      re-spawn loop:
      `SELECT id, status, session_id FROM agents WHERE task_id='56bc2239-2eb7-4455-a3a5-4e141fd059fd' ORDER BY started_at`
      → r1 `dead/NULL`, r2 `dead/NULL` (the incident cohort, pre-restart
      wave), r3 `dead/01a250bb-…`, r4 `dead/bound` — every post-restart
      spawn bound within seconds. The empty-session class did not recur.
- [x] This healer's own row went through the same sanctioned path and bound:
      `healer-c638ef80-cca1-4b79-8b46-8e29652cf850-r3`, session
      `01a250dc-2af7-749f-828c-776b83d18f9e` (proof the spawn env gate
      works at HEAD).
- [x] No manual state patch was applied to any row by this healer: the only
      writes are `task_context` observation inserts and this spec/PR.

## Timeline evidence (root cause: pre-restart boot runtime state, not HEAD)

- [x] Card's subject r2 spawned 14:30:00 — inside the broken pre-restart
      wave documented by the merged MAQ-282 dossier (PR #93, `7c27438`):
      wave-1 spawns 14:14–14:35 all unbound, daemon restart 14:36, wave-2
      14:42+ all bound. Same root cause, same resolution: runtime state of
      the previous boot, not a code defect at HEAD.
- [x] pi binding is transcript discovery, not the claude hook — the card
      body's mechanism paragraph does not apply to this deployment
      (`MAQUINISTA_DEFAULT_RUNNER=pi`; `internal/monitor/source_pi.go`
      hookless-discovery header). Already corrected upstream by PR #93;
      cited, not re-derived.

## Adjacent defect flagged, not fixed (out of scope)

- [x] Stale `internal/soul` tests at HEAD reproduce in isolation on a fresh
      container:
      `go test -count=1 -run 'TestMigration035_Seed|TestMigration046_A2AEnvelopeSeeded' ./internal/soul/`
      →
      `pipeline templates = 6, want 5` (`pipeline_souls_test.go:86`;
      migration 048 seeds `pipeline-healer`, the test list at lines 15–21
      was not updated) and
      `template pipeline-healer: empty a2a_envelope after migration`
      (`envelope_test.go:89`; 048's INSERT omits the column that 046 makes
      mandatory for every template). Also red at `origin/main` — no
      `internal/soul` changes upstream. Recorded in task_context as its own
      finding with the exact fix shape (test list + new 049 backfill
      migration).
- [x] Transient `assertNoGateLeak` flake observed (shared `/tmp`:
      `mergegate_test.go` leak glob catches a sibling's live
      `maquinista-gateclone-*` tree mid-run); passed on rerun. Noted for
      the same future finding as the shared-box interference class.

## HEAD is green under the documented skip switch (no code change shipped)

Ran in this worktree at HEAD `670e628` with
`MAQUINISTA_SKIP_DOCKER_TESTS=1` (project-documented switch,
`internal/dbtest.PgContainer`: "Tests are skipped (not failed) when Docker
is unavailable…"). Container-backed suites stay red-for-infra on this box
while the sibling-healer stampede churns container-per-test Postgres
(dockerd congestion documented in the same file); the merged MAQ-282
checks.md used and disclosed the identical proof.

- [x] `make vet` exits 0.
- [x] `go build ./...` exits 0.
- [x] `MAQUINISTA_SKIP_DOCKER_TESTS=1 go test ./...` exits 0 (isolated
      reruns of every package that flaked under the stampede —
      `internal/dashboard`, `internal/pipeline` — pass standalone; the only
      container-backed red is the stale `internal/soul` pair flagged
      above).

## Handoff hygiene

- [x] Task context carries the observations (premise check, adjacent
      findings, completion route) for downstream tasks.
- [ ] PR `[MAQ-281] Doctor card MAQ-281: empty-session finding verified
      self-resolved (no-op remediation dossier)` opened with `## What?` /
      `## Why?` sections; `tasks set-pr` + `tasks mark-review` recorded;
      `maquinista-done` (skip switch) releases the healer row so review
      dispatch takes over.
