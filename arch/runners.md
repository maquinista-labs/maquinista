# Runners

## What a runner is

A runner is the interactive AI process that lives inside a tmux window.
maquinista treats runners as interchangeable at the protocol level: it
sends keystrokes in, reads transcript output out.

Four runners are supported:

| Name | Binary | Resume flag | Soul injection |
|------|--------|-------------|----------------|
| `claude` | `claude` | `--resume <session_id>` | `--system-prompt "$(maquinista soul render <id>)"` |
| `openclaude` | `claude` | `--resume <session_id>` | same as claude |
| `opencode` | `opencode` | `--session <session_id>` | not supported |
| `pi` | `pi` | sessionless (pi sessions are per-turn) | `--system-prompt` flag |
| `brisar-bridge` | `brisar-bridge` | none (sessionless) | none — persona lives in Brisar's published snapshot |

The `runner_type` column on `agents` records which runner owns the window.
`cfg.DefaultRunner` is the system-wide default; individual agents may
override it. `brisar-bridge` is never a default or fallback: it is a
per-persona runner minted deliberately (one agents row per tenant
persona, ADR-0014 §runner contract).

## Launch command

`resolveRunnerCommand` (`cmd/maquinista/spawn_topic_agent.go`) builds the
shell command line for a given runner:

1. Fresh start, no soul → bare runner binary with `AGENT_ID` env var.
2. Fresh start, has soul → append `--system-prompt "$(maquinista soul render <id>)"`.
   The shell substitution runs at launch time so the soul is always
   current; no prompt file on disk.
3. Resume (`session_id` set) → append `--resume <session_id>` (or
   `--session` for opencode). Soul injection is skipped — the resumed
   session already carries the original system prompt in its history.

`AGENT_ID` and `RUNNER_TYPE` are always injected as env vars so the
SessionStart hook can identify the agent.

## Readiness detection

After `tmux.NewWindow`, `agentspawn.WaitForReady` polls the pane for up to
15 s with two layers (MAQ-299):

1. **Text markers** (`runnerReady`):
   - Claude / OpenClaude: `❯` chevron at line start, or `"bypass permissions on"` text.
   - OpenCode: `"Build "` status bar.
   - brisar-bridge: the REPL banner `brisar-bridge ready` (not a TUI — the banner is its only marker).
   - Any runner: `─`/`━` chrome separators (pi draws them like Claude).
2. **Smart liveness probe** — when no marker appears: `#{pane_current_command}`
   (the runner or `node` still owning the pane's foreground) and, for pi,
   session-store growth (the transcript file appears ~1s after boot under
   `$PI_CODING_AGENT_DIR/sessions/<cwd-slug>/`). A pane answering either
   probe is UP → treated as ready, prompt delivery proceeds.

This exists because pi's slow cold boot outdraws the text markers: panes
that were up and functional were declared dead at 15 s, and the
watchdog/self-heal then requeued the silent rows as fresh `-rN` agents
(the 23:20 07/12 `-r4/-r5/-r7/-r8` churn).

If the smart probe still finds nothing after 15 s, the pane is genuinely
dead: `SpawnFresh` retries ONCE in place (kill + re-open + wait, 2 s
backoff), then flips the agents row to `dead` and returns
`ErrRunnerNotReady`. `taskscheduler.DispatchOne` parks the task
`pending_approval` on that class instead of reverting to ready — a dead
runner never requeues into another `-rN` round. Topic-agent spawns
(tier-3) and reconcile keep the legacy warn-only behavior on timeout (no
`-rN` minting exists there).

## Transcript tailing

The monitor (`internal/monitor/`) polls each runner's transcript source
on a configurable interval. Each source knows how to find and tail the
JSONL output for its runner type:

- `ClaudeSource` — reads `.claude/projects/` JSONL files.
- `OpenCodeSource` — reads OpenCode session files.
- `OpenClaudeSource` — reads OpenClaude session files.
- `PiSource` — reads `$PI_CODING_AGENT_DIR/sessions/<cwd-slug>/*.jsonl`.
- `VMSource` — reads the firecracker provider's per-VM transcript mirror
  (`<RunDir>/<agentID>/transcript/*.jsonl`), sniffing the guest runner's
  own format (claude or pi).
- `BridgeSource` — reads `BRISAR_TRANSCRIPT_DIR/<agents.id>.jsonl`
  (default `~/.brisar-bridge/transcripts`), the brisar-bridge's
  synthetic transcript.

Transcript events with `role=assistant` and `contentType∈{text,thinking}`
are passed to `OutboxWriter`, which appends them to `agent_outbox`.

That filter means `agent_outbox` is an **emission log**, not a transcript:
tool calls, tool results, and non-assistant turns never reach it, and the
session JSONL lives only on the (bounded-lifetime) VM/box disk (ADR-0022).

Terminal runner errors are the other deliberate exception: the transcript
tail detector sees `stopReason=error` entries (which the parser drops) and
emits a dashboard-only `turn_error` bubble naming the error. It fires on the
first terminal error, before the N-consecutive pipeline hand-off, and never
writes `agent_outbox` — the watchdog must still see the leg as stalled
(MAQ-517, extending MAQ-357/447).

**ADR-0032 transcript persistence (implemented).** The monitor also sweeps
terminal agents (`stopped`, `archived`, `dead`, `failed`, `frozen`, plus
rows released to `idle` by the done verb — `last_task_id` preserves the
leg's task association after `task_id` is cleared) and copies every
host-side transcript file into the `transcripts` table
(`internal/transcriptcapture/capture.go`, migrations 074–075). The same
capture call is wired into the terminal transitions — the pipeline retire
kill seam (reviewer/merger verdicts, freeze/egress retires), gateway/CLI/bot
stop and archive, sidecar stop, and the reconcile VM-destroy sweep — so a
destroy cannot beat the throttled monitor sweep (which remains the
backstop). The kill-seam capture runs before the tmux/VM teardown, so a
reviewer or merger verdict cannot reap the mirror first. Sources: the firecracker
mirror `<RunDir>/<agentID>/transcript/*.jsonl` (and the run dir named by
the VM handle), claude/openclaude `~/.claude/projects/<project>/<session>.jsonl`,
pi `$PI_CODING_AGENT_DIR/sessions/<cwd-slug>/<ts>_<uuid>.jsonl`, and
brisar-bridge `<BRISAR_TRANSCRIPT_DIR>/<agent>.jsonl` (+ `.prev.jsonl`).
Capture is host-side only (no guest cooperation, ADR-0021), is idempotent
per `(agent_id, path, sha256)`, and skips a file that has not grown since
its last captured version. It no-ops unless
`MAQUINISTA_TRANSCRIPT_PERSIST=on` (**default off**). The gateway exposes
`GET /agents/:id/transcripts` + `/:tid` for the UI Transcript view (the list
is bounded with `limit`/`offset` paging); the chat tab remains the
inbox/outbox emission log. Compaction/retention is a
later ADR; opencode's SQLite session store is an **explicit deferred
follow-up card** (ADR-0032 §Derived Cards), not part of this implementation.

**VM mirrors are consumed on persist, not on read (MAQ-443).** A tmux pane's
scrollback remains re-readable, but a VM mirror is only a byte offset away
from being permanently skipped. `VMSource` therefore defers its watermark:
`ReadNewEntries` returns the next offset, and `monitor.poll` advances the
monitor-state offset only after `OutboxSink.FlushSessionAcked` commits the
row. The outbox write and a `monitor_persisted_messages` ledger row (source
session key + transcript message id) commit atomically; a failed write leaves
the watermark put and the same bytes are re-read next poll. On every monitor
boot `ReconcileVMHistory` walks all mirrored agents — discovery no longer
uses the 15-minute freshness TTL as an index gate, so stopped/hibernated VMs
stay in the sweep. It adopts pre-ledger outbox text, and resets a tracked
watermark to zero whenever the mirror contains an assistant message absent
from both the ledger and `agent_outbox`. Replay is idempotent via the ledger,
so a crash, deploy or long VM pause cannot silently truncate chat history.

## brisar-bridge (ADR-0014 P1)

The bridge is the only new moving part the Brisar integration adds:
real tenant brains ride the existing conveyor. One `agents` row per
tenant persona (`agent_id` maps the account ig/wa).

- **Pane process** — `brisar-bridge --serve` (a REPL, not a TUI): one
  turn per stdin line; the sidecar's send-keys drive works unchanged.
  Banner `brisar-bridge ready` is the readiness marker in
  `agentspawn.runnerReady`. One-shot shape: `brisar-bridge --serve
  "prompt"` (argv prompt → reply on stdout → exit 0).
- **Brain seam** (`internal/brisar`) — HTTP `POST <BRISAR_API_URL>/v1/turn`
  (tenant, agent, text; Brisar resolves the published snapshot and its
  own 20-msg window — the bridge stores NO history, ever). `echo` brain
  for wiring tests. Text-only by contract: effects stay in Brisar.
- **Synthetic transcript** (`internal/brisar/transcript.go`) — per turn
  the bridge appends system/user/assistant JSONL lines so the monitor
  and outbox extraction work unmodified. Rotated to `<agent>.prev.jsonl`
  per pane epoch; session header backfills `agents.session_id`.
- **Binding** — deterministic: transcript path derives from `agents.id`
  (no mtime races; the pi lesson does not apply here).
- **P3 gate** — `BRISAR_TENANT_KIND=external` is refused with exit 3
  unless `BRISAR_SANDBOX_ISOLATED=1` (set by the firecracker guest
  profile in `internal/sandbox/runner` — the guest IS the flip). On the
  unisolated tmux path only internal tenants run.
- **Config** — `BRISAR_API_URL`, `BRISAR_API_TOKEN` (never logged,
  never in transcripts), `BRISAR_TENANT_ID`, `BRISAR_TENANT_KIND`,
  `BRISAR_TRANSCRIPT_DIR`, `BRISAR_WINDOW`, `BRISAR_BRAIN_TIMEOUT`,
  `BRISAR_BRAIN=http|echo`, `BRISAR_ECHO_DELAY_MS`.
- **Build** — `make brisar-bridge` (static: `CGO_ENABLED=0`, the
  candidate guest binary for the P3 microVM).

## Sidecar (future)

The long-term design replaces the monitor + mailbox_consumer pair with a
per-agent `SidecarRunner` (`internal/sidecar/sidecar.go`). The sidecar
owns both the inbox drive loop and the transcript tail for exactly one
agent, keeping `in_reply_to` causally correct. See
`plans/active/per-agent-sidecar.md`.

## TODO

- [ ] Document runner env overrides (EnvOverrides())
- [ ] Document OpenCode session discovery
- [ ] Sidecar wiring once per-agent-sidecar.md is implemented
- [ ] Pi / embedded runner integration (plans/active/pi-integration.md)
