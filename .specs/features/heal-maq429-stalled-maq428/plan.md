# Heal MAQ-429 — stalled pending_approval MAQ-428 recovered onto PR #227

## Finding

Doctor card MAQ-429 (`operator_cards` row 628, kind
`doctor_stalled_no_artifact`, filed 2026-12-19 13:35 CET by the
state-vs-artifact sweep, MAQ-321): pipeline task
`61c1e6fb-dfbf-4ccb-978e-599b35ca0bd8`
(`[MAQ-428] Notifications: prefix pipeline cards with a readable action name,
not emoji-only`) sat `pending_approval` with `pr_url` NULL and no live
`agents` row. Worktree: `/home/barceloneta/code/maquinista.maq428`.

## Diagnosis

The task was not abandoned work. Its implementor branch carried four commits
(`4b9c57f`, `dfd239b`, `43573f3`, `a5f8185`) on `origin/maq428`, while the
host worktree had been reset to the spawn base `90d08aa` and no PR had been
opened. The review loop had reached its round cap because the last fixer
aligned some tests with the new action-named wording but left three
regressions:

- `notifyVerdict` tested `landed == "pending_approval"` before the verdict
  itself, so a genuine `needs_human` escalation rendered as the round-cap
  message.
- `TestVerdict_NotifyPerOutcome/needs-human` still asserted the old
  round-cap prose instead of the needs-human card.
- `TestOrphanSweep_RetiresUnrecoverableRow` still searched for the retired
  `orphan sweep` prefix instead of the new `Orphan retired` action name.
- The taskscheduler freeze tests seed short `impl-*` ids, which
  `retiredAction` did not map to the `Implementor` role label.

## Resolution

1. Checked out `origin/maq428` in the target worktree (`a5f8185`), confirming
   the artifact was on the branch and the host worktree was merely stale.
2. Fixed the needs-human verdict arm to emit its own action-named card before
   the round-cap branch; mapped the `impl` id prefix to `Implementor`; updated
   the stale orphan-sweep assertion and the needs-human expectations.
3. Verified the recovered tree: `go build ./...`, `go vet ./...`, and the full
   `go test ./...` suite are green.
4. Pushed `d41cfdd` to `maq428` and opened **PR #227** with the required title
   case and `## What?` / `## Why?` body citing MAQ-428.
5. Stamped the target task through the typed verb `maquinista tasks set-pr`;
   MAQ-428 now sits `review` with `pr_url=.../pull/227` and `pr_state=open`, so
   the doctor card's premise no longer holds.

No SQL write touched `tasks`, `agents`, `operator_cards`, or `merge_queue`;
state reads are read-only SELECTs.
