# ADR-0032: Transcript persistence — full agent conversations stored in Postgres, UI-visible post-mortem

| | |
|--|--|
| **Status** | Accepted (2026-12-24, owner decision in chat: "let's persist for now") |
| **Date** | 2026-12-24 |
| **Deciders** | Otavio (repo owner) |
| **Scope** | In: durable storage of runner transcript files, capture at leg end / stop transitions, gateway API for transcript reads, UI transcript view. Out: compaction/retention/size caps (deferred, later ADR), transcript search/indexing, replay tooling, live-stream format changes. |
| **Depends on** | ADR-0002 (executor port — host-side transcript tailing), ADR-0019/0020 (UI tier zero DB cred; reads only via router→gateway), ADR-0021 (host-bound pipeline — capture must not cross the guest boundary), ADR-0022 (bounded sandbox disk lifetime — the reason transcripts vanish today) |
| **Related** | ADR-0003/0004 (transcript *egress* open questions S-00b/G-00c — superseded for live tailing by the VMSource mirror), MAQ-382 (artifact seam — related transport, not the storage of record), arch/runners.md §Transcript tailing |

## Context

The operator cannot see what an agent actually did after the fact. Today the
only durable record of a conversation is:

- `agent_inbox` / `agent_outbox` rows. The monitor tails each runner's live
  transcript (per-runner `TranscriptSource`; arch/runners.md §Transcript
  tailing) but forwards **only `role=assistant` events with
  `contentType∈{text,thinking}`** to `OutboxWriter`. Tool calls, tool results,
  user/soul-injected prompts, and intermediate model turns never reach the DB.
- The UI agent-detail chat tab renders the merged
  `/api/agents/:id/timeline` (inbox+outbox rows only — arch/dashboard.md). It
  is an *emission log*, not a conversation transcript. This is the reported
  operator complaint: "I click into an agent and cannot see the full
  interaction with the model."

The authoritative transcript bytes exist only inside the runner's session
store: `~/.claude/projects/` JSONL, `$PI_CODING_AGENT_DIR/sessions/<slug>/*.jsonl`,
OpenCode session files. Under firecracker the `VMSource` already mirrors them
host-side (`<RunDir>/<agentID>/transcript/*.jsonl`) for live tailing, but
ADR-0022 bounds VM lifetime: when the VM is stopped/reaped the mirror goes
with it. Stopped, frozen, and failed legs — precisely the ones an operator
wants to audit — lose their transcripts permanently.

Storage-law context: Postgres is the system of record; durable state never
lives in files on disk. A "persist the path and fetch later" scheme dangles
the moment the VM disk is reclaimed.

## Options Considered

| Option | What | Effort | Verdict |
|--|--|--|--|
| A | Status quo — emission log only | 0 | rejected: post-mortem audit is blind exactly when it matters (failed/frozen legs) |
| B | Persist transcript *paths only* (refs), fetch from box on demand | ~0.5d | rejected: violates the storage law and dangles — VM disk is bounded (ADR-0022); the ref outlives the bytes |
| C | Upload transcripts through the MAQ-382 artifact seam, treat artifacts as the store | ~1.5d | deferred as transport option: artifact hosting is opt-in and externally hosted; DB stays the record |
| D | **Chosen:** persist full transcript bytes into Postgres (`transcripts` table) from the existing host-side mirror at leg end / stop transitions, behind `MAQUINISTA_TRANSCRIPT_PERSIST` (default **off**), read back via gateway API + UI view | ~3-4d | chosen: honors the storage law, reuses the capture point that already exists (VMSource mirror input), guest boundary untouched |
| E | Also solve compaction/retention/size caps now | +2-3d | deferred by owner (2026-12-24): "let's persist for now… I can work on compaction later if it gets too expensive" |

## Decision

1. **Capture (host-side only).** At leg end — and on every stop/freeze/archive
   transition — the daemon copies each transcript file from the existing
   host-side mirror (`<RunDir>/<agentID>/transcript/*.jsonl` under
   firecracker; the runner session paths on the box under tmux-native) into
   Postgres. No guest-side cooperation, no new guest API: ADR-0021 boundary
   respected. Capture is idempotent per (agent_id, path, sha256).
2. **Storage.** New `transcripts` table, one row per session file:
   `agent_id`, `task_id` (nullable), `runner` (claude/pi/brisar-bridge; the
   `opencode` session store is explicitly deferred to a follow-up card, not
   captured by this implementation), `round`, `path`, `byte_size`, `sha256`,
   `content bytea`, `captured_at`,
   `capture_reason` (leg-end | stop | freeze | archive | manual). The schema
   lands with a migration + `arch/database.md` catalog entry per the
   doc-drift gate. Compaction, retention, and size caps are **explicitly out
   of scope** (later ADR; the table records sizes to make that decision
   measurable).
3. **Flag.** Everything behind `MAQUINISTA_TRANSCRIPT_PERSIST=on|off`,
   **default off** (Otavio law: capability ships dark until proven). The
   capture hook no-ops when off; no schema change is gated.
4. **Read path.** Gateway endpoint `GET /api/agents/:id/transcripts` (list)
   and `GET /api/agents/:id/transcripts/:tid` (content) over the existing
   `mqn_` scope model; UI agent-detail gains a "Transcript" view rendering
   the raw session JSONL into a readable turn list. The chat tab keeps
   rendering the inbox+outbox timeline unchanged — it is the message log;
   the transcript view is the model-interaction log. Both are labeled as
   such in the UI copy so the two are not confused again.
5. **tmux-native parity.** tmux-backed legs capture from the runner's own
   session paths via the same hook, so parity with firecracker legs does not
   depend on the sandbox backend.

## Derived Cards

- Transcript persistence implementation (capture hook + `transcripts` table +
  gateway endpoints + UI transcript view) — filed as a Linear card gated on
  this ADR's PR merging, `MAQUINISTA_TRANSCRIPT_PERSIST` default off.
- **Follow-up (MAQ-521):** the respawn/stop transition now resolves the
  substrate through the canonical `agents.instance_ref` (ADR-0037) instead of
  overloading `tmux_window`; capture ordering is unchanged (host-side capture
  still runs before the leg is torn down).
- **Deferred follow-up card:** capture OpenCode's SQLite session store. It is
  named in this ADR only as a future runner format; the current
  implementation captures claude/openclaude, pi, and brisar-bridge. Until
  that card lands, `arch/runners.md` must keep flagging OpenCode as not
  captured.

## Effort Estimate

~3.5 dev days total: capture hook + migration ~1.5d, gateway endpoints ~0.5d,
UI transcript view ~1d, tests (idempotent re-capture, flag-off no-op, stop
transition race) ~0.5d.

## Load-Bearing Assumption (falsify first)

The host-side mirror holds the **complete** transcript at capture time — i.e.
the guest runner flushed its session file before the stop transition killed
the VM. Falsify by: capture at stop, diff mirror bytes vs post-reap disk
image (or run a leg that emits N turns and assert N appear in the captured
file). If flushing lags, capture must wait for the runner's EOF marker (same
anchor the turn-end contract uses) before copying.

## Revisit Triggers

- `transcripts` total size crosses ~5 GB → compaction/retention ADR (owner
  pre-authorized this as "later").
- Artifact hosting (MAQ-382) matures to durable storage → move bytes,
  keep DB rows as the catalog of record.
- A runner ships a session format change → `runner`+`format` column drift
  surfaces at capture; new parser only, no schema change.

## References

- arch/runners.md §Transcript tailing (emission filter — the root cause)
- arch/dashboard.md §Timeline endpoints (`/api/agents/:id/timeline`)
- ADR-0022 §disk lifecycle (why transcripts vanish)
- Operator report 2026-12-24 (UI audit: chat tab shows emission log only)
