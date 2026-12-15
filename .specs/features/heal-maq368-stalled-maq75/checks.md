# Heal MAQ-368 checks

Profile: light

## Intent

Prove the stalled MAQ-75 round got its recovered artifact landed through the
machine's own transitions: the task now carries a PR and sits in `review`;
the PR is the Operator view described by the recovered implementor work; and
the recovered tree is green on the UI and touched Go suites. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card found the exact state

```
psql "$PGURL" -c "SELECT id, kind, status, issue_key, task_id FROM operator_cards WHERE task_id='77d1c600-882f-484b-9d11-44ceccf82f34';"
psql "$PGURL" -c "SELECT id, status, pr_url, worktree_path FROM tasks WHERE id IN ('2a3bc617-6ead-4d80-8deb-7ea591ba127e','77d1c600-882f-484b-9d11-44ceccf82f34');"
```

Observed: operator card row 568, `doctor_stalled_no_artifact | open | MAQ-368`;
target task `pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq75`. The card remains open until the
next sweep observes the healed state.

### C2 — the round streamed in the guest but never committed on the host

```
cd /home/barceloneta/code/maquinista.maq75 && git reflog --oneline -5
ls -la /home/barceloneta/sandbox-run/implementor-2a3bc617-6ead-4d80-8deb-7ea591ba127e*/transcript/
```

Observed before recovery: host worktree clean at `6bfc863`, branch `maq75`
with no task commit. Four transcript files exist (514 KB, 545 KB, 463 KB,
428 KB); each records a full implementation attempt and ends with a provider
`Connection error` while `npm ci` was running.

### C3 — the recovered tree is the r4 implementation

```
cd /home/barceloneta/code/maquinista.maq75 && git show --stat --oneline d07b8a5
```

Observed: 16 files changed, including
`maquinista-ui/src/app/(dash)/operator/page.tsx`,
`maquinista-ui/src/app/api/operator/route.ts`,
`maquinista-ui/src/components/dash/operator-page-client.tsx`,
wire/query/tests, `arch/pipeline.md`, `arch/dashboard.md`,
`docs/operator-cards.md`, and the refreshed `standalone.tgz` + `SOURCE.sha`.
Only successful r4 `edit`/`write` calls were replayed; no content was
invented.

### C4 — the UI gates are green on the recovered head

```
cd /home/barceloneta/code/maquinista.maq75/maquinista-ui && npm ci --no-audit --no-fund
cd /home/barceloneta/code/maquinista.maq75/maquinista-ui && npm test
cd /home/barceloneta/code/maquinista.maq75/maquinista-ui && npx eslint <changed UI files>
cd /home/barceloneta/code/maquinista.maq75 && make dashboard-repack && make dashboard-check
```

Observed: `npm test` → `Test Files 13 passed (13)`, `Tests 95 passed (95)`;
ESLint prints nothing for the changed files; the rebuild stamps
`41a78415f8ff930645a09dfe357cf5bb82b49a87201aa16a84eb43c4deea1b6d` and
`dashboard-check` prints `>>> dashboard bundle matches source`.

### C5 — touched Go suites are green

```
cd /home/barceloneta/code/maquinista.maq75 && go test ./internal/pipeline ./internal/dashboard ./cmd/maquinista
```

Observed: `ok …/internal/pipeline 86.500s`, `ok …/internal/dashboard
10.745s`, `ok …/cmd/maquinista 12.828s`.

### C6 — PR #183 is open and stamped on the target task

```
gh pr view 183 --json state,title,url,headRefName
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='2a3bc617-6ead-4d80-8deb-7ea591ba127e';"
```

Observed: `OPEN | [MAQ-75] Dashboard Operator view: "what do I owe the
machine" page | https://github.com/maquinista-labs/maquinista/pull/183 |
maq75`; task `review | …/pull/183 | open`.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (fast-forward, replay edits, commit, push), `gh pr
create`, `maquinista tasks set-pr`, `maquinista tasks release`, `maquinista
tasks mark-review`. No SQL `UPDATE`/`DELETE` ran against `tasks`, `agents`,
or `merge_queue` (state changes are read-only SELECTs).
