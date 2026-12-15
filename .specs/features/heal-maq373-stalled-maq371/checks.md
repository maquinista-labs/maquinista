# Heal MAQ-373 checks

Profile: light

## Intent

Prove the stalled MAQ-371 round got its intended artifact landed through the
machine's own transitions: the task now carries a PR and sits in `review`; the
PR caps callback toasts centrally and its tests are green. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card found the exact state

```
psql "$PGURL" -c "SELECT id, kind, status, issue_key, task_id FROM operator_cards WHERE task_id='7366a95d-2195-47da-8080-ab5b514e3137';"
psql "$PGURL" -c "SELECT id, status, pr_url, worktree_path FROM tasks WHERE id IN ('7366a95d-2195-47da-8080-ab5b514e3137','db34c5f8-26ac-4382-8650-31da99919608');"
```

Observed: operator card row 580, `doctor_stalled_no_artifact | open | MAQ-373`;
target task was `pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq371`.

### C2 — the round finished in the guest but never committed on the host

```
ls /home/barceloneta/sandbox-run/implementor-7366a95d-2195-47da-8080-ab5b514e3137-r105/transcript/
cd /home/barceloneta/code/maquinista.maq371 && git reflog --oneline -5
```

Observed: r105's transcript contains the successful `edit` of
`internal/bot/bot.go`, the `write` of `internal/bot/callback_test.go`, and the
`maquinista-done` call. Before recovery the host worktree was clean at
`a575aa1`, so the completion never became a host-visible commit. The
PR-opening leg then failed with `0 commits ahead of origin/main (branch
"maq371")`.

### C3 — the recovered tree implements the accepted contract

```
cd /home/barceloneta/code/maquinista.maq371 && git show --stat --oneline 1a00077
cd /home/barceloneta/code/maquinista.maq371 && git diff origin/main...HEAD -- internal/bot/bot.go
```

Observed: 2 files changed (118 insertions, 2 deletions) — `internal/bot/bot.go`
and the new `internal/bot/callback_test.go`. The diff adds
`callbackToastMaxRunes = 180`, truncates in `answerCallback` itself, and logs
`answerCallback <callback-id>: … full text: <original>` on truncation.

### C4 — touched Go suites are green

```
cd /home/barceloneta/code/maquinista.maq371 && go test ./internal/bot/...
cd /home/barceloneta/code/maquinista.maq371 && go vet ./internal/bot/...
```

Observed: `ok …/internal/bot 2.225s`; `go vet` produced no output.

### C5 — the fake-API test proves the acceptance criteria

```
cd /home/barceloneta/code/maquinista.maq371 && go test ./internal/bot -run TestAnswerCallback -v
```

Observed:

```
=== RUN   TestAnswerCallbackTruncatesLongToast
--- PASS: TestAnswerCallbackTruncatesLongToast (0.00s)
=== RUN   TestAnswerCallbackShortToastUnchanged
--- PASS: TestAnswerCallbackShortToastUnchanged (0.00s)
PASS
```

The long case sends one `answerCallbackQuery`, asserts ≤180 runes with `…`,
and asserts the full 600-rune input and callback id appear in the log. The
short case asserts byte-identical payloads for `Approved`, `Rejected`, and
`Revise: send your feedback in this topic.`.

### C6 — PR #190 is open and stamped on the target task

```
gh pr view 190 --json state,title,url,headRefName,baseRefName,mergeable
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='7366a95d-2195-47da-8080-ab5b514e3137';"
```

Observed: `OPEN | [MAQ-371] Cap callback answer toasts at 180 runes |
https://github.com/maquinista-labs/maquinista/pull/190 | maq371 -> main |
MERGEABLE`; target task `review | …/pull/190 | open`.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (reset, commit, push), `gh pr create`,
`maquinista tasks set-pr`, `maquinista tasks release`,
`maquinista tasks mark-review`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, or `merge_queue` (state changes are read-only SELECTs).
