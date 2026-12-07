# Sandbox E2 — concurrent cold boots with distinct per-VM disk.img + stale run-dir recovery (MAQ-300)

- **Date:** 07/12/2026 (~23:37–23:45 UTC+1)
- **Host:** barceloneta — same box/assets as P3/P4 (`~/sandbox-assets/`); gate run dir
  `~/sandbox-e2-run` (plan gate 8: never /tmp); worktree `~/code/maquinista.maq300`, branch `maq300`
- **Ran as:** unprivileged `barceloneta`, KVM via the P0 ACL fix
- **Ticket:** Linear MAQ-300 — "E2 gate test: two concurrent firecracker cold boots with
  distinct per-VM disk.img (MAQ-95 proof gap)"
- **Gap closed:** the per-VM disk fix (`launcher.materializeDisk`, PRs #87/#88) shipped with
  sequential-boot proof only — the KVM gate boots ONE VM at a time, which is exactly the
  shared-rootfs assumption the fix retired. Nothing challenged the new assumption: two boots
  racing the same base image, or a crashed previous run poisoning the next boot.

## Verdict

**E2 gate is green on the box.** Two Firecracker microVMs cold-boot CONCURRENTLY in ~0.95 s
wall (spawn→exec-ready 910/953 ms), each booted from its OWN `disk.img` under its own run dir
(read back from the `config.json` FC actually booted with), CIDs distinct (3/4), neither serial
console carries `Device or resource busy` (nor ext4 errors / panic), both exec channels answer
while the pair is up (1–3 ms roundtrips), and teardown leaves `ORPHAN_CHECK=clean`. A stale
run-dir scene (garbage `disk.img`, stale `config.json`/`serial.log`, dead `api.sock` file, a
**live** `vmux.sock` listener) boots in 874 ms on the replaced image and tears down clean.
`-count=2` back-to-back green; the pre-existing KVM gate still passes (21.4 s) after the helper
fix below.

## Results

| # | Gate (MAQ-300) | Expected | Actual | Gate |
|---|---|---|---|---|
| E2.1 | Concurrent boots, distinct disks | each VM boots its own `disk.img`, never the shared base | `path_on_host` read from each live `config.json`: `…/e2a/disk.img` ≠ `…/e2b/disk.img`, both ≠ `~/sandbox-assets/rootfs.img`, both 1073741824 B apparent (fresh `cp --sparse=always` of the base), CIDs 3/4 | **PASS** |
| E2.2 | No `Device or resource busy` anywhere | neither serial carries the shared-rootfs symptom | grep of both `serial.log` for busy / `EXT4-fs error` / `Kernel panic`: nothing | **PASS** |
| E2.3 | Both VMs answer the exec channel while both are up | concurrent exec roundtrips | `echo E2A_OK_$((40+2))` / `E2B_OK_…` → `E2A_OK_42` (1 ms) / `E2B_OK_42` (2 ms), strict `__EXIT__:0` | **PASS** |
| E2.4 | `ORPHAN_CHECK=clean` after teardown | no FC process, no live socket | both kills ≤5 s; per-dir + run-base-wide FC scan (shape-matched) empty; `api.sock`/`vmux.sock` dead or absent | **PASS** |
| E2.5 | Stale run-dir recovery | crash leftovers must not break the next boot | garbage `disk.img` (planted `MAQ300-STALE-DISK` marker) removed+replaced (marker gone from head, size == base), `config.json` rewritten, stale **live** vmux listener cleared by the launcher, boot 874 ms, exec `STALE_OK_43`, orphan-clean | **PASS** |
| R | Repeatability | stable across runs | `-count=2`: 2.00 s / 2.12 s, all gates green (894/916 ms and 896/960 ms pairs) | **PASS** |
| H | KVM gate regression | helper fix didn't break the existing gate | `TestKVMGate` a–f **PASS 21.4 s** (boot 880 ms, PTY ready 1081 ms, 3× cycles 1028–1044 ms, zero orphans; h skips without `MAQUINISTA_EGRESS_CRED_ZAI`, as before) | **PASS** |

Wall clock for one full E2 run: **~2.1 s** (two concurrent boots + stale leg + teardown).

## What the gate runs (new)

- `internal/sandbox/firecracker/e2_gate_test.go` — `TestE2ConcurrentBoot`, gated by
  `MAQUINISTA_E2_GATE=1` so a plain `go test ./...` never boots a VM. Subtests map 1:1 to the
  E2.1–E2.5 table above. Distinctness is read back from the `config.json` each FC was actually
  launched with (`path_on_host`, `guest_cid`), not assumed from the code path; exec assertions
  use output-only markers (`$((40+2))`) so the typed line cannot satisfy them.
- `scripts/sandbox-e2-gate.sh` — driver next to `sandbox-handboot.sh`: asset/`/dev/kvm`
  preflight, builds the test binary, wraps it in `timeout -s TERM` (TestMain tears tracked VMs
  down and exits 99), then re-verifies with a shape-matched pgrep (`ORPHAN_CHECK=clean`).
- `kvm_gate_test.go` — TestMain now arms on either gate env var; no gate behavior change.

## Found on the box, fixed in the same commit

1. **`gateFCMatching` matched the harness itself** (P3 pitfall redux — "the pattern matches
   its own cmdline"). The helper grepped `pgrep -fa firecracker` for lines containing the run
   dir; the E2 driver runs `firecracker-e2.test` from inside the run dir, so the `timeout` and
   test-binary processes matched and the orphan gate failed on a clean host. Fixed: the match
   now requires the real FC process shape (`firecracker-v…` **and** `--api-sock|--config-file`).
   Real FC processes still match; harness processes never do.
2. **Go's `UnixListener` unlinks its path on `Close()`** — the stale-scene listener's close
   after boot deleted the REAL muxer's fresh `vmux.sock` (exec then dialed ENOENT while the
   muxer was perfectly alive). The crash remnant is now never closed — and kept reachable for
   the whole test, because netFD's GC finalizer would fire the same unlink. Anyone simulating
   live unix-socket remnants in Go will hit this; the test comments carry the trap.
3. **The stale scene must be rebuilt with `os.RemoveAll` first**: a previous run leaves real
   (dead) socket files in `e2stale/`, and writing "stale" bytes onto a socket path is ENXIO
   (`no such device or address`) while `net.Listen` on a dead socket path is EADDRINUSE.

## Notes

- The gate ran while a production VM (`~/sandbox-run-e2e/e2e-pi`) was live on the same host;
  the dir-scoped orphan checks (`runBase = ~/sandbox-e2-run`) correctly excluded it — gate and
  fleet can coexist.
- Per-VM `disk.img` copies are removed by `Stop()` (no orphans on storage either), so nothing
  lingers under the run dir after a green pass; the base rootfs (`1.0G` apparent / `415M` real,
  mtime untouched) is never opened rw by any gate VM.
- Per-VM sparse copies cost ~415 M real blocks each while the pair is up — the admission gate
  (P6) budget already counts per-VM disk.

## Reproduce

```bash
# full gate + driver no-orphan re-verify (~15 s incl. build)
./scripts/sandbox-e2-gate.sh

# or directly (default run dir ~/sandbox-e2-run):
MAQUINISTA_E2_GATE=1 go test -run TestE2ConcurrentBoot -v -count=2 ./internal/sandbox/firecracker
```

Expected tail: `E2 distinct-disk … ✓`, `E2 exec e2a/e2b … ✓`, `ORPHAN_CHECK=clean`,
`E2 stale: stale img replaced … ✓`, driver `ORPHAN_CHECK=clean`.
