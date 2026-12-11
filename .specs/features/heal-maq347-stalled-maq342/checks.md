# Heal MAQ-347 checks

Profile: light

## Intent

Prove the MAQ-347 finding: MAQ-342's new `pending_approval` park is the
operator's containment of the pre-fix mint hot loop, not abandoned work; the
deployed daemon now carries the MAQ-344 mint fix, and the sanctioned `requeue`
transition mints `-r100` and starts a streaming implementor leg. `$PGURL` is the
prod pool (`DATABASE_URL`); `$LOG` is `journalctl -u maquinista`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -x -c "SELECT id, kind, status, dedup_key, created_at FROM operator_cards WHERE id=491;"
psql "$PGURL" -c "SELECT id, status, pr_url, pr_state, status_since FROM tasks WHERE id='d916fb55-7430-48a7-89b9-62e403b1f1ea';"
psql "$PGURL" -c "SELECT count(*), count(*) FILTER (WHERE status <> 'dead') AS live FROM agents WHERE task_id='d916fb55-7430-48a7-89b9-62e403b1f1ea';"
```
Observed before: card 491 `doctor_stalled_no_artifact | open`, created 12:24:12;
task `pending_approval | pr_url NULL | pr_state NULL`, in state since 12:04:23;
99 agent rows, 0 live.

### C2 — the park is documented as manual containment of the pre-fix hot loop

```
psql "$PGURL" -x -c "SELECT kind, content FROM task_context WHERE task_id='d916fb55-7430-48a7-89b9-62e403b1f1ea' AND id=1226;"
$LOG --since "2026-12-11 11:59" --until "2026-12-11 12:05" | grep -c 'mintAgentID: exhausted retries for implementor-d916fb55'
```
Observed: verdict row 1226 says the task looped `ready→claimed→ready` ~5/s
because all 99 id variants existed and manual park was the containment; the
pre-restart log window carries the repeated exhausted-mint line.

### C3 — the deployed daemon carries the mint fix and a clean post-restart log

```
psql "$PGURL" -c "SELECT count(*) FROM agents WHERE task_id='d916fb55-7430-48a7-89b9-62e403b1f1ea';"
grep -n "for n := 1; ; n++" /home/barceloneta/code/maquinista.maq347/internal/orchestrator/ensure_agent.go
grep -n "mintSequentialLimit\|mintTaggedAttempts" /home/barceloneta/code/maquinista.maq347/internal/pipeline/dispatch.go | head
$LOG --since "2026-12-11 12:09:11" | grep -c 'mintAgentID: exhausted'
systemctl show maquinista -p ActiveEnterTimestamp --value
```
Observed: 99 rows still present; the orchestrator mint has no ceiling and the
pipeline mint walks a 1000-entry ladder then tagged ids; zero exhausted-mint
lines since the 12:09:11 restart.

### C4 — no recoverable artifact from the stalled rounds

```
cd /home/barceloneta/code/maquinista.maq342 && git status --porcelain | wc -l && git log --oneline -1
psql "$PGURL" -c "SELECT count(*) FROM agent_outbox WHERE agent_id LIKE 'implementor-d916fb55%';"
python3 - <<'EOF'
import json,glob
f=glob.glob('/home/barceloneta/sandbox-run/implementor-d916fb55*/transcript/*.jsonl')[0]
tools=[b for l in open(f) for b in (json.loads(l).get('message',{}).get('content') or []) if b.get('type')=='toolCall']
print(len(tools), sorted({t.get('name') for t in tools}))
EOF
```
Observed: worktree clean at `7a5d62b`; zero outbox rows ever; r1's transcript
contains only read/bash inspection tool calls (no edit/write), so there is
nothing to replay.

### C5 — the sanctioned requeue mints the impossible `-r100` and starts streaming

```
/home/barceloneta/code/maquinista/maquinista requeue d916fb55-7430-48a7-89b9-62e403b1f1ea --by healer-bf5c4bbc-5013-4d77-a015-5e2a9625eccd
psql "$PGURL" -c "SELECT id, status, status_since FROM tasks WHERE id='d916fb55-7430-48a7-89b9-62e403b1f1ea';"
psql "$PGURL" -c "SELECT id, status, runner_type, started_at, last_transcript_at FROM agents WHERE task_id='d916fb55-7430-48a7-89b9-62e403b1f1ea' ORDER BY started_at DESC LIMIT 1;"
psql "$PGURL" -c "SELECT status, attempts, processed_at FROM agent_inbox WHERE agent_id LIKE '%d916fb55%r100';"
$LOG --since "2026-12-11 12:26:18" | grep -E 'implementor-d916fb55.*r100|spawned implementor-d916fb55' | tail
```
Observed: `Requeued: d916fb55…`; task `claimed` at 12:26:18;
`implementor-d916fb55…-r100` `running` (`runner_type=vm`, started 12:26:18,
`last_transcript_at` advancing); its inbox row `processed` at 12:26:36; journal
shows the firecracker spawn completed and monitor `new_entries` continue for the
leg.

### C6 — the doctor card resolves at the source

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_at FROM operator_cards WHERE id=491;"
psql "$PGURL" -c "SELECT id, status FROM tasks WHERE id='d916fb55-7430-48a7-89b9-62e403b1f1ea';"
```
After the next sweep, the card's stated auto-resolve arm (`task leaves
pending_approval` / `live agent picks it up`) closes row 491; no card stays open
against a task with a running leg.

## Verdict

The task was not abandoned; it was manually parked while the pre-fix daemon
hot-looped on the exhausted 99-leg mint. With the MAQ-344/MAQ-339 mint fix
deployed, the sanctioned `requeue` transition released the park, minted
`-r100`, and started the first streaming leg this task has had since r1. The
doctor card auto-resolves on the next sweep; the normal pipeline owns the PR.
