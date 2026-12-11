# Heal MAQ-344 checks

Profile: light

## Intent

Prove the MAQ-344 finding: MAQ-342's `pending_approval` park is caused by the
agent-id mint exhausting at 99 historical legs (after a spawn-refusal churn),
and that removing the artificial ceiling lets both mint paths produce `-r100`.
Every claim names the command whose exit/output settles it. `$PGURL` is the prod
pool (`DATABASE_URL` of the daemon's `.env`).

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -x -c "SELECT id, kind, status, dedup_key, created_at FROM operator_cards WHERE id=458;"
psql "$PGURL" -c "SELECT id, status, pr_url, pr_state, status_since FROM tasks WHERE id='d916fb55-7430-48a7-89b9-62e403b1f1ea';"
```
Observed: card 458 `doctor_stalled_no_artifact | open`, created 10:28:27 CET;
task `pending_approval | pr_url NULL | pr_state NULL`, in state since
10:09:26.

### C2 — 99 dead legs, one processed prompt, zero outbox

```
psql "$PGURL" -c "SELECT count(*), count(*) FILTER (WHERE status <> 'dead') AS live FROM agents WHERE task_id='d916fb55-7430-48a7-89b9-62e403b1f1ea';"
psql "$PGURL" -c "SELECT status, count(*) FROM agent_inbox WHERE agent_id LIKE 'implementor-d916fb55%' GROUP BY status;"
psql "$PGURL" -c "SELECT status, count(*) FROM agent_outbox WHERE agent_id LIKE 'implementor-d916fb55%' GROUP BY status;"
```
Observed: 99 agent rows, 0 live; `agent_inbox` one `processed` row; zero
`agent_outbox` rows. The round never produced an artifact.

### C3 — the churn and the mint exhaustion are in the daemon log

```
journalctl -u maquinista --since "2026-12-11 09:23" --until "2026-12-11 09:26" --no-pager \
  | grep -c 'no egress rule for model provider "deepseek"'
journalctl -u maquinista --since "2026-12-11 09:23" --until "2026-12-11 09:26" --no-pager \
  | grep -c 'mintAgentID: exhausted retries for implementor-d916fb55'
```
Observed: the 09:24:54-09:24:55 window contains the deepseek egress refusal for
`-r2`…`-r99` and then repeated `mintAgentID: exhausted retries`; the scheduler
continues logging the same error instantly (the hot loop).

### C4 — the historical note names the root cause

```
psql "$PGURL" -x -c "SELECT kind, content FROM task_context WHERE task_id='d916fb55-7430-48a7-89b9-62e403b1f1ea' AND id=1199;"
```
Observed: `verdict` row — "leg id space exhausted (r1..r99 all exist as dead
rows from the nemotron 429 churn). orchestrator.mintAgentID caps at n<100, so
every dispatch attempt fails instantly and the scheduler hot-loops … mint deve
tolerar >99 legs / reap rows mortas".

### C5 — both mint paths now pass the 99-leg saturation case

```
go test ./internal/orchestrator/ -run 'TestEnsureAgent_MintPastLegacyCap' -count=1
go test ./internal/pipeline/ -run 'TestMintReviewerID_PastLegacyCap' -count=1
```
Observed at this HEAD: both PASS. Each test seeds the legacy base + `-r2`…`-r99`
dead set and asserts the next mint is the unsuffixed base's `-r100`; the old
`n < 100` loop fails both by construction.

### C6 — no behaviour outside the id space changed

```
go build ./... && go vet ./...
go test ./internal/orchestrator/ ./internal/pipeline/ -count=1
```
Observed at this HEAD: build/vet exit 0 and both packages PASS; the change is
two loop bounds plus regression tests and one arch sentence.

### C7 — completion route and the two operator follow-ups

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='455b1235-1843-45de-805e-7f161b2b14c1';"
psql "$PGURL" -c "SELECT status, resolved_at FROM operator_cards WHERE id=458;"
psql "$PGURL" -c "SELECT status, pr_url FROM tasks WHERE id='d916fb55-7430-48a7-89b9-62e403b1f1ea';"
journalctl -u maquinista --since "2026-12-11 10:03:20" --until "2026-12-11 10:03:35" --no-pager \
  | grep 'GIT RELAY FAIL'
```
Observed: this heal's PR is open + `set-pr` stamped (`review | pr_url | open`);
card 458 still `open` intentionally (MAQ-342 still `pending_approval`); the
10:03 daemon boot still logs `GIT RELAY FAIL … MAQUINISTA_EGRESS_CRED_GITHUB`.
Post-merge route: rebuild/restart the daemon, fix the credential-name mismatch,
then `maquinista requeue d916fb55-7430-48a7-89b9-62e403b1f1ea` — the state
machine mints `-r100` instead of failing at 99.

## Verdict

The stall is a finite-id-space bug triggered by a spawn-refusal churn, not an
abandoned artifact. The ceiling is removed in both mint implementations with
DB-backed regression tests; the card stays open until deployment + requeue (and
the operator-owned git-relay credential fix) let the round actually run.
