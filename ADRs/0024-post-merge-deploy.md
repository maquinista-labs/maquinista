# ADR-0024: Post-merge deploy through a systemd path unit, with an hourly freshness alarm

- **Status:** Accepted (2026-12-14)
- **Date:** 2026-12-14
- **Deciders:** repo owner
- **Scope:** how a merge on `origin/main` becomes a running barceloneta binary; the drain gate that prevents restarting under live tasks; the hourly binary-freshness check. NOT in scope: replacing systemd, rebuilding the repository CI, per-repo deploy targets (ADR-0016), or the deploy verb's pull/build/migrate/swap/health sequence (MAQ-23).
- **Depends on:** ADR-0004 (barceloneta as execution box), MAQ-23 (`maquinista deploy` verb), MAQ-21 (daemon merge drain), ADR-0022 (pipeline idle/lifecycle assumptions)
- **Executes:** in-session implementation — no Linear cards minted for this ADR.

## Context

The pipeline ends at the merge. On 2026-12-14 the production binary was built from
`4c61855` (13/12 21:55) while `origin/main` was at `d579689` (14/12 20:09). PRs
#173, #175, #176 and #177 were merged and not running — including #177 (the heal
that recovered MAQ-68) and #176 (the repo-mismatch guard). Every useful fix, guard
and heal produced by the pipeline sat inert until a human deployed.

The only thing bridging the gap was the disposable Hermes job
`maq_deploy_sync.sh`, a 15-minute external cron that compared the runtime
checkout's HEAD with `origin/main`, deferred while a task was in-flight, and ran
`scripts/deploy-barceloneta.sh` when its own idea of the queue was empty. It was
explicitly a stopgap: one more observer guessing pipeline state from outside, with
its own cadence and no durable request.

Two constraints shape the mechanism:

1. **The orchestrator cannot deploy itself in-process.** `maquinista deploy`
   stops `maquinista.service`; systemd stops the unit's whole control group, which
   would kill a deploy child before the binary swap. The trigger must therefore
   start an independent unit.
2. **A restart is destructive to tmux panes.** The deploy verb already refuses
   while a live task-bound agent exists — `agents WHERE task_id IS NOT NULL AND
   status IN ('running','idle','working','spawning')`, the liveness predicate
   (`taskscheduler.LiveAgentStatusSQL()`), not the `uq_agents_task_live`
   uniqueness predicate. Post-merge automation must turn that refusal into
   "wait, then retry", never into "restart anyway".

## Options considered

| Option | Verdict | Why |
|---|---|---|
| **A. Keep the external cron, shorten it** | Rejected | It reconstructs pipeline state from outside, has no durable request, and is precisely the stopgap this task retires. |
| **B. CI webhook → box endpoint** | Rejected for now | The box has no public inbound endpoint (home infra; Telegram/GitHub are polled). Exposing one adds auth/public-surface work and a CI configuration change that is out of scope. |
| **C. Pipeline invokes `maquinista deploy` directly** | Rejected | The caller is inside the unit being stopped; systemd kills the child mid-swap. The self-deploy guard exists for this class. |
| **D. systemd `.path` watches a durable request directory; an independent deploy service drains it** | **Chosen** | Pull-based, no public endpoint, survives the orchestrator restart, and the request is durable state rather than a timer's guess. |
| **E. Freshness check also repairs by triggering a deploy** | Rejected | The check's job is to make divergence loud. Repair is the post-merge path's job; a second trigger source would mask a broken path unit. |

## Decision

### 1. Merge → request file

`finishMergeGH` writes one request file after a successful squash-merge, before it
removes the task worktree. `internal/deploy.RequestDeploy` resolves the runtime
checkout the same way the verb does (`MAQUINISTA_DEPLOY_DIR` > binary dir >
`~/code/maquinista` > cwd) and compares it with the merged repo root
(`git rev-parse --git-common-dir`). A merge in a foreign repository is a quiet
no-op, so a task targeting another repo can never redeploy maquinista.

Requests live in `<runtime>/.deploy-requests/<revision>-<random>.request`.
Unique names matter: the path unit can trigger on every merge without one write
racing another consumer's delete. The body is informational; the deploy always
pulls the latest `origin/main`.

### 2. Path unit → independent deploy service

`maquinista-deploy.path` watches
`/home/barceloneta/code/maquinista/.deploy-requests/*.request` and starts
`maquinista-deploy.service`. The service runs `scripts/deploy-on-merge.sh`, which:

- drains every request through `maquinista deploy --wait-idle`;
- removes only the request files it observed **before** the deploy, leaving a
  merge that landed during the build for the next loop;
- keeps requests on failure. The unit has `Restart=on-failure`, so a transient
  failure retries with backoff instead of losing the merge.

The unit is deliberately not `PartOf`/`BoundTo` `maquinista.service`: it must
survive the stop/start it performs.

### 3. Drain gate (`--wait-idle`)

Before the destructive restart, `--wait-idle` polls two facts from Postgres:
no live task-bound agent (`tasks.task_id IS NOT NULL AND status IN
('running','idle','working','spawning')`) and
no `merge_queue` row in `pending`/`merging`. It waits up to
`MAQUINISTA_DEPLOY_WAIT_TIMEOUT` (default 6h, env-tunable), then refuses rather
than restart under work. Because the build can take minutes, the gate is checked
**again immediately before `systemctl stop`**; if work appeared during the build,
the swap aborts and the service retries. `--yes` keeps its existing explicit
override semantics for humans; the automated service never uses it.

This is the "wait for the queue to empty" arm. It needs no new drain mode on the
task scheduler: the merge that triggered the request is already complete, and the
deploy simply waits for any remaining round to finish.

### 4. Hourly freshness alarm

`maquinista-deploy-freshness.timer` runs hourly (persistent, 5-minute jitter) and
invokes `maquinista deploy --check-freshness`. After fetching `origin/main`, the
verb reads the runtime binary's embedded `vcs.revision` — the same value
`go version -m <binary>` prints, read via `debug/buildinfo` so the check needs no
Go toolchain on PATH — and compares it with `origin/main`.

- equal → one informational journal line;
- different, unreadable, or fetch-failed → journal `FRESHNESS ALERT`, a note to
  the Pipeline topic via the stock notifier, and non-zero exit (systemd records
  the failed unit). A stale binary never fails silently.

### 5. Cutover and stopgap removal

The real mechanism is live only after the units are installed and enabled:

```bash
sudo cp scripts/systemd/maquinista-deploy.{path,service} /etc/systemd/system/
sudo cp scripts/systemd/maquinista-deploy-freshness.{service,timer} /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now maquinista-deploy.path maquinista-deploy-freshness.timer
```

Then **delete the external stopgap**: remove the Hermes cron job whose command is
`maq_deploy_sync.sh` (and the script itself). It was never part of this
repository, so its removal is an operator cutover step, not a diff: `hermes cron
list` / the Hermes job registry names the job by `maq_deploy_sync.sh`; delete that
entry after the path unit has deployed at least one merge. Do not leave both
active — two deploy triggers are exactly the two-writer failure the pipeline
drain already removed for merges.

Rollback: disable `maquinista-deploy.path` and the freshness timer; the manual
`ssh barceloneta 'code/maquinista/maquinista deploy'` (and
`scripts/deploy-barceloneta.sh` as playa trampoline) remain.

## Consequences

**Positive:** a merge now ends with a running binary; the request survives daemon
restarts; restart only happens on an idle pipeline; divergence between the binary
and `origin/main` gets an alarm on the operator's existing surface; the disposable
cron is retired.

**Negative / risks:** the deploy service is a new always-installed unit and must be
installed on the box (not done by `git pull`). A continuously busy pipeline can
leave a request pending for a long time; the 6h wait then fails and retries, and
the hourly freshness alarm states the divergence. A broken dashboard bundle still
blocks a deploy deterministically (by design) and now keeps retrying visibly
instead of disappearing; the freshness alarm is the backstop. The freshness check
depends on VCS build stamping — a binary built with `-buildvcs=false` alarms as
unreadable rather than passing.

## Revisit triggers

- A foreign-repo deployment needs its own post-merge deploy target (ADR-0016 R-02
  registry) — the current request is runtime-repo-only by design.
- The box gains a real inbound CI webhook surface; the path unit can stay as the
  local executor while the webhook becomes another request writer.
- Drain waits repeatedly hit the 6h timeout because pipeline occupancy never
  reaches zero — that is a capacity/scheduling issue, not a reason to loosen the
  restart gate.

## References

- `cmd/maquinista/cmd_deploy.go` — `--wait-idle`, `--check-freshness`, drain gate, `BinaryRevision`
- `internal/deploy/deploy.go` — runtime-repo resolution, request files, build-info revision
- `internal/pipeline/merge.go` — `requestDeployAfterMerge` in `finishMergeGH`
- `scripts/deploy-on-merge.sh`, `scripts/systemd/maquinista-deploy.*`,
  `scripts/systemd/maquinista-deploy-freshness.*`
- `arch/deploy.md` — operational model
