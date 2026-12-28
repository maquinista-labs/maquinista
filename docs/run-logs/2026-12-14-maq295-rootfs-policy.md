# MAQ-295 — rootfs size policy: 512M base evaluation and shared-ext4 decision record

> **Later change (MAQ-492, 2026-12-28).** The proof toolchain
> (`go`/`make`/`python3`/`psql`) is now baked, adding a measured ~381 MiB
> installed. The ~399 MiB base below becomes ~780 MiB, which reinforces both
> conclusions: the ≥1536M floor stays, and the disk-cost lever is content
> pruning / overlay COW, not a smaller apparent `SIZE`. See
> `docs/run-logs/2026-12-28-maq492-guest-proof-toolchain.md`.

- **Date:** 2026-12-14
- **Host:** implementor sandbox (no `/dev/kvm`, no Firecracker assets,
  `mke2fs`/Alpine rootfs assets not present) — no new VM boot was possible
  here; numbers below are the existing measured box receipts, with the
  reproduction procedure for barceloneta.
- **Ticket:** Linear MAQ-295 — "Rootfs policy: document shared-ext4 fix in
  ADR-0010 and evaluate a 512M base."
- **Related:** ADR-0010 (amended with the shared-ext4 incident + per-VM disk
  decision + size policy), ADR-0022 (Layer 3 option B / SD-7 amended to reject
  the diet), MAQ-95 (shared-ext4
  corruption), MAQ-300 (E2 concurrent-boot gate), MAQ-351 (guest tooling
  measurement), MAQ-304 / P5 cutover (512M ENOSPC found live).

## Verdict

**Keep the pipeline-capable rootfs at ≥1536M; reject 512M.** The shared-ext4
failure is fixed by per-VM `disk.img` materialization and is now documented
in ADR-0010. A 512M base is not a viable diet for pipeline images: after the
current bake (node + npm + pi + git + curl + iproute2 + jq + ripgrep ≈399 MiB
of content) there is only ~113 MiB free in a 512M filesystem, while pre-boot
stage-in must fit its role's artifacts under `/stage` before extracting `/work`
and `.git` and removing `/stage`: the RO/reviewer family injects `worktree.tar`
(~46 MiB) + `task.bundle` (~36 MiB); the RW/write-back family injects
`task.pack` (~36 MiB) + `task.meta` with no tar (the pack is the content).
Both exceed the 512M headroom, and the P5 cutover hit this ENOSPC live on 10/12.

Shrinking the `SIZE` argument also does not deliver the hoped-for smaller
`disk.img`: `mkrootfs.sh` uses `mke2fs -d`, producing a sparse ext4 image.
`cp --sparse=always` copies allocated content blocks (~415 MiB), not the
apparent 1.0G/1.5G holes. A 1G→512M apparent change therefore leaves
per-boot allocated bytes and materialize time essentially unchanged; real
savings require pruning content or overlay COW (follow-up ticket in
ADR-0022).

## Evidence (measured on the box)

| Date / receipt | Image | Apparent size | Content / allocated | Boot / startup measurement |
|---|---|---:|---:|---|
| 01/12 P3 (`docs/run-logs/2026-12-01-sandbox-p3.md`) | minimal Alpine + guest-agent, `SIZE=512M` | 512M | ~28M real | cold boot → agent-ready 743–747 ms; exec roundtrip ok — but **before** node/npm/pi/git/jq/rg were baked |
| 07/12 E2 (`docs/run-logs/2026-12-07-maq300-e2-concurrent-boot-gate.md`) | pipeline image, 1.0G | 1,073,741,824 B | base ~415M real; each per-VM `disk.img` fresh sparse copy, same apparent size | two concurrent cold boots 910/953 ms wall (stale-dir case 874 ms); both exec channels 1–3 ms; no ext4/busy errors; orphan-clean |
| 10/12 P5 cutover (`docs/run-logs/2026-12-p5-cutover.md`) | 512M pipeline image (`rootfs.img.bak-512M-maq304`) | 512M | base ~394M | **agent stage-in failed: ENOSPC** — base content + stage artifacts + `.git` did not fit (RW pack-only after the tar was dropped; RO still carries tar + bundle). Rebuilt deployed image at 1536M; pipeline-capable floor recorded as ≥1536M |
| 12/12 MAQ-351 (`docs/run-logs/2026-12-12-maq351-guest-tooling.md`) | deployed 1536M image | 1,610,612,736 B (1536 MiB) | base content excluding `/work`: 413,752,751 B (394.6 MiB) + 4,320,496 B (4.1 MiB) jq/rg ≈ 398.7 MiB | image built/used in production; the 1536M rebuild is the deployed baseline |

### Before / after startup summary

- **Before (1.0G, 07/12):** pipeline agent boots and answers exec in
  874–953 ms; per-VM disk copy ~415 MiB allocated.
- **512M candidate:** pipeline agent startup cannot complete stage-in — the
  guest `/work` bootstrap hits ENOSPC once task artifacts are injected, so a
  boot-success comparison is a failure, not a latency win. (The old 512M P3
  boot that succeeded carried only ~28 MiB of Alpine + guest-agent, none of
  the pipeline tooling or task stage.)
- **After (1536M, current):** startup baseline retained (same rootfs content
  family as the E2-proven image plus the MAQ-351 probes); stage-in fits.

### Why shrinking `SIZE` did not save materialize bytes

`mkrootfs.sh` runs `mke2fs -t ext4 -d "$STAGE" "$OUT" "$SIZE"`: the output
is a sparse file whose apparent size is `SIZE` but whose allocated blocks are
the metadata + staged content. `materializeDisk` copies with
`cp --sparse=always`, which preserves holes and copies only allocated blocks.
Thus 1.0G→512M changes `stat` apparent size only; it does not reduce the
~415 MiB copied per VM or the copy time. The 512M attempt also loses the
headroom the pre-boot stage needs.

## Reproduction on barceloneta (when a new measurement is wanted)

```bash
# 1. Build both images from the same assets (mkrootfs.sh already takes SIZE;
#    a <1536M build now warns about the pipeline floor).
scripts/mkrootfs.sh ~/sandbox-assets /tmp/rootfs-1g.img 1G
scripts/mkrootfs.sh ~/sandbox-assets /tmp/rootfs-512m.img 512M

# 2. Compare apparent vs allocated bytes.
stat -c '%n apparent=%s' /tmp/rootfs-1g.img /tmp/rootfs-512m.img
du -B1 /tmp/rootfs-1g.img /tmp/rootfs-512m.img

# 3. Time per-VM materialization and check sparse allocation.
time cp --sparse=always /tmp/rootfs-512m.img /tmp/disk-512m.img
du -B1 /tmp/disk-512m.img

# 4. Boot via the existing box gates / handboot against each image and read
#    the agent-ready + exec-probe timings; for a pipeline leg, stage a real
#    worktree.tar + task.bundle (RO) or task.pack (RW) and expect 512M to fail
#    with STAGE-IN-FAILED / ENOSPC.
MAQUINISTA_E2_GATE=1 go test -run TestE2ConcurrentBoot -v ./internal/sandbox/firecracker
```

`mkrootfs.sh` now prints the final stage content bytes and the resulting
image's apparent + allocated bytes, so the next rebuild records exact
numbers. `scripts/mkrootfs.sh` also emits a non-fatal warning for any numeric
size below the 1536M pipeline floor (`512M`, `768M`, `1200M`, `1500M`, `1G`, …
all warn; `1536M` / `1.5G` stay clean).

## Changes in this commit

- `ADRs/0010-sandbox-provider-seam.md` — added the shared-ext4 incident
  (MAQ-95: one rw `rootfs.img`, concurrent journal replay, `/bin/sh` ENOENT),
  the per-VM `materializeDisk` decision (PRs #87/#88, E2/MAQ-300 proof), the
  rootfs size policy (512M rejected, ≥1536M pipeline floor, sparse-copy cost
  rationale), and the RO-vs-RW stage-artifact distinction.
- `ADRs/0022-sandbox-disk-lifecycle.md` — amendment supersedes Layer 3
  option B (≤512M diet); SD-7 is closed as superseded, keeping the ≥1536M
  pipeline image.
- `arch/sandbox.md` — decision 8 records the ≥1536M pipeline floor and why
  apparent `SIZE` is not the disk-cost lever; the RW stage-in note now matches
  the pack-only family (no `worktree.tar`).
- `scripts/mkrootfs.sh` — usage note + numeric sub-1536M warning (every size,
  not a fixed spelling list); existing before/after stage/image measurement
  kept as the evaluation instrumentation.
