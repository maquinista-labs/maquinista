# Deploy — `maquinista deploy`

How already-merged main changes reach the barceloneta runtime. The verb
internalizes `scripts/deploy-barceloneta.sh` (MAQ-23). Since MAQ-360 the
pipeline itself requests the deploy after every merge via a systemd path
unit; the verb waits for the pipeline to go idle, then pulls/builds/migrates/
swaps. See [ADR-0024](../ADRs/0024-post-merge-deploy.md).

> **Target state (2026-12-06):** per
> [ADR-0020](../ADRs/0020-edge-delivery-topology.md) the engine tier
> (orchestrator + gateway + Postgres) is **movable**: it stays colocated and
> relocates as a unit while the public cloudflared-tunnel URL and the k8s
> UI/router tier stay put. MAQ-90 proves the move (hot drill + cold host
> swap); until then barceloneta is the only engine host and this file stays
> box-specific.

## Layout

- **playa** (`~/code/maquinista`) — dev box. Push to `origin/main` = the
  release act. `scripts/deploy-barceloneta.sh` ssh-trampolines itself to
  the box for one-shot manual deploys.
- **barceloneta** (`/home/barceloneta/code/maquinista`) — runtime box.
  systemd unit `maquinista`, User=barceloneta, ExecStart
  `maquinista orchestrator start -F --env .env`, sudo NOPASSWD for the
  restart. Agents live in tmux panes of session `maquinista`.

## The verb

```
maquinista deploy [--dry-run] [--yes] [--wait-idle] [--check-freshness]
```

Runs **on the box**. Repo resolution: `MAQUINISTA_DEPLOY_DIR` > dir of
the running binary (on the box: the ExecStart binary sits in the repo) >
`~/code/maquinista` > cwd. Unit: `MAQUINISTA_DEPLOY_UNIT` > `maquinista`.

Preflight — all refusals are hard except where `--yes` is noted:

1. **Self-deploy guard** — running inside a tmux pane of the
   orchestrator's session (the r1-suicide class: the restart kills the
   caller mid-deploy). `--yes` overrides. Unknown tmux state counts as
   box pane.
2. **Git state** — branch must be `main`; tree must be clean (tracked
   changes break `git pull --rebase` midway); after `git fetch`, local
   main must have **no unpushed commits** (`origin/main..main` empty).
   Being *behind* origin/main is the normal deploy case. Never
   overridable — deploy ships pushed main only.
3. **Workers mid-flight** — `agents WHERE task_id IS NOT NULL AND
   status IN ('running','idle','working','spawning')`: a restart kills
   every tmux pane, decapitating task-bound workers. This is the
   **liveness** predicate (`taskscheduler.LiveAgentStatusSQL()`), not the
   `uq_agents_task_live` uniqueness predicate (`status != 'dead'`): parked
   rows ('stopped'/'archived') still hold the uq slot so a re-claim can
   replace them, but their pane is already gone — counting them as
   mid-flight wedges the drain on zombies while nothing is running (see
   ADR-0024 §3). Refused
   unless `--yes`; swaps are only safe between rounds. DB unreachable ⇒
   refuse without `--yes` (can't verify safety). With `--wait-idle` this
   refusal becomes a drain wait instead: poll until no live task-bound
   agent **and** no `merge_queue` row in `pending`/`merging`, bounded by
   `MAQUINISTA_DEPLOY_WAIT_TIMEOUT` (default `6h`). The check runs once
   before the build and again immediately before `systemctl stop`, so a
   task starting during a multi-minute build aborts the swap.

`--check-freshness` is the hourly guard (systemd timer): fetch
`origin/main`, read the binary's embedded `vcs.revision` (the value
`go version -m` prints), and alarm on divergence. It never deploys.

`--dry-run` prints the plan after running the read-only preflight and
exits 0 — nothing is pulled, built, or restarted.

Execution order:

1. `git pull --rebase origin main`
2. `make build-go BINARY=.maquinista.deploy-next` — staged so the running
   binary is never touched before the swap (§9). The UI is not part of this
   build (it deploys from brisakube). PATH is augmented with
   `/usr/local/go/bin` (go is not on the non-interactive ssh PATH).
3. Staged binary `migrate` — migrations only ever ADD files, so running
   the new binary against the live DB pre-restart is idempotent.
4. Binary swap, runbook §9 order: `sudo -n systemctl stop` → poll
   `pgrep -f 'maquinista orchestrator start'` until clear (60 s cap) →
   `cp` staging over `maquinista` (rename, 0755) → `sudo -n systemctl
   start`. On stop/wait/cp failure the unit is restarted on the old
   binary best-effort before erroring.
5. **Health check gates the exit code** (exit 0 only on green): unit
   must be active (15 s grace), stay active through a 30 s window
   measured from the restart, and `journalctl -u maquinista --since
   @<restart-epoch>` must contain no `panic|fatal|ERROR` lines (same
   grep the script ran; up to 10 shown on failure). Agents are
   reconciled from the DB on start (`reconcile_agents.go`), so no pane
   restoration is needed beyond the daemon restart.

## Post-merge trigger (MAQ-360 / ADR-0024)

The merge executor writes a durable request after a successful squash,
before the task worktree is removed:

- `finishMergeGH` → `internal/deploy.RequestDeploy` drops
  `<runtime>/.deploy-requests/<sha>-<unixnano>.request`;
- a merge in a **foreign repo** is a quiet no-op (the request path only
  exists when the merged repo root equals the runtime checkout, the same
  resolution the verb uses);
- `maquinista-deploy.path` watches `.deploy-requests/*.request` and starts
  `maquinista-deploy.service`;
- `scripts/deploy-on-merge.sh` drains the requests through
  `maquinista deploy --wait-idle`, removes only the request files present
  before the deploy (a merge during the build loops), and keeps them on
  failure so systemd's `Restart=on-failure` retries;
- the service is independent of `maquinista.service` — it must survive the
  stop/start the deploy performs.

The pipeline never invokes the restart in-process: the orchestrator's
control group would be stopped with it. The old external
`maq_deploy_sync.sh` cron is retired at cutover; two deploy triggers are
not allowed.

## Freshness alarm

`maquinista-deploy-freshness.timer` runs hourly (persistent, 5 min
jitter):

```
maquinista deploy --check-freshness
```

It fetches `origin/main`, reads the runtime binary's build info via
`debug/buildinfo` (same `vcs.revision` as `go version -m`), and on any
divergence — stale, unreadable build info, fetch failure — writes a
`FRESHNESS ALERT` journal line, sends a Pipeline-topic note through the
stock notifier, and exits non-zero. It does not repair; the post-merge
path is the repair.

### Installing the units (cutover, once per box)

```bash
sudo cp scripts/systemd/maquinista-deploy.{path,service} /etc/systemd/system/
sudo cp scripts/systemd/maquinista-deploy-freshness.{service,timer} /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now maquinista-deploy.path maquinista-deploy-freshness.timer
```

Then delete the Hermes cron entry whose command is `maq_deploy_sync.sh`
(and the script itself). It was never part of this repository; removing
the external job is the operator cutover step. Rollback is disabling the
path unit + timer — the manual verb and playa trampoline still work.

### Engine self-restart (MAQ-524)

The engine daemon must recover from its own crash, not wait for an operator:

```bash
sudo install -D -m 0644 scripts/systemd/maquinista-restart.conf \
  /etc/systemd/system/maquinista.service.d/restart.conf
sudo systemctl daemon-reload
sudo systemctl restart maquinista
```

The drop-in sets `Restart=always` + `RestartSec=5s`. `systemctl stop` (used by
deploy) resets the restart counter, so a deliberate stop still stays stopped.
The router-side [engine-path watchdog](router.md#engine-path-watchdog-maq-524)
covers the failure modes a process supervisor cannot: a wedged daemon, a broken
tunnel, or a host outage.


## Invariants

- Deploy is **pull-based and push-gated**: the box never ships code that
  isn't on `origin/main`.
- The orchestrator's own binary is only replaced while the unit is
  stopped — no half-old process, no ETXTBSY.
- Restarts are destructive to tmux panes by design; the mid-flight check
  + `--yes` is the only sanctioned manual override, and reconciliation
  (not pane preservation) is the recovery story. The automated path uses
  `--wait-idle`, never `--yes`.
- The path unit, request files and freshness timer are the post-merge
  contract. Do not add a second automated deploy trigger (cron, watcher,
  webhook) beside them without removing the old one.
- The script keeps working as the playa trampoline until the deployed
  binary itself carries the verb; after that, `ssh barceloneta
  'code/maquinista/maquinista deploy'` remains the manual escape hatch.
