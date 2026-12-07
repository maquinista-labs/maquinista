# MAQ-285 doctor card (empty session_id, pane maquinista:@218) — checks

Run: `make vet && go build ./... && go test ./...` in worktree
`/home/barceloneta/code/maquinista.maq285`, branch `maq285`, HEAD at
`origin/main` = `de12130` (post PR #91 merge); DB proofs are psql one-liners
against the live `maquinistadb` (`$DATABASE_URL`), read-only SELECTs — no
manual state flips anywhere.

## Premise gone (the finding no longer holds)

- [x] Card subject row left the live set:
      `SELECT status, session_id, started_at, last_seen FROM agents WHERE id='healer-eb888f0f-d0a4-40fb-9a31-a17dd25e6530'`
      → `dead | (empty) | 14:35:00.214885+01 | 14:45:08.728183+01`; pane
      `maquinista:@218` absent from `tmux list-panes -a` (exit 1); the only
      surviving window of the chain is r3's, in session `maquinista-e2e`.
- [x] The doctor resolved the card itself, gone arm:
      `SELECT status, resolved_by, resolved_at FROM operator_cards WHERE dedup_key='healer-eb888f0f-d0a4-40fb-9a31-a17dd25e6530'`
      → `resolved | doctor:agent-gone | 2026-12-07 14:46:04.711254+01`
      (card #284, filed 14:41:04.713302+01). Matches
      `internal/doctor/doctor.go:399-404` ("a dead row's empty session is
      not a live failure").
- [x] Live set is clean right now:
      `SELECT count(*) FROM agents WHERE status IN ('running','idle','working','spawning') AND (session_id IS NULL OR session_id='')`
      → `0`.

## The black hole was real but self-closed (spawn-failure evidence)

- [x] The r1 prompt was never delivered — no inbox row at all:
      `SELECT count(*) FROM agent_inbox WHERE agent_id='healer-eb888f0f-…'`
      → `0`; same for `agent_outbox` → `0`. Consistent with the card body
      ("the monitor cannot locate a transcript for this agent — zero outbox
      rows, zero errors anywhere") and with the wave-1 pre-restart spawn
      class (r1 started 14:35:00; daemon restart 14:36:01, MAQ-282 dossier
      PR #93).
- [x] Watchdog retired the frozen r1 (task_context observation 14:45:08:
      "no outbox activity for 30m0s past the 10m0s spawn grace … auto-
      retired, claim requeues"), and the sanctioned re-spawn bound sessions:
      `SELECT id, status, session_id FROM agents WHERE task_id='eb888f0f-d0a4-40fb-9a31-a17dd25e6530' ORDER BY started_at`
      → r1 `dead | (empty)` (the incident), r2 `dead |
      01a250c0-8987-71ae-b878-ecf08eaef826`, r3 `stopped |
      01a250dc-eabf-77f9-9ef3-fd7ea21a8a1c`. The empty-session class did
      not recur after the restart.

## The card's prescribed action is moot (nothing to re-spawn or bind)

- [x] The zombie's underlying task is finished and merged through the
      sanctioned chain:
      `SELECT status, pr_state FROM tasks WHERE id='eb888f0f-d0a4-40fb-9a31-a17dd25e6530'`
      → `done | merged` (that task is itself the MAQ-278 doctor card,
      healed by this same cohort). Re-spawning the r1 pane would duplicate
      merged work; manually binding its session is forbidden by the card
      ("Doctor must NOT auto-repair this").
- [x] No manual state patch was applied to any row by this fix round: the
      only writes are `task_context` observation inserts and this
      spec/PR/branch.

## HEAD is green — full suite, no skip switch (supersedes r2/r3 gate notes)

The r2/r3 context rows planned around a red `internal/soul` pair with the
documented `MAQUINISTA_SKIP_DOCKER_TESTS` skip switch. That blocker is gone:
PR #91 merged at `de12130` (migration 049 backfills the healer
`a2a_envelope`; `TestMigration035_Seed` updated), and this branch is exactly
`origin/main` = `de12130`. Re-ran the gate without any skip switch:

- [x] `make vet` exits 0.
- [x] `go build ./...` exits 0.
- [x] `go test ./...` exits 0 — 46 packages `ok`, zero FAIL lines
      (including `internal/soul`, previously the cohort blocker).

## Deliverable artifacts (the round-1 review findings, resolved)

- [x] Spec dossier exists: `.specs/features/doctor-empty-session-285/`
      (`plan.md` + `checks.md`, this file).
- [x] Implementation commit exists on `maq285`
      (`git log origin/main..HEAD` non-empty).
- [x] Branch pushed: `git ls-remote origin maq285` non-empty.
- [x] PR opened with `[MAQ-285]` identifier in title case and a
      `## What?` / `## Why?` body per AGENTS.md; recorded on the task via
      `tasks set-pr` so the review dispatch can see it.

## Handoff hygiene

- [x] Task context carries a fix-round observation (premise check,
      deliverable list) for downstream tasks.
- [ ] `maquinista-done` full-suite gate (no skip switch) releases the
      fixer row so review dispatch takes over.
