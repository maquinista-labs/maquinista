# Guest proof toolchain baked: go, make, python3, psql (MAQ-492)

- **Date:** 2026-12-28
- **Host:** implementor sandbox (Alpine 3.21.3 guest, no Alpine minirootfs
  assets and no `/dev/kvm`); the package increment below is measured from the
  exact Alpine 3.21.3 `APKINDEX` with `apk add --simulate -v`, not vibes. The
  host rebuild prints the authoritative stage delta directly.
- **Ticket:** Linear MAQ-492 — bake the proof toolchain into the sandbox
  rootfs.
- **Supersedes:** MAQ-351's "no Go toolchain by decision"
  (`docs/run-logs/2026-12-12-maq351-guest-tooling.md`). `jq` + `ripgrep` stay
  baked; the host gates stay in place.
- **Source:** MAQ-483 resolve leg (18 toolchain-hunt commands, no `go test`,
  a missing `python3` forced an exit-127 helper rewrite to JS, PgContainer
  tests skipped without `psql`).

## Decision

**Bake `go`, `make`, `python3`, and `postgresql17-client` (the Alpine 3.21
name for `postgresql-client`) into the rootfs.** The non-determinism is the
point: every fresh leg re-derives the same missing tools and then substitutes
structural checks for the named proofs. The measured weight is accepted —
proof quality is what the guest exists for. The host merge quality gate and
pre-review compile gate still execute on the pushed tree; the in-guest
toolchain strengthens the leg's own proof, it does not replace the host gate.

The proposed vsock fallback (host-side `make test` runner) was not taken:
the task requires `go version`/`make`/`python3`/`psql` to work in the guest,
and the measured delta (~381 MiB installed) leaves the stage-in fit intact.
Fallback remains a follow-up only if a real deployment measurement shows the
per-VM copy cost is unacceptable.

## Measured size delta

Source: Alpine 3.21.3 index cache on the guest, exact package closure from
`apk add --simulate -v go make python3 postgresql17-client`.

| Measure | Before | After |
|---|---:|---:|
| installed package content (`apk`, base guest) | 91 MiB | 472 MiB |
| installed increment | | **+381 MiB / 400,139,044 B** |
| package payload (download) | | **+139,949,420 B (133.5 MiB)** |

The closure's largest entries (payload / installed):

| Package | Payload | Installed | Why |
|---|---:|---:|---|
| `go` 1.23.9-r0 | 63,636,869 B | 191,647,999 B | compiler + stdlib |
| `gcc` 14.2.0-r4 | 53,056,269 B | 144,103,593 B | `go` package dependency |
| `binutils` 2.43.1-r3 | 3,190,603 B | 10,281,360 B | `go` package dependency |
| `musl-dev` 1.2.5-r12 | 3,429,770 B | 9,916,963 B | `go` package dependency |
| `python3` 3.12.16-r0 | 8,132,166 B | 23,641,341 B | scripts/helpers |
| `postgresql17-client` | 1,326,542 B | 3,198,931 B | `psql` (PgContainer proofs) |
| `make` 4.4.1-r2 | 117,686 B | 231,977 B | repo Makefiles |

The 1536 MiB pipeline floor still holds: base content becomes roughly
780 MiB (pre-MAQ-492 ~399 MiB + ~381 MiB), leaving the RO/RW stage artifacts
inside the image. Per-VM `disk.img` allocated content grows by the same
~381 MiB; `mkrootfs.sh` prints the exact stage/final deltas on every build so
the deployment receipt replaces this index-derived number.

## Changes

- `scripts/mkrootfs.sh`
  - `apk add` now includes `go make python3 postgresql17-client` alongside
    the existing runner/probe set.
  - The presence gate refuses to bake unless `go`, `make`, `python3`, and
    `psql` are executable in the stage (with `node`/`git`/`curl`/`jq`/`rg`).
  - Comment records the superseding decision, the measured closure, and why
    text search is standardized on `rg` (BusyBox `grep` lacks
    `--exclude-dir`).
- `ADRs/0021-task-worktree-guest-boundary.md` — MAQ-492 update: the proof
  wall now has an in-guest toolchain; host gates remain the authority on the
  pushed tree.
- `arch/sandbox.md` — decision 9 updated from "probes only" to the baked
  proof toolchain, with the weight receipt.
- `arch/pipeline.md`, `internal/pipeline/*` comments, `internal/agentspawn`
  comment — no longer claim the guest has no Go toolchain.
- Migration `077_guest_toolchain_souls.sql` — worker/fixer/merger souls run
  the named proofs in-guest when the toolchain is present; delegating to the
  host gate is no longer a substitute for a missing in-guest run.

## Verification (after deploying the rebuilt image)

```sh
go version        # go version go1.23.9 linux/amd64
make --version    # GNU Make 4.4.1
python3 -V        # Python 3.12.16
psql --version    # psql (PostgreSQL) 17.12
rg --version      # ripgrep 14.1.1 (search: use rg, not BusyBox grep)
```

Then a resolve leg on a Go repo must produce the real run, e.g.:

```sh
go build ./...
go test ./...
go vet ./...
```

Host bake gate:

```sh
scripts/mkrootfs.sh ~/sandbox-assets ~/sandbox-assets/rootfs.img 1536M
# must print the guest-packages before/after and final stage/image size lines,
# and refuse if go/make/python3/psql (or jq/rg) are absent.
```

**Deploy duty:** rebuild `~/sandbox-assets/rootfs.img` and roll the fleet;
the currently deployed image still lacks the toolchain.
