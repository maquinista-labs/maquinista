# Sandbox P4-8 — the funded-key myth, the empty PATH, and the full-cycle drive (green)

- **Date:** 05/12/2026
- **Host:** barceloneta (e2e dir `~/maquinista-e2e/`, worktree `~/code/maquinista.p4e2e`,
  e2e Postgres `:5434`, run dir `~/sandbox-run-e2e/`); driver session on playa
- **Branch:** `p4-orchestrator` @ `2900ff8..1d9c98f` (3 code commits + run-log, PR below)
- **Daemons:** #12 (morning: pool-order + openrouter bake) → #13 `fd3ac6d` (PID 1650365,
  boot 19:34:48) → #14 `1d9c98f` (PID 1679609, boot 19:58:10, nemotron rootfs).
  Production daemon PID 1515716 untouched throughout.

## Verdict

**P4-8 is closed on the box. Drive #22 (19:59:08) ran the complete chain in one shot,
in 5 seconds: inbox INSERT → sidecar → VM PTY → pi → OpenRouter model → `bash` tool
*inside the guest* (`echo pong`, `isError:false`) → assistant "pong" → transcript mirror
→ monitor → outbox row routed → relay → `channel_deliveries telegram sent`. No funded
key needed: the 04/12 "remaining blocker" (z.ai 1113) dissolved — the OpenRouter free
tier carries the whole chain, and the "final outbox→Telegram leg" is now proven green.**

Same house pattern as P4-4..P4-7, one more time: each unit gate was green and only the
live box told the truth — and today's truth came out of *reading the transcript the
model itself wrote*, not the logs.

## The root causes (3 new, 1 pivot)

1. **The monitor's `runner_type='vm'` is a window marker, not a runner** (`2100012`).
   After a restart the monitor stamps the agent's `agents.runner_type='vm'` (the vm
   transcript source owns firecracker windows, `adoptLiveAgent`). The respawn path fed
   that into `cfg.DefaultRunner`, `resolveRunnerCommand` emitted `env RUNNER_TYPE=vm`,
   and the guest died on boot forever: `sandbox/runner: unknown runner "vm"`. Cold
   restart was therefore impossible while a window existed — spawn #9..#12 all
   silent-failed this way. Fix: ignore `vm` in the override.

2. **The spawn env had no PATH/HOME/TERM — and the guest PTY is replace, not merge**
   (`fd3ac6d`). `guestagent/pty.go` documents the *complete-environment contract*
   (req.Env IS the child env), but the daemon's env never carried a PATH. pi booted,
   reached its model fine (Node falls back to `getpwuid` for its config), then **every
   bash tool call failed with `spawn sh ENOENT`** — while /bin/sh and /work existed.
   The drive-18 "I'm sorry, I encountered an error" *was the model speaking*, not a
   template: the transcript showed two bash attempts, both `ENOENT`, then the apology.
   Proof of fix: `/proc/<pid>/environ` of the fresh pi showed
   `PATH=/usr/local/sbin:…:/bin HOME=/root TERM=xterm-256color`. `withGuestDefaults`
   fills the baseline caller-wins, mirroring `egressEnv`.

3. **The OpenRouter key is over its spend limit — free tier only** (ops finding, no
   fix needed). `GET /api/v1/key` (cred value is `bearer:<token>`, strip the prefix
   before curling): usage $392.30 vs limit $200. Paid GLMs would 402 exactly like the
   z.ai 1113 did; free models bypass the meter.

4. **`google/gemini-2.5-flash-lite:free` answers turn 1 and returns an EMPTY response
   on every post-tool-call turn** (2/2 drives, systematic — not flake). Turn 1: model
   200, calls bash, toolResult lands. Turn 2: `usage 0/0`,
   `errorMessage: "Provider returned an empty response"` — the summary never reaches
   the outbox. Fix: bake `nvidia/nemotron-3.5-lightning:free` (tools, 1M ctx, $0)
   (`1d9c98f`) + rootfs rebuild. First drive on it: full cycle green.

## The drive (19:58–19:59, daemon #14)

- Cold restart with new binary + new rootfs; reconcile spawned fresh
  (`runner=""`, firecracker PID 1679658).
- Drive #22: one INSERT, one poll tick (t+5s):
  `toolResult=1 outbox_pong=c6ae1146 routed=t delivery=telegram sent`.
- Transcript: `toolCall bash {"command":"echo pong"}` →
  `toolResult "pong\n" isError:false` → assistant `{"text":"pong"}`.

## Pitfalls worth keeping

- The egress proxy logs NOTHING per request (adopt success only) — silence in the log
  is not evidence. The evidence lived in `sandbox_egress_audit` (3× `openrouter.ai
  status=200`) and in the guest transcript the model itself wrote.
- `spawn sh ENOENT` in Node = binary missing OR cwd missing OR PATH missing. Here it
  was the third, invisible to every `ls` probe of the guest.
- OpenRouter `/api/v1/key` reports the truth about a key; `/api/v1/models` lists what
  exists; the `:free` pool rotates — check `pricing.prompt == "0"` + `tools` in
  `supported_parameters` before baking a model id into a rootfs.
- playa hit 100% disk (ENOSPC at Go link) mid-session; quick wins yielded 0B (machine
  kept current); the unblock was building the maquinista binary on barceloneta instead
  (commit → push → `git fetch` + `make build-go` there). The structural ~9-10G docker
  pass remains owner-scheduled, not done.

## Ops state (leave-behind)

- e2e daemon #14 (`1d9c98f`) running with nemotron rootfs; VM fresh-booting fine.
- OpenRouter key: free-tier only until the owner tops it up or raises the $200 limit.
- z.ai key: still unfunded (1113); irrelevant while OpenRouter free tier carries e2e.
