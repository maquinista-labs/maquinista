# ADR-0022: Bounded sandbox VM lifetime, client-configurable gate workspace root, and the per-round disk diet

- **Status:** Accepted (2026-12-10; amended 2026-12-14 by MAQ-295)
- **Date:** 2026-12-10
- **Deciders:** repo owner
- **Scope:** sandbox VM lifecycle (spawn → verdict → stop), firecracker ownerless-VM reaping, gate/merge-up workspace temp-root resolution (`mergegate.go`, `mergeup.go`, `config.go`, `cmd_start.go`), rootfs size and per-VM disk cost. NOT in scope: MAQ-290 suspend/hibernate design (vmstate disk cost noted as a revisit trigger), pipeline role substrate decisions (ADR-0021), `/tmp` partition resizing, the doctor D5 session sweep (disabled by design, MAQ-284).
- **Depends on:** ADR-0010 (sandbox.Provider seam), ADR-0014 (microVM sandbox; egress proxy + no-credentials-in-guests), ADR-0021 (pipeline roles host-bound through P7; reviewer/merger are the VM legs), MAQ-293 (orphan sweep), MAQ-295 (rootfs size policy; supersedes the diet), MAQ-304 (P5 cutover; the churn that surfaced this leak)
- **Executes:** in-session implementation — no Linear cards minted for this ADR; the checklist below is executed directly.

## Context

The measured sandbox lifecycle on barceloneta (2026-12-10, receipts at `origin/main` @ `03cb477`; the production binary was built from `3390441` — every seam cited below is identical in both):

1. **Every VM round spawns a fresh VM and nothing stops it.** Each reviewer/merger round creates a new runDir with a materialized `disk.img` (~455M, du ~600M, from a 1.5G sparse rootfs copy). `fcProcess.Stop()` — which removes the disk copy (launcher.go:240-251) — is called only on half-boot failure (provider.go:222), error paths (provider.go:254) and one instance path (instance.go:261). **No post-verdict or post-respawn stop path exists**: a VM that completes its round keeps running forever.
2. **Respawn churn multiplies the leak.** The first-token-stall respawn re-issues the reviewer every ~10 minutes (dispatch.go:642,673: "first-token-stall respawn — review_rounds untouched"), leaving every predecessor VM alive. Measured 08:55 UTC: **23 live firecracker processes**, oldest 3h11m, an e2e VM 2d10h old, and **9 live VMs for a single reviewer** (task 73b9c2b5, rounds r3–r11).
3. **Box effect:** 15.5G RAM with 11.7G in swap; `~/sandbox-run` at 24 runDirs / 12G, growing ~600M per round while the churn lasts.
4. **The MAQ-293 orphan sweep is healthy — it is not the leak.** It is wired for boot and periodic sweeps (cmd_start.go:293-299, 107 firecracker-arm passes today, orphan grace 5m confirmed) and correctly refuses to collect dirs whose runDir is bound to a live FC process (orphan.go liveProcRunDirs — the same authority the dashboard derives "running" from). The 23 measured VMs are alive, so the sweep skips them by design. The leak is **unbounded VM lifetime**, not a broken collector.
5. **The gate workspace is the secondary hot spot:** `mergegate.go:169` and `mergeup.go:201` call `os.MkdirTemp("", prefix)` → TMPDIR → `/tmp`, a separate 2.8G partition. One PR-review peak (clone + `go test`) filled it to 90% at 02:51. `~/sandbox-run` already lives on the root partition (58G) — the gate workspace belongs on the same budget, and it should be resolvable per client rather than hardwired to `os.TempDir()`.
6. **Paused sessions cost disk, not less.** No suspend exists today (MAQ-290). When it lands, a suspended VM's vmstate ≈ guest RAM: pausing costs MORE disk than stopping. Round-end release is the invariant regardless of MAQ-290.

## Options considered

### Release / VM lifetime

| Option | Verdict | Effort |
|---|---|---|
| **A. Trust the MAQ-293 orphan sweep alone** | Rejected: it works, but correctly skips live-bound dirs — and live VMs are the leak. | — |
| **B. Post-round Stop() + ownerless-VM reaper** | **Chosen.** The spawn path owns its instance through the verdict; the doctor arm reaps procs nobody owns. | S |
| **C. Suspend idle VMs (MAQ-290) instead of stopping** | Rejected for now: vmstate ≈ guest RAM makes pausing cost more disk than a stop. Revisit when MAQ-290 lands. | M |

### Workspace temp root

| Option | Verdict | Effort |
|---|---|---|
| **A. Resize `/tmp`** | Rejected: host surgery for what is a resolution-order problem; `/tmp` stays the fallback. | M |
| **B. Env-only host override** | Chosen as the host-level fallback layer only (not per-client). | XS |
| **C. Per-client `.maquinista/config` `workspace_tmp_dir`, resolved env → config → default** | **Chosen.** | M |
| **D. Keep `os.TempDir()` for all clients** | Rejected: 2.8G `/tmp` is below one PR-review peak. | — |

### Round cost

| Option | Verdict | Effort |
|---|---|---|
| **A. Tolerate ~455M materialized disk per round** | Rejected: under the P5 cutover (MAQ-304) every pipeline leg is a VM leg — rounds × legs multiply the leak. | — |
| **B. Rootfs diet to ≤512M baked (MAQ-295)** | **Rejected — 512M ENOSPCs at stage-in (see amendment).** | S |
| **C. Overlay COW scratch (read-only base + small per-VM scratch)** | Chosen as follow-up ticket. | M |
| **D. Per-role sizing + serial.log cap (MAQ-292/294)** | Chosen; rides along. | S |

## Decision

### Layer 1 — Bounded VM lifetime (release on round end)

1. **Post-round stop.** The spawn path keeps its `fcProcess` handle; when the round's verdict is processed OR the leg is re-issued (respawn), the pipeline calls `Stop()` on the replaced/completed instance (disk.img removal included, per the no-orphan rule).
2. **Ownerless-VM reaper.** A periodic pass in the doctor's firecracker arm builds the live-proc bound set (reuse `liveProcRunDirs`), diffs it against the sessions the orchestrator can still attach (sidecar/monitor liveness + `Attach` probe), and for FC processes bound to runDirs with no live owner for ≥ `reaperGrace` (default 30m) sends SIGTERM; `SweepOrphans` collects the disk on the next tick. `sandbox-run-e2e` is outside the production runDir and expires by age.
3. **MAQ-293 sweep stays** as the dirty-death net (crash / SIGKILL / hand-killed FC), validated live on 10/12.
4. **Immediate ops before the code lands:** collect the measured 23 ownerless VMs and stale rootfs backups — guard: skip any runDir whose sidecar/monitor shows fresh activity (r11 proves legs do come back via respawn). Vigia thresholds: `sandbox-run` warn 4G / crit 6G; live FC processes warn >5 / crit >10; swap used crit >12G.

### Layer 2 — Client-configurable workspace temp root, off `/tmp` for our instance

Resolution order: `.maquinista/config` of the served repo (the ADR-0016 registry seam) key `workspace_tmp_dir` → env `MAQUINISTA_WORKSPACE_TMP_DIR` (host-level) → `os.TempDir()` (today's behavior, unchanged for every other client). Both consumers switch to `MkdirTemp(root, prefix)` — mergegate.go:169 root and mergeup.go:201 dir — with prefix, cleanup semantics (defer RemoveAll) and leak-check tests re-pointed to the resolved root. Our instance: `/home/barceloneta/maquinista/tmp/` (root partition, 58G budget; `/tmp` stays 2.8G). Dir auto-created 0700 on start.

### Layer 3 — Per-round cost diet

MAQ-295 evaluated the rootfs diet and **rejected a ≤512M baked base**; the pipeline-capable floor is **≥1536M** (see the amendment below). Follow-up ticket: overlay COW scratch — read-only base rootfs plus a small (64–128M) per-VM scratch via overlayfs in-guest, dropping the per-round materialized disk from ~455M to MBs; the prerequisite mindset for the P5 cutover. MAQ-292 per-role sizing and MAQ-294 serial.log cap ride along.

### Amendment (2026-12-14): rootfs size policy (MAQ-295)

Layer 3 option B is **superseded**: a 512M pipeline image was tried on the P5
cutover and hit ENOSPC during pre-boot stage-in. The pre-MAQ-492 baked base
content was already ~398.7 MiB, leaving no room for the RO stage
(`worktree.tar` + `task.bundle`) or the RW stage (`task.pack` + `task.meta`).
MAQ-492 adds a measured ~381 MiB installed proof toolchain (base ≈780 MiB),
which makes overlay COW / content pruning *more* valuable, not the 512M diet:
keep pipeline-capable images at **≥1536M**. The disk-cost lever is content
pruning / overlay COW, not the sparse image's apparent `SIZE` (shrinking
`SIZE` leaves the allocated content blocks unchanged).
Receipts: `docs/run-logs/2026-12-14-maq295-rootfs-policy.md` and
`docs/run-logs/2026-12-28-maq492-guest-proof-toolchain.md`.

## Task checklist (SD- prefix; in-session, no cards minted)

- [ ] SD-1: post-verdict/post-respawn `Stop()` on the replaced/completed reviewer/merger instance (completion + dispatch respawn paths).
- [ ] SD-2: ownerless-VM reaper in the doctor firecracker arm (liveProcRunDirs diff vs attachable sessions; SIGTERM + SweepOrphans next tick; `reaperGrace` 30m).
- [ ] SD-3: ops cleanup of the measured 23 ownerless VMs + stale rootfs backups (guard: fresh sidecar/monitor activity).
- [ ] SD-4: vigia thresholds — sandbox-run (4G/6G), FC proc count (>5/>10), swap (>12G).
- [ ] SD-5: workspace temp-root resolution in `config.go` + `mergegate.go`/`mergeup.go` switch + leak-check tests re-pointed; unit tests for the three-step resolution.
- [ ] SD-6: our instance → `/home/barceloneta/maquinista/tmp/` (env in `.env`, dir creation, arch note).
- [x] SD-7: rootfs diet rebuild + bake + fleet restart — closed as superseded by MAQ-295 (512M rejected; keep the ≥1536M image, no diet bake).
- [ ] SD-8: mint the overlay COW follow-up ticket (structural; not in-session).

## Effort estimate

| Task | Size | Estimate |
|---|---|---|
| SD-1 | S | half-day |
| SD-2 | S | half-day |
| SD-3 | XS | 30 min |
| SD-4 | XS | 15 min |
| SD-5 | S | half-day |
| SD-6 | XS | 15 min |
| SD-7 | S | half-day |
| SD-8 | XS | mint only |

**Load-bearing assumption to falsify first:** the 23 measured VMs are truly ownerless — no session will re-attach them. Falsify by diffing the bound set against sidecar/monitor liveness for one full `reaperGrace` window BEFORE SD-3 kills anything.

## Revisit triggers

- MAQ-290 suspend lands (vmstate cost re-opens the release-vs-pause trade).
- P5 cutover makes every pipeline leg a VM leg (rounds × legs; reaper thresholds re-tuned).
- Third ENOSPC on any partition the vigilance watches.
- First-token-stall respawn rate spikes (churn > 1 respawn / 5 min sustained).

## References

(read dates 2026-12-10; base `origin/main` @ `03cb477`, production binary built from `3390441` — seams identical in both)

- internal/pipeline/mergegate.go:169 — gate clone `MkdirTemp` in TMPDIR
- internal/pipeline/mergeup.go:201 — merge-up worktree `MkdirTemp` in TMPDIR
- internal/pipeline/dispatch.go:642,673 — first-token-stall respawn seam
- internal/sandbox/firecracker/provider.go:59-60 (vmIDRe), :222, :254 (only stop paths), :366 (Attach/adoption)
- internal/sandbox/firecracker/launcher.go:240-251 — `fcProcess.Stop` removes the disk copy
- internal/sandbox/firecracker/orphan.go:56-97 — SweepOrphans: live-proc bound set, grace, snapshot skip
- internal/doctor/doctor.go:140 (DefaultOrphanGrace 5m), :485-515 (firecracker arm), :945 (Run periodic)
- cmd/maquinista/cmd_start.go:293-317 — dcfg wiring + boot sweep + doctor.Run
- internal/config/config.go:39,319-355 — SandboxRunDir resolution
- Measured 2026-12-10 ~08:55 UTC: 23 live FC procs (oldest 3h11m, e2e 2d10h), sandbox-run 24 dirs / 12G, 15.5G RAM with 11.7G swap, journal: 107 firecracker-arm passes today, zero "collected" lines.
