# Checks — heal MAQ-336 (stalled review MAQ-335, egress no_credential starvation)

All times CET 10/12/2026. Evidence queries against the live box DB.

## C1 — the starvation is real and box-wide since the systemd cutover

```
psql … -c "SELECT agent_id, host, reason, allowed, COUNT(*) FROM sandbox_egress_audit
WHERE ts > '2026-12-10 14:50' GROUP BY 1,2,3,4 ORDER BY 5 DESC LIMIT 12;"
```

Result (6 rows, every guest request refused, zero allowed):

```
 reviewer-059029e4-…    | api.github.com | not_allowlisted | f | 2
 reviewer-059029e4-…-r2 | api.github.com | not_allowlisted | f | 2
 reviewer-059029e4-…    | openrouter.ai  | no_credential   | f | 1
 reviewer-059029e4-…    | pi.dev         | not_allowlisted | f | 1
 reviewer-059029e4-…-r2 | openrouter.ai  | no_credential   | f | 1
 reviewer-059029e4-…-r2 | pi.dev         | not_allowlisted | f | 1
```

## C2 — the daemon env is missing the ref (root-cause probe)

- `grep -c EGRESS_CRED /home/barceloneta/code/maquinista/.env` → exactly one
  (`MAQUINISTA_EGRESS_CRED_GH`, line 55); no OPENROUTER, no ZAI.
- `tr '\0' '\n' < /proc/41008/environ` (orchestrator, systemd unit) → 11 vars,
  none `MAQUINISTA_EGRESS_CRED_*`.
- `tmux show-environment -g MAQUINISTA_EGRESS_CRED_OPENROUTER` → set
  (bearer form) — the credential EXISTS on the box, only the daemon env lacks it.

## C3 — r2 died on the first model call (transcript shape)

r2 transcript (`/home/barceloneta/sandbox-run/reviewer-059029e4-…-r2/transcript/…jsonl`):
5 lines; last row is the assistant error:

```
model=nvidia/nemotron-3.5-lightning:free stop=error
err='403 egress proxy: credential "openrouter" could not be resolved; request refused'
```

## C4 — code proofs on this branch

```
go build ./...                                 → exit 0
go vet ./...                                   → exit 0
go test ./cmd/maquinista/ -run 'TestBridgeProviderEgressCreds|TestProviderEgressBridges'
                                               → ok, 6/6 subtests PASS
go test ./...                                  → all packages ok (exit 0)
```

## C5 — box-ops fix applied (gitignored, cannot travel in the PR)

- `.env` += `MAQUINISTA_EGRESS_CRED_OPENROUTER`, `MAQUINISTA_EGRESS_CRED_ZAI`
  (values copied from tmux global env, egress bearer forms, never printed).
- `systemctl restart maquinista.service` → daemon env now carries both refs
  (verify: `tr '\0' '\n' < /proc/<new pid>/environ` still shows the scrubbed
  11; the refs live via godotenv — verified by the C6 audit flip instead).

## C6 — end-to-end: the next guest leg reaches its model (OBSERVED)

After the restart, r2 (doomed, starved) was retired via typed `maquinista kill`;
the dispatch pass respawned the round as a fresh r2 at 16:10:25:

```
SELECT agent_id, host, reason, allowed, ts FROM sandbox_egress_audit
WHERE ts > '2026-12-10 16:05' ORDER BY ts DESC LIMIT 8;
 reviewer-059029e4-…-r2 | openrouter.ai | ok | t | 2026-12-10 16:10:51.405995+01
 reviewer-059029e4-…-r2 | openrouter.ai | ok | t | 2026-12-10 16:10:50.351831+01
 reviewer-059029e4-…-r2 | openrouter.ai | ok | t | 2026-12-10 16:10:49.831993+01
 reviewer-059029e4-…-r2 | openrouter.ai | ok | t | 2026-12-10 16:10:45.747544+01
 … (steady stream from 16:10:41)
```

The guest leg is streaming model calls through the proxy — the starvation is
dead; MAQ-335's round 2 is live under working credentials and the doctor
card's premise resolves (live agent producing, verdict → open_pr can land).

## C7 — typed verbs only

Task state moved exclusively via `maquinista` verbs (`kill`, `tasks set-pr`,
`tasks release`, `tasks mark-review`, done envelope). No manual SQL writes to
task/queue/agent state; read-only psql for evidence only.
