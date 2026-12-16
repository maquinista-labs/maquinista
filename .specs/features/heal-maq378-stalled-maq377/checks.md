# Heal MAQ-378 checks

Profile: light

## Intent

Prove the stalled MAQ-377 round got its intended artifact landed through the
machine's own transitions: the target task now carries PR #208 and sits in
`review`; the PR delivers the docs-only dashboard UI v2 plan + mockup board
with no `maquinista-ui/src/**` changes. `$PGURL` is the daemon's
`DATABASE_URL`.

## Checks

### C1 — the card found the exact state

```
psql "$PGURL" -x -c "SELECT id, kind, status, issue_key, task_id FROM operator_cards WHERE task_id='3f2bd4be-c1ac-4c9b-89e0-a8b3b3cba3ca';"
psql "$PGURL" -x -c "SELECT id, status, pr_url, worktree_path FROM tasks WHERE id='3f2bd4be-c1ac-4c9b-89e0-a8b3b3cba3ca';"
psql "$PGURL" -x -c "SELECT id, role, status, started_at FROM agents WHERE task_id='3f2bd4be-c1ac-4c9b-89e0-a8b3b3cba3ca';"
```

Observed before the heal: operator card row 589,
`doctor_stalled_no_artifact | open | MAQ-378`; target task
`pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq377`; one `implementor` agent row,
`dead`.

### C2 — the round finished in the guest but never committed on the host

```
cat /home/barceloneta/sandbox-run/implementor-3f2bd4be-c1ac-4c9b-89e0-a8b3b3cba3ca/transcript/*.jsonl
cd /home/barceloneta/code/maquinista.maq377 && git status --porcelain
git -C /home/barceloneta/code/maquinista.maq377 rev-parse origin/maq377
```

Observed before recovery: the transcript contains the `write` calls for
`docs/design/dashboard-ui-v2.md` (25,589 bytes) and
`docs/design/dashboard-ui-v2-mockup.html` (30,487 bytes), the README `edit`,
the plan `edit`s, the final proof checks, and the `maquinista-done` call at
00:21:36 CET. The host worktree was clean at `c97fc33` with zero commits
ahead of `origin/main`; `origin/maq377` did not resolve. The pre-review gate
observation names exactly that missing ref.

### C3 — the recovered tree satisfies the card contract

```
cd /home/barceloneta/code/maquinista.maq377 && git show --stat --oneline a8d5e9b
cd /home/barceloneta/code/maquinista.maq377 && git diff --name-only 58a25e9..HEAD
cd /home/barceloneta/code/maquinista.maq377 && git status --short -- 'maquinista-ui/src/**' | wc -l
```

Observed: commit `a8d5e9b` changes 3 files (+570):
`docs/design/dashboard-ui-v2.md`, `docs/design/dashboard-ui-v2-mockup.html`,
`maquinista-ui/README.md`. Zero `maquinista-ui/src/**` files changed.

```
cd /home/barceloneta/code/maquinista.maq377
test -f docs/design/dashboard-ui-v2.md && test -f docs/design/dashboard-ui-v2-mockup.html
grep -n 'docs/design' maquinista-ui/README.md
grep -nE 'https?://|src=|@import|url\(' docs/design/dashboard-ui-v2-mockup.html
for f in maquinista-ui/src/components/dash/*; do b=$(basename "$f"); grep -qF "$b" docs/design/dashboard-ui-v2.md || echo "MISSING $b"; done
grep -n '^### Option' docs/design/dashboard-ui-v2.md
for v in Keep Merge Retire Adopt Reject; do printf '%s ' "$v"; grep -c "| \*\*$v\*\* |" docs/design/dashboard-ui-v2.md; done
awk '/^## 6\. Decisions/{f=1;next} f&&/^[0-9]+\. /{c++} END{print c}' docs/design/dashboard-ui-v2.md
```

Observed: both files present; README links both; the mockup has no network
references; all 28 `src/components/dash` files are named (no `MISSING`);
exactly three `### Option` sections; verdict counts
`Keep 25, Merge 5, Retire 2, Adopt 13, Reject 4` (the guest's own post-run
counts); 6 decisions at the end.

### C4 — the branch is based on current main

```
cd /home/barceloneta/code/maquinista.maq377 && git log --oneline --decorate -3
git -C /home/barceloneta/code/maquinista.maq377 rev-parse HEAD origin/main
```

Observed: `a8d5e9b (HEAD -> maq377, origin/maq377)` on top of `58a25e9`
(`origin/main`); the worktree was fast-forwarded from `c97fc33` to
`58a25e9` before the commit.

### C5 — PR #208 is open, mergeable and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq377 && gh pr view 208 --json state,title,url,headRefName,baseRefName,mergeable,body
```

Observed: `OPEN | [MAQ-377] Dashboard UI v2: written plan + mockup board |
https://github.com/maquinista-labs/maquinista/pull/208 | maq377 -> main |
MERGEABLE`; the body carries `## What?` and `## Why?` and cites MAQ-377.

### C6 — the target task left pending_approval through the typed transition

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='3f2bd4be-c1ac-4c9b-89e0-a8b3b3cba3ca';"
```

Observed after the heal: `review |
https://github.com/maquinista-labs/maquinista/pull/208 | open`.

```
psql "$PGURL" -x -c "SELECT kind, agent_id, content, created_at FROM task_context WHERE task_id='3f2bd4be-c1ac-4c9b-89e0-a8b3b3cba3ca' ORDER BY created_at DESC LIMIT 3;"
```

Observed shortly after: the pre-review gate passed on `a8d5e9b`
(`build+vet 5.102s`), the reviewer leg wrote `VERDICT: approve` at
00:44:15, and the target task moved to `ready_to_merge` with PR #208 still
`open`.

### C7 — UI gates

The card's gate condition is "no UI source file changes in this card": C3
shows zero `maquinista-ui/src/**` files in the diff. `make ui-lint` /
`make ui-build` could not be executed on this host because the Makefile's
`node_modules` bootstrap requires Node 22+ and the host has `v20.19.2`; the
target fails before lint/build runs. The PR is docs-only, so neither gate
observes a source change.

### C8 — transition provenance: typed verbs only

Transitions used: `git` (replay, fast-forward, commit, push),
`gh pr create`, `maquinista tasks set-pr`, `maquinista tasks mark-review`.
No SQL `UPDATE`/`DELETE` ran against `tasks`, `agents`, or `merge_queue`
(state changes are read-only SELECTs).
