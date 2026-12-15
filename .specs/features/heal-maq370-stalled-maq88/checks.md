# Heal MAQ-370 checks

Profile: light

## Intent

Prove the stalled MAQ-88 round got its recovered artifact landed through the
machine's own transitions: the task now carries a PR and sits in `review`; the
PR is the stateless UI deployment described by the recovered r2 implementation;
and the recovered tree is green on the UI and touched Go suites. `$PGURL` is
the daemon's `DATABASE_URL`.

## Checks

### C1 — the card found the exact state

```
psql "$PGURL" -c "SELECT id, kind, status, issue_key, task_id FROM operator_cards WHERE task_id='9473a5eb-20b8-431d-96da-dde2df6be75a';"
psql "$PGURL" -c "SELECT id, status, pr_url, worktree_path FROM tasks WHERE id IN ('9473a5eb-20b8-431d-96da-dde2df6be75a','7299fadc-5111-460d-a7b2-ada39ee49ccc');"
```

Observed: operator card row 572, `doctor_stalled_no_artifact | open | MAQ-370`;
target task `pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq88`. The card remains open until the
next sweep observes the healed state.

### C2 — the rounds streamed in the guest but never committed on the host

```
cd /home/barceloneta/code/maquinista.maq88 && git reflog --oneline -5
ls -la /home/barceloneta/sandbox-run/implementor-9473a5eb-20b8-431d-96da-dde2df6be75a*/transcript/
```

Observed before recovery: host worktree clean at `d579689`, branch `maq88`
with no task commit. Four transcript files exist (849 KB, 693 KB, 893 KB,
777 KB); each records a full implementation attempt and ends with a provider
`Connection error` while `npm ci` was running or shortly after.

### C3 — the recovered tree is the r2 implementation on a current base

```
cd /home/barceloneta/code/maquinista.maq88 && git show --stat --oneline 9362184
```

Observed: 54 files changed, including `maquinista-ui/src/lib/router.ts`,
`maquinista-ui/src/lib/server-data.ts`, the `proxyToRouter` guard in every
`/api/*` route, the four page loaders, `maquinista-ui/Dockerfile`,
`maquinista-ui/deploy/{deployment,service,ingress,kustomization}.yaml`,
`deploy/gate.sh`, `arch/dashboard.md`, `arch/router.md`, `arch/slices.md`,
and the refreshed `standalone.tgz` + `SOURCE.sha`. Only successful r2
filesystem mutations were replayed; no content was invented.

### C4 — the UI gates are green on the recovered head

```
cd /home/barceloneta/code/maquinista.maq88/maquinista-ui && npm ci --no-audit --no-fund
cd /home/barceloneta/code/maquinista.maq88/maquinista-ui && npm test
cd /home/barceloneta/code/maquinista.maq88/maquinista-ui && npm run build
cd /home/barceloneta/code/maquinista.maq88 && make dashboard-repack && make dashboard-check
```

Observed: `npm test` → `Test Files 13 passed (13)`, `Tests 95 passed (95)`;
`npm run build` prints the standalone route table including the proxied
`/api/*` routes; the rebuild stamps
`1d028a8fa0f39de38b745d23453c7fae00415ac8459187213cda3a96ba302f05` and
`dashboard-check` prints `>>> dashboard bundle matches source`.

### C5 — touched Go suites are green

```
cd /home/barceloneta/code/maquinista.maq88 && go test ./internal/dashboard ./internal/gateway ./cmd/maquinista
```

Observed: `ok …/internal/dashboard 10.770s`, `ok …/internal/gateway
4.084s`, `ok …/cmd/maquinista 8.206s`.

### C6 — PR #185 is open and stamped on the target task

```
gh pr view 185 --json state,title,url,headRefName,baseRefName
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='9473a5eb-20b8-431d-96da-dde2df6be75a';"
```

Observed: `OPEN | [MAQ-88] Stateless maquinista-ui deployment on brisakube |
https://github.com/maquinista-labs/maquinista/pull/185 | maq88 -> main`; target
task `review | …/pull/185 | open`.

### C7 — zero credential in the UI deployment

```
cd /home/barceloneta/code/maquinista.maq88/maquinista-ui/deploy && \
  grep -R -n -E 'DATABASE_URL|PG(USER|PASSWORD|HOST|DATABASE)|postgres(ql)?://' \
  deployment.yaml service.yaml ingress.yaml kustomization.yaml
```

Observed: no matches in the manifests (`grep` exits 1). The docs and `gate.sh` mention the credential names only as the thing they forbid. The Deployment's only data-path env is `ROUTER_URL`;
the direct-Postgres route handlers survive only as the embedded-binary
fallback that MAQ-89 retires.

### C8 — transition provenance: typed verbs only

Transitions used: `git` (fast-forward, replay mutations, commit, push),
`gh pr create`, `maquinista tasks set-pr`, `maquinista tasks release`,
`maquinista tasks mark-review`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, or `merge_queue` (state changes are read-only SELECTs).
