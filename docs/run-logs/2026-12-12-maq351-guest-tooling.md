# Guest tooling: jq + ripgrep baked, Go validation stays host-side (MAQ-351)

> **Superseded by MAQ-492 (2026-12-28).** The no-Go-toolchain decision below
> was reversed after MAQ-483: legs burned their time hunting for
> `go`/`make`/`python3`/`psql` and substituted improvised checks. The rootfs
> now bakes the proof toolchain; host gates still execute on the pushed tree.
> See `docs/run-logs/2026-12-28-maq492-guest-proof-toolchain.md`.

- **Date:** 12/12/2026
- **Host:** barceloneta; guest image inspected read-only via `debugfs` on
  `~/sandbox-assets/rootfs.img` (1536 MiB pipeline-capable image, deepseek
  re-bake 11/12)
- **Ticket:** Linear MAQ-351 — guest rootfs ships no Go toolchain, `jq` or
  `ripgrep`; legs cannot run the repo gate inside the VM

## Decision

**Option (a): bake `jq` + `ripgrep`; keep repo validation host-side.**

The second half of the card was already decided by ADR-0021 condition 3
(amended by MAQ-304): guest legs push their branch and the **host** owns the
proof — the merge queue's quality gate runs `go build ./...` + `go test` on
`origin/<branch>`, and the reviewer round reads the pushed tree. Putting a Go
toolchain in the image (~250–400 MB uncompressed, copied into every per-VM
`disk.img` and snapshot) would duplicate a gate that already runs on the exact
tree a squash-merge takes. It buys no stronger proof, only weight/cold-boot
cost. This card therefore closes the omission with explicit contract docs plus
the two cheap probe tools.

`jq` and `ripgrep` are different: they are ~4 MiB installed together, have no
boot cost, and guest legs keep writing JSON/regex probes around them (the live
image fell back to busybox `grep`). They are now part of the bake list.

## Before / after

Package sizes from the Alpine 3.21 `APKINDEX` cache on the live guest
(`S:` = `.apk` payload, `I:` = installed size):

| Package | Version | Payload | Installed | Why |
|---|---:|---:|---:|---|
| `jq` | 1.8.2-r0 | 155,601 B | 356,080 B | JSON probes |
| `oniguruma` (jq dep) | 6.9.9-r0 | 185,677 B | 548,248 B | regex engine for jq |
| `ripgrep` | 14.1.1-r0 | 1,422,830 B | 3,416,168 B | `rg` search |
| `libgcc` / `pcre2` | already in base | 0 B | 0 B | curl/git/node deps |
| **increment** | | **1,764,108 B (1.7 MiB)** | **4,320,496 B (4.1 MiB)** | |

Image-level measurement on the live pre-change rootfs (the deployed 1536 MiB
image; `/work` is host-staged for this leg and not part of the base):

| Measure | Before | After |
|---|---:|---:|
| rootfs used, including staged `/work` | 499,838,976 B (476.7 MiB) | +4,320,496 B content |
| base content excluding `/work` (86,086,225 B) | 413,752,751 B (394.6 MiB) | ≈418,073,247 B (398.7 MiB) |
| image file apparent size | 1,610,612,736 B (1536 MiB) | unchanged (fixed by `mkrootfs.sh` `SIZE`; sparse ext4) |

The package increment is the authoritative delta; the sparse image's apparent
size never changes with content. `scripts/mkrootfs.sh` now measures and prints
the stage content before/after the `apk add` transaction and the final image's
apparent + allocated bytes, so the next host rebuild records the exact
deployed numbers rather than a derivation. (The stage print covers the whole
package transaction — node/git/curl are installed in the same step — while the
table above isolates the jq/ripgrep increment.) **Deploy duty:** rebuild
`~/sandbox-assets/rootfs.img` with `scripts/mkrootfs.sh` and reboot/roll the
fleet — the currently deployed image predates this bake list.

## Changes

- `scripts/mkrootfs.sh`
  - `apk add` now includes `jq ripgrep`.
  - The presence gate refuses to bake unless `jq` and `rg` are executable in
    the stage (alongside `node`, `git`, `curl`).
  - Added before/after stage-content logging around the package install and
    final image apparent/allocated size logging.
  - Comment records the decision and the measured package cost so a future
    "just add Go" change has to confront the weight/ownership tradeoff.
- `arch/sandbox.md` — new decision 9: guest tools are probes only; repo gate
  stays host-side on the pushed tree.
- `ADRs/0021-task-worktree-guest-boundary.md` — MAQ-351 update on the
  condition-3 amendment (no guest toolchain; `jq`/`rg` are probe utilities).
- Existing worker souls already carry the contract ("run proofs where the
  toolchain lives; in a sandbox VM the push is the proof hand-off"), so no
  soul migration is needed.

## Verification

In-guest (after deploying the rebuilt image):

```sh
jq --version     # jq-1.8.2
rg --version     # ripgrep 14.1.1
```

Host bake gate:

```sh
scripts/mkrootfs.sh ~/sandbox-assets ~/sandbox-assets/rootfs.img 1536M
# must print the guest-packages before/after line and refuse if jq/rg are absent
```

Host-side repo gate (the actual proof for guest legs) remains the merge
quality gate: build + `go test` on `origin/<branch>`.
