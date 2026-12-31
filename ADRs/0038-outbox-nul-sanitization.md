# ADR-0038: Outbox NUL-byte sanitization at the mailbox sink

| | |
|--|--|
| **Status** | Accepted (2026-12-31, Otavio ordered the fix card in-session) |
| **Date** | 2026-12-31 |
| **Deciders** | Otavio (repo owner) |
| **Scope** | In: NUL-byte sanitization of `mailbox.AppendOutbox` payloads (`content` + `mentions`), regression tests at the pgx level, sink delivery guarantee. Out: schema migrations, producer-side encoding changes, broader control-character policy beyond NUL, retro-repair of already-dropped rows, base64 re-encoding of parts. |
| **Depends on** | None (standalone bug fix). Adjacent: ADR-0035 (scheduling/delivery seam receipts), the stale-`in_reply_to` savepoint precedent in `mailbox.go`. |
| **Related** | `arch/database.md`, `internal/mailbox/mailbox.go`, `internal/monitor/sink_outbox.go` |

## Context

All writes to `agent_outbox` go through one seam: `mailbox.AppendOutbox` (`internal/mailbox/mailbox.go:269`, worktree @ `3ac0ac6`). It has four callers:

- `internal/pipeline/notify.go:62` and `:84` (pipeline notifications)
- `internal/sidecar/sidecar.go:311` (sidecar messages)
- `internal/monitor/sink_outbox.go:272` (transcript/monitor sink — the one that loops)

Postgres rejects the NUL codepoint everywhere in a `jsonb` document — any `\u0000` escape raises `SQLSTATE 22P05` ("unsupported Unicode escape sequence") and aborts the statement. There is no schema type that accepts it: NUL (`0x00`) is unrepresentable in Postgres `text` as well.

The failure is live and loud: **45,278 occurrences of 22P05 in the last 24h** of `maquinista.service` journal, every single one from the monitor sink (`outbox sink: append:`). The mechanics: the sink marshals transcript entries into `{parts:[...]}` JSON (`sink_outbox.go:250` area), one entry's text carries a NUL (tool/binary output captured into a transcript), `AppendOutbox` inserts, Postgres rejects, the sink logs the error at `sink_outbox.go:278` and returns `false` — so the claimed batch **replays forever**. One poisoned entry freezes the whole transcript stream and burns a log line every tick.

The function already carries the house precedent for exactly this class of bug: the stale-`in_reply_to` FK hack (`23503` → `ROLLBACK TO SAVEPOINT`, drop the dead link, persist the content anyway, `mailbox.go:289-308`). This ADR extends that doctrine to `22P05`: scrub the unrepresentable codepoint, persist the message.

## Options Considered

| Option | What | Pros | Cons | Effort |
|--|--|--|--|--|
| **A. Sink-level NUL sanitization** (selected) | Scrub `\u0000` escapes (and any raw `0x00`) from `Content`/`Mentions` inside `AppendOutbox` before the INSERT | One seam covers all four callers; no schema/consumer churn; follows the existing savepoint-drop precedent in the same function; content still delivered (one control char → U+FFFD) | Mutates payload (the NUL character itself is not preserved — observability fidelity of one control char); sanitizer must operate on the JSON encoding (escaped `\u0000`), not just raw bytes | **S** |
| B. Base64/bytea re-encoding of raw parts at producers | Producers encode binary-unsafe parts as base64; consumers decode | NUL (and any byte) survives bit-exact | Four producers + every consumer of `agent_outbox.content` changes; reader migration + dashboard changes for a one-character problem; bigger diff, same guarantee | M |
| C. Column-type change (`jsonb` → `text`/`bytea`) | Store payloads in a type that tolerates the escape | — | **None works**: Postgres `text` rejects `0x00` at the protocol level too; `bytea` loses `jsonb` queryability and still needs the full reader migration | M-L |
| D. Per-row savepoint fallback on 22P05 | Catch 22P05 like the FK hack and retry the batch without the poisoned rows | Generalizes an existing pattern; DB stays free of NUL | Lossy by design: drops WHOLE messages instead of one control character; root cause (NUL in payload) untouched, retries and complexity stay | S-M |

## Decision

**Option A.** In `AppendOutbox`, sanitize `m.Content` and `m.Mentions` before the insert: replace JSON `\u0000` escapes (and literal `0x00` bytes, if a caller ever passes pre-marshaled ones) with U+FFFD (`�`). Deliverability over fidelity for one control character — same trade the FK hack already makes for dead reply links.

Rejected: **B** — four producers and every consumer churn for the same guarantee a one-function scrub provides. **C** — no Postgres type accepts NUL; the migration buys nothing. **D** — turns a one-character loss into whole-message drops and keeps the retry storm alive for any *other* error class.

## Implementation checklist (OB-)

- **OB-1** — `sanitizeOutboxJSON` helper + wiring into `AppendOutbox` for `Content` and `Mentions`, before the savepoint. Unit tests: escaped `\u0000` inside a string; raw `0x00` byte; NUL adjacent to multibyte runes (no mojibake); non-string scalars untouched; `mentions` array path.
- **OB-2** — pgx-level regression test against real Postgres (test container): insert with NUL-bearing content → no 22P05, row persists, round-trip shows U+FFFD where the NUL was.
- **OB-3** — soak evidence: `maquinista.service` journal 22P05 count flatlines in the window after deploy; monitor sink queue drains and transcript display advances.

## Effort Estimate

| Task | Size |
|--|--|
| OB-1 | S (half day incl. tests) |
| OB-2 | S |
| OB-3 | observation window (one soak cycle post-deploy) |

**Load-bearing assumption to falsify first:** the only NUL-bearing writer is the monitor sink's transcript marshal path (`sink_outbox.go:272`). Before shipping, capture one offending payload from the journal/replay and confirm it routes through `AppendOutbox`. If any writer hits `agent_outbox` with raw SQL outside `mailbox.go`, the sanitizer must move to a shared helper and cover that path too.

## Revisit Triggers

- A second writer to `agent_outbox` appears outside `mailbox.go` → promote the sanitizer to a shared package and gate every seam.
- Postgres changes the `jsonb` `\u0000` policy (rejected in all supported majors today) → drop the sanitizer.
- U+FFFD noise visibly degrades transcript quality in the dashboard → revisit option B for the specific part type only.

## References

- `internal/mailbox/mailbox.go:269-320` — `AppendOutbox`, savepoint + FK-drop precedent (read 2026-12-31, worktree @ `3ac0ac6`)
- `internal/monitor/sink_outbox.go:272-278` — looping caller, error → `return false` → batch replay (read 2026-12-31)
- `journalctl -u maquinista.service` — 45,278 × SQLSTATE 22P05 in 24h (2026-12-30 → 12-31), all `outbox sink: append:`
- Linear fix card minted with the ADR merge SHA (see card description)
- PostgreSQL docs — JSON types: `\u0000` unsupported in `jsonb`
