# Heal MAQ-330 checks

Profile: light

## Intent

Prove the MAQ-330 finding healed through the machine's own transitions — the
stalled task 367d7a8c carries its PR (the round's already-approved work), the
card resolved without a hand closure, the proofs are green on the merged tree,
and the two newly-surfaced class defects are named with owners. Every claim
names the exact command whose exit code/output settles it (grounded claims, no
prose proofs). `$PGURL` is the prod pool (`DATABASE_URL` of the daemon's env).

## Checks

### C1 — the wedge: approved work + unpushed branch + outbox escape park

```
psql "$PGURL" -c "SELECT created_at, kind, left(content,110) FROM task_context WHERE task_id='367d7a8c-0309-407a-9348-47fcc552c4ca' AND kind IN ('result','verdict') ORDER BY created_at;"
```
Observed: result 15:05:38 ("MAQ-303 landed: …"), `VERDICT: approve`
15:38:16, escape verdict 15:39:23 — `outbox: open_pr failed after 6
attempts: create PR … gh pr create --head maq303: exit status 1`. Pre-push
root-cause proof (taken before the heal pushed):
`cd /home/barceloneta/code/maquinista.maq303 && git rev-parse origin/maq303`
→ `fatal: ambiguous argument 'origin/maq303': unknown revision`; `git
status -sb` → `## maq303...origin/main [ahead 1, behind 4]`. The branch the
PR needs did not exist on the remote; `PRCreate` never pushes.

### C2 — the stalled task now carries its PR and sits in review

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='367d7a8c-0309-407a-9348-47fcc552c4ca';"
gh pr view 122 --json state,title --jq '.state + " | " + .title'
```
Observed: `review |
https://github.com/maquinista-labs/maquinista/pull/122 | open`; PR state
OPEN, title `[MAQ-303] Guest-to-host completion channel via vsock + ADR-0008
amendment (ADR-0021 unblock 2)`, body in the What?/Why? template. Written by
the typed verb `maquinista tasks set-pr` only; `detectStalledSQL`
(`pr_url IS NULL`) can no longer match.

### C3 — the landed PR is the round's approved work, not self-authored work

```
cd /home/barceloneta/code/maquinista.maq303 && git show --stat --oneline 8e62c4a | tail -2
git log --oneline origin/main..origin/maq303 | grep -vc "Merge" 
```
Observed: 8e62c4a — 24 files, +2375/−54 (protocol, completion handler,
`guest_open_pr` outbox kind, ADR-0008/0021 amendments, box proof) authored
by the implementor before the stall; the heal's own commits on the branch
are merge commits only (45be3c2, 3c1ccc8 — conflict resolutions of
MAQ-325/MAQ-318/MAQ-302 against HEAD). The result row (15:05:38) and the
approve verdict (15:38:16) predate every heal commit. The heal landed an
approval that already happened; it did not self-approve.

### C4 — the card auto-resolved, no hand closure

```
psql "$PGURL" -c "SELECT id, status, resolved_by, resolved_at FROM operator_cards WHERE id=294;"
```
Observed: row 294 — `resolved | doctor:healed | 2026-12-09 16:24:46.305171+01`
(the sweep's healed arm fired after `pr_url` landed; nothing was resolved by
hand).

### C5 — proofs green on the merged tree

```
cd /home/barceloneta/code/maquinista.maq303 && go build ./... && go vet ./... && echo OK
go test ./internal/pipeline/            # ok 481.613s (both test sets: guest_open_pr + key-adopt)
go test ./internal/tools/... ./internal/db/... ./internal/completion/... ./internal/sandbox/...
go test $(go list ./... | grep -v internal/pipeline) | grep -c '^ok'   # 49, FAIL count 0
```
Observed: build/vet clean; pipeline ok (481.613s) after removing the stale
orphan clone; tools/tasks ok 21s; db/completion/sandbox trees ok; remaining
49 packages `ok`, zero FAIL lines. The one red seen mid-heal (C7) was
operator-caused, not tree-caused.

### C6 — typed verbs only for task state; the machine re-derived the round

```
psql "$PGURL" -c "SELECT id, status, role FROM agents WHERE task_id='367d7a8c-0309-407a-9348-47fcc552c4ca' AND status <> 'dead';"
```
Observed after `tasks mark-review`: `reviewer-…-r4 | running | reviewer`.
Verbs used: `tasks set-pr` (park → review + pr_url), `tasks release`
(retired 1 stale implementor row), `tasks mark-review` (gate-red recovery,
C8). No raw UPDATE touched `tasks`; the only direct inserts were
observation-kind ledger rows documenting the heal.

### C7 — the gate red was environmental (operator-caused), named honestly

```
psql "$PGURL" -t -A -c "SELECT right(content, 600) FROM task_context WHERE task_id='367d7a8c-0309-407a-9348-47fcc552c4ca' AND created_at > '2026-12-09 16:40' ORDER BY created_at DESC LIMIT 1;"
```
Observed tail: `compile: chdir /tmp/maquinista-gateclone-782702090/tree: no
such file or directory` across every remaining package — the heal's
`rm -rf /tmp/maquinista-gateclone-*` (~16:36) deleted the gate's LIVE clone
(materialized ~16:30 for entry 278) mid-`go test -p 1`. The identical suite
passed locally 16:36–16:44 (C5) and the box is quiet since. Recovery: worktree
aligned to the mergeup-rewritten remote (`git reset --hard origin/maq303`,
tree a strict superset), then `tasks mark-review` (C8). Do not glob-delete
`/tmp/maquinista-gateclone-*` while a gate may run; `owner.pid` (MAQ-275)
tells neighbor from orphan.

### C8 — the second wedge found: gate-failed changes_requested is unwatched

```
psql "$PGURL" -c "SELECT kind, content FROM task_context WHERE task_id='367d7a8c-0309-407a-9348-47fcc552c4ca' AND kind='verdict' ORDER BY created_at DESC LIMIT 1;"
rg -n "AND content LIKE 'VERDICT: request_changes%'" internal/pipeline/dispatch.go   # fixerCandidatesSQL INNER JOIN
rg -n "t.status IN \('review','pending_approval'\)" internal/doctor/tasksweep.go     # doctor watches no changes_requested
```
Observed: newest verdict `VERDICT: approve` (16:29:28) + task
`changes_requested` after the gate red → `fixerCandidatesSQL`'s JOIN LATERAL
on a `request_changes` verdict selects nothing; the doctor's stalled sweep
watches only `review`/`pending_approval`; with `pr_url` set, no leg and no
card class watch the pair — the promised fixer ("Sending it back to the
fixer…", parkGateFailure) can never mint. Recovered via the typed
safety-net verb `tasks mark-review`; the defect itself is named in
plan.md §Remediation for a follow-up ticket (not repaired here, per the
card's no-auto-repair contract).
