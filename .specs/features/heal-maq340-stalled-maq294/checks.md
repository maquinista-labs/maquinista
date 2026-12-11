# Heal MAQ-340 checks

Profile: light

## Intent

Prove the MAQ-340 finding: MAQ-294's stall decomposes into two kill phases
plus one delivery blocker, none of which the machine may heal by hand (the
card's contract), and each named with an exact fix shape. Every claim names
the command whose exit/output settles it. `$PGURL` is the prod pool
(`DATABASE_URL` of the daemon's env); `$LOG` is `journalctl -u maquinista`.

## Checks

### C1 — the stall is total: no artifact was ever produced

```
cd /home/barceloneta/code/maquinista.maq294 && git log --oneline -1 && git status --porcelain | wc -l && git rev-parse --verify origin/maq294 2>&1
gh pr list --state all --head maq294 --json number --jq 'length'
psql "$PGURL" -c "SELECT count(*) FROM agents WHERE task_id='84ec719a-5ecb-492b-b8b3-495a461c75b6';"
psql "$PGURL" -c "SELECT count(*) FROM agent_outbox WHERE agent_id LIKE '%84ec719a%';"
psql "$PGURL" -c "SELECT id, kind, status, created_at FROM operator_cards WHERE dedup_key LIKE '%84ec719a%';"
```
Observed: HEAD `0a0a550` (= origin/main at claim), tree clean, `origin/maq294`
→ `unknown revision` (never pushed); 0 PRs for the head; **97 agent rows,
0 outbox rows ever**; card row `336 | doctor_stalled_no_artifact | open`
(00:37:08).

### C2 — phase 1: the reconcile sweep murdered every boot (93 legs, 20:40→22:15)

```
$LOG --since "2026-12-10 20:32" | grep -c "reconcile: VM sweep: destroyed leaked leg implementor-84ec719a"
$LOG --since "2026-12-10 22:14" --until "2026-12-10 22:16" | grep -E "agentspawn: staged|VM sweep: destroyed|ensure_agent.*not ready" | cut -c1-160
psql "$PGURL" -c "SELECT id, tmux_window FROM agents WHERE id LIKE '%84ec719a' OR id LIKE '%-r93' OR id LIKE '%-r94' OR id LIKE '%-r96';"
grep -n "tmux_window='\'' '\''" internal/agentspawn/agentspawn.go | head -1
grep -n "tmux_window = ANY" cmd/maquinista/reconcile_agents.go
```
Observed: **93 sweep destroys**, one per round, ~62 s apart
(20:40:13 → 22:15:13), each `FC process still bound after the graceful stop —
enforcement kill … 6 artifact(s) removed, ~1.6 GB`. Per-round order: stage →
destroy at +1..+5 s → the spawn's probe then fails 60 s later on the socket
the destroy collected (`vmux.sock: no such file or directory`) — the probe
error is downstream of the kill, not a boot failure. Row pre-register leaves
`tmux_window=''` (r94/r96 rows: empty; r93's set only because its UPDATE ran
post-kill-noop on the retry path); the sweep matches
`WHERE tmux_window = ANY($1)` so the mid-boot row can never protect its leg —
the race is structural (the code comment claims plain `stopped` rows are
"never touched", but the match column is still `''` in exactly that window).

### C3 — the sweep is alive now: live reproduction of the phase-1 kill

```
mkdir -p /home/barceloneta/sandbox-run/healer-probe340   # standard socket names, hand boot
$LOG --since "2026-12-11 00:48" | grep "healer-probe340" | cut -c1-140
```
Observed: `firecracker: destroy healer-probe340: FC process still bound after
the graceful stop — enforcement kill` → `reconcile: VM sweep: destroyed
leaked leg healer-probe340 (row gone)` at 00:48:59, ~10 s after FC exec —
the same signature as all 93 phase-1 kills. (A control boot with
non-standard socket names, which `procScan` cannot bind to its runDir, was
NOT destroyed — the binding is the kill trigger.) The dbg1/dbg2/dbg_stage/
dbg_nostage dirs from the operator's 20:46–20:57 session are earlier victims
of the same sweep.

### C4 — phase 2: boots won the race, the guest model 429'd into silence

```
python3 - <<'EOF'
import json,glob
for r in ('r94','r95','r96','r97'):
    for f in glob.glob(f'/home/barceloneta/sandbox-run/implementor-84ec719a-5ecb-492b-b8b3-495a461c75b6-{r}/transcript/*.jsonl'):
        errs=[json.loads(l) for l in open(f) if '"stopReason": "error"' in l]
        print(r, len(errs), errs[0]['message'].get('errorMessage','')[:60] if errs else '-')
EOF
$LOG --since "2026-12-10 23:17" --until "2026-12-10 23:19" | grep -E "spawned implementor.*r96|new_entries=1.*r96|source vm discovered" | cut -c1-150
KEY=$(grep '^MAQUINISTA_EGRESS_CRED_OPENROUTER' /home/barceloneta/code/maquinista/.env | cut -d= -f2- | sed 's/^bearer://')
curl -s -m 20 https://openrouter.ai/api/v1/chat/completions -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -d '{"model":"nvidia/nemotron-3.5-lightning:free","messages":[{"role":"user","content":"say ok"}],"max_tokens":5}' | head -c 400
source /home/barceloneta/code/maquinista/.env; curl -s -m 20 https://api.z.ai/api/paas/v4/chat/completions -H "Authorization: Bearer $ZAI_API_KEY" -H "Content-Type: application/json" -d '{"model":"glm-5.3-flash","messages":[{"role":"user","content":"say ok"}],"max_tokens":5}' | head -c 200
```
Observed: all four phase-2 transcripts carry exactly 4 error-stopReason
assistant messages, `429 Rate limit exceeded:
free-models-per-day-high-balance`, retried over ~19 s then silence (r96 spawn
23:17:52, monitor saw the session, watchdog freeze 23:48:22). Live curl
(00:52 CET, the daemon's own key): 429, `X-RateLimit-Limit: 1000`,
`X-RateLimit-Remaining: 0`, `X-RateLimit-Reset: 1796947200000`
(= 2026-12-11T00:00:00Z daily reset). zai fallback: `1113 Insufficient
balance or no resource package`. Post-reset control (01:01:05 CET, same key
and model): **200 with content** — `{"id":"gen-1796947265-im8qVbStxcj6q3QDYNSJ","object":"chat.completion","created":1796947265,"model":"nvidia/nemotron-3.5-lightning:free","provider":"Nvidia",…}` —
the model path self-unblocks at the daily boundary. Rootfs baked default is
openrouter/nemotron precisely because zai was out of balance
(agentspawn.go:156); MAQUINISTA_PI_MODEL=zai/glm-5.3-flash in .env does not
reach the guest (host-runner chain var, agentspawn.go:186).

### C5 — blocker 3: guest pushes are refused by a credential-name mismatch

```
$LOG --since "2026-12-10 20:32:05" --until "2026-12-10 20:32:15" | grep "GIT RELAY FAIL" | cut -c1-200
grep -n "DefaultCredRef" internal/sandbox/gitrelay/gitrelay.go | head -2
grep -n "MAQUINISTA_EGRESS_CRED_\" + strings.ToUpper(ref)" internal/egress/creds.go
grep "^MAQUINISTA_EGRESS_CRED" /home/barceloneta/code/maquinista/.env | cut -d= -f1
```
Observed: boot 20:32:08 `GIT RELAY FAIL: credential "github" unresolvable: …
(MAQUINISTA_EGRESS_CRED_GITHUB) — every git.relay request will be refused`;
the relay resolves ref `github` (`DefaultCredRef = "github"`, gitrelay.go:60)
→ `os.LookupEnv("MAQUINISTA_EGRESS_CRED_GITHUB")` per request (5-min cache,
creds.go:77); the daemon env only defines `MAQUINISTA_EGRESS_CRED_GH` (plus
OPENROUTER/ZAI) — the name never matches. Consequence: a requeued implementor
builds and commits in `/work` but cannot push; VM work lives only in the
per-boot `disk.img` and dies at teardown (`fcProcess.Stop` removes it), so
the round is doomed by configuration, not by agent behavior.

### C6 — the heal's own flow and the card left standing

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='216e7057-7fab-40d3-a984-afe6f2e9c155';"
psql "$PGURL" -c "SELECT id, status FROM operator_cards WHERE id=336;"
psql "$PGURL" -c "SELECT status FROM tasks WHERE id='84ec719a-5ecb-492b-b8b3-495a461c75b6';"
```
Observed: this heal's PR open + `set-pr` applied (review); card 336 still
`open` (its auto-resolve conditions — pr_url lands / task leaves
pending_approval / live agent picks up — are all intentionally not met: the
re-open decision belongs to the human, per the card's own action text and
ADR-0017); MAQ-294 still `pending_approval` — the park is honest until
delivery is unblocked.

## Verdict

Three blockers, zero machine-healable: (1) sweep race — P-class code fix,
shape given in plan.md; (2) model quota — operator recharge or the 00:00 UTC
reset (verified self-unblocking); (3) git relay credential rename + daemon
restart — operator action (E1 playbook). Card 336 stays open on purpose.
