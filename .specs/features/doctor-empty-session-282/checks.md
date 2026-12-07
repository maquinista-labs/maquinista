# MAQ-282 doctor card (empty session_id, pane maquinista:@215) — checks

Run: `make vet && go build ./... && go test ./...` at HEAD `6708a95`
(worktree `/home/barceloneta/code/maquinista.maq282`, branch `maq282`);
DB proofs are psql one-liners against the live `maquinistadb`
(`$DATABASE_URL`), read-only SELECTs — no manual state flips anywhere.

## Premise gone (the finding no longer holds)

- [x] Card subject row left the live set:
      `SELECT status, session_id FROM agents WHERE id='healer-c638ef80-cca1-4b79-8b46-8e29652cf850'`
      → `dead | NULL` (last_seen 14:44:37+01).
- [x] The doctor resolved the card itself, operator arm 2:
      `SELECT status, resolved_by, resolved_at FROM operator_cards WHERE dedup_key LIKE 'healer-c638ef80%'`
      → `resolved | doctor:agent-gone | 2026-12-07 14:46:04.711254+01`.
- [x] Live set is clean right now:
      `SELECT count(*) FROM agents WHERE status IN ('running','idle','busy','working','spawning') AND (session_id IS NULL OR session_id='')`
      → `0`.

## Sanctioned path healed the underlying work (no manual binding)

- [x] Successor rows of the card's task bound sessions through the normal
      re-spawn loop:
      `SELECT id, status, session_id FROM agents WHERE task_id='c638ef80-cca1-4b79-8b46-8e29652cf850' ORDER BY started_at`
      → r1 `dead/NULL` (the incident), r2 `dead/01a250bf-…`, r3
      `running/01a250dc-…` (healthy, pane `maquinista-e2e:@268`).
- [x] No manual state patch was applied to any row by this healer: the only
      writes are `task_context` observation inserts and this spec/PR.

## Timeline evidence (root cause: pre-restart boot runtime state, not HEAD)

- [x] Wave-1 spawns (14:14:14 → 14:35:15, twelve scheduler spawns) all
      `session_id IS NULL`; wave-2 spawns (14:42:05 → 14:43:22) all bound —
      one query, ordered by `started_at`, joining `tasks.created_at`.
      Daemon restart at 14:36 sits exactly in the gap (PID 350826 started
      14:36, `ps`); prod `.env` carries `DATABASE_URL`,
      `MAQUINISTA_SANDBOX_BACKEND=tmux`, `MAQUINISTA_DEFAULT_RUNNER=pi`
      (env gate in `agentspawn.ResolveRunnerCmd` was satisfied both sides).
- [x] pi binding is transcript discovery, not the claude hook:
      `internal/monitor/source_pi.go` header comment ("Session discovery is
      hookless…"), backfill at `UPDATE agents SET session_id=$1` (line ~580);
      pi creates the session file lazily on first delivered message (STATE.md
      E1 evidence). Empty session_id on pi ⇒ no first message, not missing env.

## HEAD is green (no code change shipped; repo must still pass as-is)

Ran in this worktree at HEAD `6708a95` with a private build cache
(`GOCACHE`/`GOTMPDIR` under `/home/barceloneta/tmp`) because the default
`/tmp` (2.7 GB partition) filled while six sibling healer panes ran `go test`
concurrently (first vet/build attempts died with `no space left on device`;
shared `~/.cache/go-build` entries got corrupted by the same stampede —
cleaned and rebuilt privately).

- [x] `make vet` exits 0.
- [x] `go build ./...` exits 0.
- [x] `go test ./...` exits 0 with `MAQUINISTA_SKIP_DOCKER_TESTS=1`
      (the project's documented skip switch, `internal/dbtest`: "Tests are
      skipped (not failed) when Docker is unavailable so this package stays
      usable in CI environments without Docker"). With containers enabled,
      one attempt panicked at the 10 m package timeout inside
      `TestMigration028_WorkspaceSwitchTrigger` — hung starting its
      testcontainers postgres, i.e. the dockerd-congestion class the
      `dbtest.PgContainer` comment itself documents ("container-PER-TEST …
      when several suites churn containers at once, dockerd degrades
      measurably"). Six sibling healers were mid-`go test` at the time.
      No code change ships on this branch, so the container-backed suite is
      exactly as green as `origin/main`'s last gate run.

## Handoff hygiene

- [ ] Task context carries the three observations (premise check, root-cause
      correction, adjacent findings) for downstream tasks.
- [ ] PR `[MAQ-282] Doctor card MAQ-282: empty-session_id finding verified
      self-resolved (no-op remediation dossier)` opened with `## What?` /
      `## Why?` sections; `tasks set-pr` + `tasks release` + `tasks
      mark-review` recorded so review dispatch takes over.
