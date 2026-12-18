# Heal MAQ-426 checks

Profile: light

## Intent

Prove MAQ-426 healed through the machine's own transitions: the stalled
MAQ-389 now carries PR #223, sits in `review`, and the recovered tree passes
the Go + UI gates that the VM legs never reached. `$PGURL` is the daemon's
`DATABASE_URL`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -c "SELECT id, kind, status, task_id, issue_key FROM operator_cards WHERE id=623;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='25512b04-187e-4deb-9a56-b65d3d72fec6';"
psql "$PGURL" -c "SELECT id, role, status, runner_type FROM agents WHERE task_id='25512b04-187e-4deb-9a56-b65d3d72fec6';"
```

Observed before: card 623 `doctor_stalled_no_artifact | open | MAQ-426`;
target task `pending_approval` with `pr_url` NULL; four `dead` vm
implementor rows, zero live.

### C2 — all four legs died on the same upstream connection error

```
psql "$PGURL" -c "SELECT kind, content, created_at FROM task_context WHERE task_id='25512b04-187e-4deb-9a56-b65d3d72fec6' AND kind IN ('observation','verdict') ORDER BY created_at;"
journalctl -u maquinista --since '2026-12-18 23:20' --until '2026-12-19 00:01' --no-pager | grep -E 'connection-error|parking needs-human|respawn cap'
```

Observed: r1–r4 each carry the `guest egress upstream unreachable` observation
followed by a freeze-watchdog retire; r4 ended at 00:00:16 with
"3 respawns already spent, parking needs-human".

### C3 — the lost VM legs had produced work

```
python3 - <<'PY'
import glob, json, collections
f = glob.glob('/home/barceloneta/sandbox-run/implementor-25512b04*/transcript/*.jsonl')[-1]
tools = collections.Counter()
for line in open(f):
    d = json.loads(line); m = d.get('message', {})
    for b in (m.get('content') or []):
        if b.get('type') == 'toolCall': tools[b.get('name')] += 1
print(f, tools)
PY
```

Observed r4 transcript: `bash: 78, edit: 12, write: 11` — the channel/DM
backend and UI existed in the VM when the leg was frozen.

### C4 — the recovered tree is green

```
cd /home/barceloneta/code/maquinista.maq389
go build ./... && go vet ./... && go test -timeout 30m ./...
cd maquinista-ui && npm ci --no-audit --no-fund && npm run build && npm test
```

Observed: Go build/vet/suite green; Next standalone build green; Vitest
14 files / 75 tests green.

### C5 — the recovered web path is green in a browser

```
cd /home/barceloneta/code/maquinista.maq389/maquinista-ui
rm -rf .next/standalone   # force the Playwright fixture to rebuild + copy static
E2E_VISUAL=0 E2E_VISUAL_UPDATE=0 npx playwright test tests/e2e/channels.spec.ts
```

Observed: 3/3 chromium-desktop — create/message/reply with APP attribution;
join/add member/message; DM read/write keeps `channel_id NULL`.

### C6 — PR #223 is the healed artifact and follows the PR contract

```
gh pr view 223 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
cd /home/barceloneta/code/maquinista.maq389 && git rev-parse HEAD
```

Observed: `OPEN | [MAQ-389] Channel chat surface + agent DMs (F-1/F-2/S-3a):
the visible web move | .../pull/223 | maq389 -> main | MERGEABLE`; body
carries `## What?` / `## Why?` citing MAQ-389.

### C7 — the target task carries the PR through the typed transition

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='25512b04-187e-4deb-9a56-b65d3d72fec6';"
```

Observed: `review | https://github.com/maquinista-labs/maquinista/pull/223 | open | 0`.

### C8 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=623;"
```

The auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #223, so the next sweep closes row 623 with `doctor:healed`.

### C9 — transition provenance

Transitions used: `git` (reset/commit/push), `gh pr create`,
`maquinista tasks set-pr`, `maquinista tasks mark-review`. No SQL
`UPDATE`/`DELETE` ran against `tasks`, `agents`, `operator_cards`, or
`merge_queue`; state reads are read-only SELECTs.
