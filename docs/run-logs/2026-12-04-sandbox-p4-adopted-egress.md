# Sandbox P4-8 — adopted VMs: restart survival end to end + the silent egress root cause

- **Date:** 04/12/2026
- **Host:** barceloneta (e2e dir `~/maquinista-e2e/`, worktree `~/code/maquinista.p4e2e`,
  e2e Postgres `:5434`, run dir `~/sandbox-run-e2e/`); driver session on playa
- **Branch:** `p4-orchestrator` @ `7b308c5..1dff874` (4 commits this round, PR below)
- **Daemons:** #9 (broken env) → #10 (env fixed, old binary) → #11 `1dff874` (PID 128393,
  boot 22:18:26). Production daemon PID 2150041 untouched throughout.

## Verdict

**Every mechanism in the daemon-restart survival chain is now proven on the box —
adopt → promote (`stopped -> running`) → egress re-serve on the stable UDS → transcript
follow resumption → vm session discovery → drive into the guest pi. The chain is
functional end to end: pi receives drives, calls z.ai *through the proxy*, and gets a
real HTTP response. The only remaining blocker is not ours: the z.ai account has no
balance (429 `code 1113`), so a real GLM answer (and the final outbox→Telegram leg)
is pending a funded key.**

Same house pattern as P4-4..P4-7 held yet again: the unit gate passed, and only the live
box surfaced the real bug — and this time the real bug had been **silent since the
spawn feature landed**.

## The root causes

1. **`pool` was built *after* `sandboxProvider(cfg, pool)`** (`cmd_start.go`). The
   firecracker egress factory captures the pool at construction (`RulesForAgent` at
   egress time); with a nil pool it sets `p.Egress = nil` — the *only* branch with no
   logging. So every daemon since the spawn feature silently ran firecracker VMs with
   **no egress factory at all**: attach re-serves nothing, adopted VMs get
   `Connection error.` on every model call, and nothing in the logs explains why. The
   boot log even showed the order plainly ("sandbox backend: firecracker" *before*
   "Database connected (lazy)"); it just wasn't read that way until the /proc environ
   check (cred present) plus total absence of egress lines (even the failure ones)
   left nil-factory as the only survivor. Fix: establish the pool before the provider
   (`1dff874`).

2. **The attach-outcome logging patch dropped the egress closer.** Restructuring the
   success branch to log re-served-for-adopted lost `inst.addCloser(srv)` — Go caught
   it (`srv declared and not used`); the point isn't the vet error, it's that a
   "just add logging" patch deleted the lifecycle half of the change. Fix: restore the
   closer inside the logged branch (`6ade499`).

3. **Env files are code, and ours was corrupted in two ways.** `daemon9.env`'s last
   line had the *unexpanded* `MAQUINISTA_EGRESS_CRED_ZAI="$(grep '^ZAI_API_KEY=' ..."`
   literal glued onto the `MAQUINISTA_TICKETS_API_KEY` line (dump artifact), so the
   loader produced garbage/absent creds; and `SSH_CONNECTION`/`SSH_CLIENT` values
   contain spaces, which make `set -a; . file` try to *execute* them. Fix: rebuild the
   env by splitting the glued line and extracting the real cred from `.env` with the
   same recipe as `gate-all.sh`; drop the `SSH_*` lines. Verified with
   `/proc/<pid>/environ | grep -c '^MAQUINISTA_EGRESS_CRED_ZAI=..+'` = 1 (value never
   printed).

## Environment note (playa)

Playa hit 100% disk mid-round (0 available) — builds died with
`compile: writing output: ... no space left on device`. Freed ~552 MB of safe wins
(`~/.cache/go-build`, stale `/tmp/go-build*` workdirs, three clean+merged maquinista
worktrees via `wt rm`), left sibling scratch and the 5.2 GB churned `state.db` alone.
Structural hogs unchanged: docker 9.4 G, code 27 G, youtuber 8.1 G, sessions 3.0 G.

## Proof on the box (daemon #11, `1dff874`)

- Boot reconcile: `firecracker: egress re-served for adopted e2e-pi` — first time this
  line (or *any* egress line) has ever printed from a daemon; fresh `vmux.sock_5004`
  created at boot time (old `vmux.sock` from spawn day still present, untouched).
- Adoption: `reconcile: e2e-pi pane proven live (adopted); status stopped -> running`,
  sidecar booted with 1 agent sidecar.
- Transcript follow: guest-agent reattached (session pid 281), follow reopened with
  `offset=9223372036854775807` clamped to file size, resumed at the right offset.
- Monitor: `source vm discovered 1 sessions` every cycle (was 0 under the nil factory).
- Drive (inbox → sidecar → pty → pi): `ping` landed — guest pi session jsonl grew
  +625 bytes with the user turn, pi attempted the z.ai call.
- **Egress chain**: pi → absolute-form http through the proxy → z.ai returned a real
  HTTP response to the guest. Control probe: direct `curl` from the host with the same
  key — `HTTP 429 {"code":"1113","message":"Insufficient balance or no resource
  package. Please recharge."}`. The guest pi screen shows the same 429s
  ("Weekly/Monthly Limit Exhausted"), which are exactly the `content: []` assistant
  entries in the session jsonl — the failed-looking turns of the *previous* round were
  this quota death all along, not a proxy fault.

## What's still open

- Funded z.ai key (or reset) → final green drive: real GLM answer in the mirror →
  agent_outbox → relay → channel_deliveries → Telegram topic 11714.
- MAQ-55 update with this run-log.
- playa disk needs a structural pass (docker 9.4 G / code 27 G / sessions 3.0 G;
  `state.db` 5.2 G is owner-run maintenance) — this round only bought working room.
