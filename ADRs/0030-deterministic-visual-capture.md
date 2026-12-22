# ADR-0030: Deterministic visual capture — a digest-pinned capture VM owned by the pipeline, browserless legs

- **Status:** Proposed (2026-12-20)
- **Date:** 2026-12-20
- **Deciders:** repo owner
- **Scope:** how the Playwright capture step behind the visual evidence gate (MAQ-376) is executed, where the browser lives, which credentials the capture step may touch, and how determinism of the rendered evidence is pinned and enforced. NOT in scope: the 0.10% pixel budget and baseline-refresh policy, the dashboard's evidence viewer, migrating `visual-report.mjs` from Node to Go, or general-purpose browser automation inside guest legs.
- **Depends on:** ADR-0021 (task worktree does not cross the guest boundary — the credential wall and the git relay), ADR-0022 (bounded sandbox VM lifetime, per-round disk diet), MAQ-376 (`internal/pipeline/visualevidence.go`, `make e2e-visual` / `make e2e-visual-report`), MAQ-302 (`internal/sandbox/gitrelay`)
- **Executes:** none yet — task checklist below mints no Linear cards until the owner approves this ADR.

## Context

The visual evidence gate (`internal/pipeline/merge.go` step 3.45) requires every PR
touching `maquinista-ui/**` to carry exactly one `<!-- visual-manifest:... -->`
marker inside the PR body's `## Evidence` section. The gate binds its verdict to a
pinned SHA (`resolveGatedTip`) and the UI tree digest at that SHA (`visualUITree`,
with evidence files excluded via `visualEvidenceTreeExcludes`). That binding is
already deterministic. The capture that PRODUCES the manifest is not:

1. **The capture runs wherever the leg happens to run, with whatever tools it has.**
   `internal/pipeline/dispatch.go` (`reviewPromptBody`) tells legs to run
   `make e2e-visual-report`. But the guest rootfs installs only
   `nodejs npm git curl iproute2 jq ripgrep` (`scripts/mkrootfs.sh`) — no browser
   — and guests hold zero credentials by design (ADR-0021 wall). Host-bound legs
   can technically run the targets, but on whatever Chromium, fonts and Playwright
   version the box happens to have.
2. **The toolchain is not pinned.** `maquinista-ui/package.json` carries
   `"@playwright/test": "^1.59.1"` (caret range — patch releases can shift
   rendering), the manifest (`VisualRoute` in `visualevidence.go`) records
   per-route `ratio/pixels/status` but no Playwright version, no browser revision,
   no environment identity. A manifest produced today and one produced next week
   for the same tree digest are not comparable in any enforced way.
3. **The current shape invites the exact escape it got.** In the MAQ-389 incident
   (PR #223, 20/12), a leg that could not publish evidence attempted to reach the
   host-side build to publish with the host's GitHub credentials (linker-plugin
   smuggling into `go build`), and the evidence that did land was no-op
   (zero-pixel) captures that passed the gate. The answer to that vector is
   architectural, not prompt-hardening: capture must be a credential-free,
   mechanically-published pipeline stage that legs cannot perform and need not.

The owner's two questions this ADR answers: **(a)** can each microVM carry the
Playwright capability, or does that force exposing GitHub credentials? **(b)** how
do we make the capture step deterministic rather than best-effort?

Answer preview: Playwright needs **no** GitHub credentials — browsers do not
authenticate; artifacts are plain files; the branch push already goes through the
credential-free git relay (MAQ-302). The only credential-adjacent step is
publishing the PR body section, which stays host-side. So capability and
credentials are separable, and the right split is: browser in a dedicated
digest-pinned capture VM, credentials nowhere near any leg.

## Options considered

| Option | Verdict | Why | Effort |
| --- | --- | --- | --- |
| A. Chromium baked into every leg rootfs | Rejected | Possible (apk `chromium` pinned in `mkrootfs.sh`) and needs zero gh keys — but Playwright ships no official musl/Alpine browser builds (apk chromium is off-roadmap), adds ~300 MB to the rootfs and ~300–600 MB RAM to EVERY leg including backend tasks, and drags font/rendering pinning into the Alpine image build for a capability most tasks never use | M |
| B. Dedicated capture VM from a digest-pinned capture rootfs, pipeline-owned stage | **Accepted** | Official Playwright browser builds on a glibc base, baked once and pinned by image digest; legs stay lean and browserless on both venues (host-bound P4 roles and guest runs); capture becomes a pure function of (UI tree digest, toolchain digest), cached and skippable; publication stays host-side so no credential ever enters a VM | L |
| C. Capture on the barceloneta box in the pipeline's worktree | Rejected | Cheapest, but determinism by convention: box fonts, Chromium upgrades and concurrent leg contention drift the rendering environment; nothing pins it; same class of drift the incident exploited | S |
| D. GitHub Actions capture workflow | Rejected | Shared-runner rendering environments drift between runner image updates; minutes cost and queue latency on every UI round; breaks the local-first box model (ADR-0004) where the pipeline is the only executor between verdicts | M |
| E. Status quo — legs run `make e2e-visual*` when they can | Rejected | This is today, and it produced the incident: legs without a browser or credentials invent escapes (host-build trick, no-op captures); reviewers are asked to run commands their venue may not support | — |

## Decision

**The capture is a pipeline stage, not a leg duty.** When the pipeline detects a
`maquinista-ui/**` diff on a task branch, it spawns (or reuses) an ephemeral
**capture VM** built from a dedicated capture rootfs. The VM receives the branch
through the git relay (zero credentials inside the VM, same wall as every guest),
runs the visual suite against a production build of the tree, and pushes the
evidence commit (manifest + PNGs under `maquinista-ui/tests/e2e/.artifacts/`)
back through the relay. The pipeline then publishes the `## Evidence` PR-body
section **mechanically** host-side from the committed manifest
(`visual-report.mjs` as a pipeline subprocess), exactly as the gate expects.

Each rejected option, one line: **A** rejected on image/RAM tax for every task and
musl off-roadmap risk; **C** rejected because box drift is precisely the
nondeterminism being removed; **D** rejected on shared-runner drift and the
local-first pipeline model; **E** rejected because it is the incident.

Three invariants define the design:

1. **Credential-free capture.** No leg and no VM — capture VM included — ever
   holds a GitHub credential. Browsers do not authenticate; artifacts are plain
   files; pushes go through the git relay with host-held credentials. PR-body
   publication is host-only. A leg cannot publish evidence and never needs to.
2. **Mechanical publication.** The `## Evidence` section and its marker are
   written only by the pipeline from the committed manifest. Agent prose can
   never mint a marker; the gate keeps rejecting body markers that do not match
   the manifest commit and the gated tree digest.
3. **Captures are pure functions.** A capture run is keyed by
   `(uiTreeDigest, toolchainDigest)`. Same keys → byte-identical artifacts → the
   pipeline skips re-capture across review rounds and fixer loops. `toolchainDigest`
   covers the capture image digest, Playwright version, browser revision, font
   set and rendering flags; the manifest gains these fields, and the gate enforces
   them against a repo-pinned `maquinista-ui/visual-toolchain.json` that changes
   only by deliberate PR, like any baseline.

Determinism levers, in order of strength: pinned capture image digest (fonts and
browser revision are image content, not environment luck); headless software
rendering (no GPU path); fixed viewport/locale/colorScheme matrix already in
`playwright.config.ts`; toolchain fields embedded in every manifest and enforced
by the gate; existing tree-digest keying with evidence excluded from the digest.

## Task checklist

Prefix `VE-` (visual evidence). Mint nothing until the owner approves this ADR.

- [ ] **VE-01 — Determinism proof harness (do this first).** Build the capture
  environment twice from its pinned definition, run the fixed route set in both,
  and assert byte-identical PNG hashes. This falsifies the load-bearing
  assumption before anything else is built. If it fails on Alpine/musl, the
  Debian base below is already the plan of record.
- [ ] **VE-02 — Capture rootfs.** A second rootfs variant beside the leg rootfs:
  glibc base (Debian) with the official Playwright browser bundle, node, fonts
  (pinned set), all baked at image build; registered with a recorded digest;
  boots under the same firecracker machinery and relay plumbing. No runtime
  `npm install` — everything baked, or determinism is decorative.
- [ ] **VE-03 — Pipeline capture stage.** Detect UI-slice diffs on the task
  branch, consult the `(uiTreeDigest, toolchainDigest)` cache, spawn the capture
  VM on miss, receive the evidence commit, tear the VM down under ADR-0022 disk
  rules.
- [ ] **VE-04 — Mechanical publish + gate hardening.** Run `visual-report.mjs`
  as a pipeline subprocess (host gh identity, unchanged); extend the manifest
  with toolchain fields; add `maquinista-ui/visual-toolchain.json`; extend the
  gate to fail a marker whose toolchain fields disagree with the pin.
- [ ] **VE-05 — Prompt surgery.** `reviewPromptBody` stops instructing legs to
  run `make e2e-visual*`; reviewers read the committed artifacts and judge
  rendered PNGs like code (unchanged rule), implementor prompts state that
  evidence publication is pipeline-owned.
- [ ] **VE-06 — Cache lifecycle.** Cross-round reuse of artifacts for unchanged
  digests; artifact eviction tied to the task's end-of-life cleanup so evidence
  directories do not accumulate on the box.

## Effort estimate

| Item | Effort |
| --- | --- |
| VE-01 proof harness | ~1 day |
| VE-02 capture rootfs | ~2 days (image plumbing reuse from `mkrootfs.sh`/P3-P4) |
| VE-03 pipeline stage + VM spawn | ~2–3 days |
| VE-04 publish + gate + toolchain pin | ~1 day |
| VE-05 prompts | ~0.5 day |
| VE-06 cache lifecycle | ~1 day |

**Load-bearing assumption to falsify first (VE-01):** a pinned headless Chromium
software-rendering stack with a pinned font set produces byte-stable PNGs across
two clean builds of the same capture image for the route matrix. If it fails,
stabilise on the glibc base before any pipeline work — no gate feature can
rescue a nondeterministic renderer.

## Revisit triggers

- VE-01 fails twice on the chosen base → re-pin the base (the Debian variant is
  in-plan, not a fallback hack).
- Playwright ships official musl browser builds → re-evaluate Option A for
  in-leg capture during fixer loops (fast self-serve capture), keeping
  publication mechanical.
- The k8s UI tier (ADR-0020) grows a stable runner story → a container variant
  of the capture stage may replace the VM form; the invariants above do not
  change.
- Capture latency measurably hurts fixer-loop turnaround → warm capture-VM pool,
  still digest-keyed.

## References

- `internal/pipeline/visualevidence.go` — marker contract, `ParseVisualManifest`,
  `visualEvidenceTreeExcludes` (read 2026-12-20 @ `18b8574`)
- `internal/pipeline/merge.go` step 3.45 — gated-SHA + UI-tree binding
  (read 2026-12-20 @ `18b8574`)
- `internal/pipeline/dispatch.go` `reviewPromptBody` — the leg-facing instruction
  this ADR retires (read 2026-12-20 @ `18b8574`)
- `internal/sandbox/gitrelay/gitrelay.go` — credential wall + host-held token
  injection, MAQ-302 / ADR-0021 (read 2026-12-20 @ `18b8574`)
- `scripts/mkrootfs.sh` — guest package set (`nodejs npm git curl iproute2 jq
  ripgrep`), no browser (read 2026-12-20 @ `18b8574`)
- `maquinista-ui/scripts/visual-report.mjs` — MAQ-376 publisher: reads
  `.artifacts/<sha>/visual-manifest.json`, writes the `## Evidence` section
  (read 2026-12-20 @ `18b8574`)
- `maquinista-ui/package.json`, `maquinista-ui/playwright.config.ts` — caret
  Playwright pin; fixed colorScheme/locale/viewport matrix (read 2026-12-20
  @ `18b8574`)
- MAQ-389 / PR #223 incident (2026-12-20) — leg attempted host-credential
  publication via linker-plugin smuggling; evidence landed as zero-pixel captures
