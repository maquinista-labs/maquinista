# Heal MAQ-347 — stalled pending_approval MAQ-342 (requeued after the mint fix deployed; round now mints `-r100`)

## Finding

Doctor card MAQ-347 (`operator_cards` row 491, kind
`doctor_stalled_no_artifact`, filed 12:24:12 CET 11/12 by the state-vs-artifact
sweep, MAQ-321): pipeline task `d916fb55-7430-48a7-89b9-62e403b1f1ea`
(`[MAQ-342] [pipeline] Firecracker legs never get the prompt submitted: guest pi
leaves it parked in the input box, leg freezes 30 min later`) sat
`pending_approval` with `pr_url` NULL and no live `agents` row. The heal task
(`bf5c4bbc…`, this task) was minted from the Linear card and claimed by
`healer-bf5c4bbc…`.

## Diagnosis

**This is the same task the earlier MAQ-344 card found, but the state has moved
since that dossier: the mint ceiling is fixed and the containment park is now
releasable.** The sequence:

1. MAQ-344 (`455b1235…`) diagnosed the 09:24:54 hot loop where 99 historical
   dead implementor rows exhausted the old `n < 100` mint. Its fix — remove the
   finite ceiling from both mint paths — landed as PR #139 (`5ef4fad`, merged
   11:46 CET).
2. MAQ-342 was approved at 11:53:30, but the running daemon was still the
   pre-fix binary. It hot-looped `ready → claimed → ready` at ~5/s on
   `mintAgentID: exhausted retries` until the operator parked it
   `pending_approval` at 12:04:23 (verdict row 1226: manual containment to stop
   the queue starvation).
3. PR #143 (`5d51e37`, MAQ-339) merged at 12:06:24 and the daemon was rebuilt
   and restarted at 12:09:11. That binary carries the MAQ-344 mint fix
   (`internal/orchestrator/ensure_agent.go` scans without a ceiling;
   `internal/pipeline/dispatch.go` walks a 1000-entry ladder then tagged ids).
   The post-restart log has no `mintAgentID: exhausted` line.
4. The doctor saw the operator park (row 491 at 12:24:12) but cannot know it was
   intentional containment with the fix now deployed. The missing leg is the
   sanctioned escape: `maquinista requeue`.

There was no recoverable artifact from the earlier rounds. The original
implementor r1 received the prompt once (`agent_inbox` row processed at
09:20:04), produced zero `agent_outbox` rows, and its 142-line transcript ends
after repository reads with no edit/write tool call; the host worktree
`/home/barceloneta/code/maquinista.maq342` is clean at `7a5d62b`. The 98 later
rows were dead-on-arrival mint churn.

## Resolution

Ran the sanctioned typed transition (never a hand `UPDATE tasks`):

```
maquinista requeue d916fb55-7430-48a7-89b9-62e403b1f1ea \
  --by healer-bf5c4bbc-5013-4d77-a015-5e2a9625eccd
```

Observed within one second:

- task left `pending_approval` and was `claimed` at 12:26:18;
- `implementor-d916fb55…-r100` was minted and `started_at=12:26:18` — the exact
  leg the old 99 cap made impossible;
- the VM spawn completed (`backend=firecracker`), the sidecar drove the prompt,
  and the live agent reached `running` with `last_transcript_at` advancing; the
  monitor logged continuous `new_entries` for the leg. This is the first leg of
  this task since r1 that is streaming rather than parked/dead.

The doctor card's auto-resolve arm is therefore met (task leaves
`pending_approval` / a live agent picks it up); the next sweep closes row 491.
No state surgery, no daemon restart, no deploy.

**Not done here:**

- No code change. MAQ-346 (PR #145, in review) is a separate hardening pass
  (single-query mint + park on non-retryable spawn failures); the deployed
  MAQ-344/MAQ-339 mint already makes this requeue total, so it is not a
  prerequisite for releasing the park.
- The round itself still owes its PR; this heal restores the leg that can build
  it, and the normal implementor/reviewer flow owns the artifact from here.

## arch/ impact

None — this dossier records a sanctioned state transition and evidence; no
tables, daemon goroutines, data flows, or routing changed.
