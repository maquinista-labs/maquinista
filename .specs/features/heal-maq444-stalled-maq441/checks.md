# Heal MAQ-444 checks

Profile: light

## Intent

Prove MAQ-444 healed through the machine's own transitions: the stalled
MAQ-441 now carries PR #237, sits in `review`, and the recovered tree passes
the Go gates the previous review rounds never reached. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=631;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='e20466f6-081b-47ec-af34-ea7eae25c992';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='e20466f6-081b-47ec-af34-ea7eae25c992';"
```

Observed before the heal: card 631 open against MAQ-441; target task
`pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq441`; every agent row dead.

Observed after `set-pr`: target task `review | .../pull/237 | open | 3`;
card 631 `resolved | doctor:healed`.

### C2 — the branch carried the artifact; the host worktree was stale

```
cd /home/barceloneta/code/maquinista.maq441
git log --oneline 3bdd441..origin/maq441
git status -sb
```

Observed before reset: three task commits on `origin/maq441`
(`f7a1d8d`, `23cd664`, `04ad08b`) while HEAD sat at the spawn base
`3bdd441`. After checkout the worktree held the artifact.

### C3 — the blocking regression was reproduced

```
cd /home/barceloneta/code/maquinista.maq441
go test ./internal/soul -run TestCreateFromTemplate_NoDefault_FallsBackToAgentID -count=1
```

Observed before the fix: `ERROR: update or delete on table "soul_templates"
violates foreign key constraint "agent_souls_template_id_fkey"`.

Observed after scoping the delete to the default template: `ok
github.com/maquinista-labs/maquinista/internal/soul`.

### C4 — dashboard asks keep the origin envelope

```
cd /home/barceloneta/code/maquinista.maq441
go test ./internal/sidecar -run TestInboxPromptText_CoordinatorOriginEnvelope -count=1
```

Observed: `ok`; the test now covers a thread-less Telegram ask and a
dashboard ask (`channel=dashboard`, empty chat/thread, non-empty inbox id)
in addition to the original coordinator/system/A2A cases.

### C5 — the recovered tree is green

```
cd /home/barceloneta/code/maquinista.maq441
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test ./...; echo test_rc=$?
```

Observed after the fix: build 0, vet 0, full suite 0 (all packages `ok`).

### C6 — PR #237 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq441
gh pr view 237 --json number,state,title,url,headRefName,headRefOid,baseRefName,body
test "$(git rev-parse HEAD)" = "$(gh pr view 237 --json headRefOid --jq .headRefOid)"
```

Observed: `OPEN | [MAQ-441] Coordinator core: origin/owner schema, agent
seed, topic binding, intake contract | .../pull/237 | maq441 -> main`;
`headRefOid` is `1ad9284`, the healed worktree HEAD. The body carries
`## What?` and `## Why?` and cites MAQ-441.

### C7 — the target task carries the PR through the typed transition

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='e20466f6-081b-47ec-af34-ea7eae25c992';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/237 | open | 3`.

### C8 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=631;"
```

Observed after the sweep: `resolved | doctor:healed`. The card's
auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #237, so the doctor closed the card itself. No SQL write forced it.

### C9 — transition provenance: typed verbs only

Transitions used: `git` (fetch/rebase/push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads are read-only
SELECTs.
