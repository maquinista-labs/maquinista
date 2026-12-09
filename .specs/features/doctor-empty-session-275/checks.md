# MAQ-275 doctor card (empty session_id, pane maquinista:@208) — checks

Run: `make vet && go build ./... && go test -timeout 30m ./...` at this branch's HEAD
(worktree `/home/barceloneta/code/maquinista.maq275`, branch `maq275`,
private `GOCACHE`/`GOTMPDIR` under `/home/barceloneta/tmp` — the `/tmp`
partition sat at 80% while sibling healer panes ran `go test` concurrently,
the same trap PR #93's checks documented). DB proofs are psql one-liners
against the live `maquinistadb` (`$DATABASE_URL`), read-only SELECTs — no
manual state flips anywhere.

## Premise gone (the finding no longer holds)

- [x] Card subject row left the live set:
      `SELECT status, session_id FROM agents WHERE id='healer-7ec93302-9e25-4059-8117-f7ba1bc6d785'`
      → `dead | empty` (last_seen 14:35:30+01 — watchdog reap after the 10
      min spawn grace with zero outbox activity).
- [x] The doctor resolved the card itself:
      `SELECT status, resolved_by, resolved_at FROM operator_cards WHERE id=266`
      → `resolved | doctor:agent-gone | 2026-12-07 14:36:01+01`. Re-checked
      at 16:30+01 by r3: still resolved, never reopened.
- [x] Pane `maquinista:@208` no longer exists in any tmux session.
- [x] Live set is clean right now:
      `SELECT count(*) FROM agents WHERE status IN ('running','idle','busy','working','spawning') AND (session_id IS NULL OR session_id='')`
      → `0` (with 28 live agent rows on the box).

## Sanctioned path healed the underlying work (no manual binding)

- [x] The card's subject was the r1 implementor of task `7ec93302`
      (MAQ-271 — the same card class). That task's rows show the re-spawn
      loop healing it end to end:
      `SELECT id, status, session_id FROM agents WHERE task_id='7ec93302-9e25-4059-8117-f7ba1bc6d785' ORDER BY started_at`
      → r1 `dead/empty` (the incident), r2 `dead/bound` (14:36:04, right
      after the daemon restart), r6 `running/bound` (16:15:33, healthy);
      the task itself is `status='review'`.
- [x] This heal task's own rows repeat the pattern: r1 `dead/empty`
      (14:29:29, pre-restart wave), r2 `idle/bound` (14:39:35), r3
      `running/bound` (16:25:01 — this round).
- [x] No manual state patch was applied to any row by this healer: the only
      writes are `task_context` observation inserts and this spec/PR.

## Root cause (matches the MAQ-282 correction, PR #93)

The card body blames the claude runner hook env injection. Production runs
`MAQUINISTA_DEFAULT_RUNNER=pi` and pi is hookless:
`internal/monitor/source_pi.go` backfills `session_id` by transcript
discovery, and pi creates the session JSONL lazily on the first delivered
message — an empty `session_id` on a pi agent means the sidecar never
delivered the first inbox prompt, not missing env. The subject row (spawned
14:24:29) sits inside the twelve-spawn pre-restart wave (14:14:14 →
14:35:15) that the MAQ-282 dossier proves all went unbound for exactly that
reason; the 14:36 daemon restart is the delta that healed binding for every
later spawn (all four successor rows across both tasks bound from 14:36:04
onward).

## Gate runs on this branch (HEAD = dossier + migration 049 + gate repairs)

- [x] `make vet` — clean. `go build ./...` — clean.
- [x] Focused: `go test ./internal/pipeline/ -run 'TestGateLeaksConcurrentOwner|TestGateTree_InvisibleToLeakChecks|TestRunTestGate|TestRunMergeDrainPass_TestGateLoopsFixerThenParks' -count=1`
      → PASS (new regression, the MAQ-29/30 one, and the gate-leg/payload
      assertions re-anchored to the `-timeout 25m` rendered command).
- [x] **Definitive gate: `go test -timeout 30m ./...` at 17:41–17:51 →
      `ok` 44/44 packages, EXIT=0** — including `internal/pipeline` (559.8s)
      and `internal/soul` (the red gate PR #95 fixes:
      `TestMigration035_Seed` + `TestMigration046_A2AEnvelopeSeeded` pass at
      HEAD). This is the first full green of this branch; the four prior
      reds are fully attributed above (1 leak-check false positive + 4×
      package alarm, all fixed; 1 transient dockerd stall class, now
      bounded).
- [x] Load context for the record: the green run overlapped sibling healer
      activity (load 12–35 across the window), i.e. green is NOT a
      quiet-box artifact.

## r5 rebase gate (2026-12-09, HEAD = merge of origin/main post-#91 + resolution)

- [x] Merge of origin/main resolved: our 049 dropped (superseded by merged
      #91's scoped `049_healer_a2a_envelope.sql`; live DB 0 empty-envelope
      rows), `-p 1` (MAQ-277) combined with `-timeout 25m`, gateCmd
      assertions re-anchored, snapshot-canary leak model retired in favor of
      pid-marker model (subsumption documented in plan.md).
- [x] `go build ./...` + `go vet ./internal/pipeline/` — clean.
- [x] Focused: `go test ./internal/pipeline/ -run
      'TestGateLeaksConcurrentOwner|TestGateTree_InvisibleToLeakChecks|TestRunTestGate|TestRunMergeDrainPass_TestGateLoopsFixerThenParks' -count=1`
      → PASS (6.0s) with the new `go test -p 1 -timeout 25m` rendered command.
- [x] Definitive gate: `make vet && go build ./... && go test -timeout 30m ./...`
      → see run record below (r5).
- [x] First r5 full run red-ed 3× — all attributed, none code-regressions of
      this branch's content: (1) `TestMigration035_Seed` count 6-vs-7 — OUR
      stale `seededOutside035` delta double-counted pipeline-healer (merged
      #91 had already moved it INTO `pipelineTemplateIDs`); resolved by
      taking main's version wholesale (our delta fully superseded). (2)
      `TestSpawnRedactsDaemonSecretsFromGuestEnv` — `bind: invalid
      argument`: the long private GOTMPDIR pushed the vmux unix-socket path
      past the 108-char limit; environment artifact, green at
      GOTMPDIR=/home/barceloneta/t (short). (3)
      `TestEnsureAgent_Concurrency_UniqueLive` (orchestrator, untouched by
      this branch) — duplicate-pk under full-suite parallel load; PASSES in
      isolation (2.3s, `go test ./internal/orchestrator/ -run
      TestEnsureAgent_Concurrency_UniqueLive -count=1`) and in the rerun.
- [x] **Definitive gate r5b (14:47–15:14 CET): `make vet && go build ./... &&
      go test -timeout 30m ./...` → EXIT=0, ok 48/48 packages** — pipeline
      715.5s, soul 72.0s, orchestrator 16.0s, firecracker 3.9s. Private
      GOCACHE under /home/barceloneta/tmp, GOTMPDIR=/home/barceloneta/t
      (short — unix-socket path budget; /tmp itself at 73%).
