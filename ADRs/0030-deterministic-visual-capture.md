# ADR-0030: Deterministic visual capture — a digest-pinned capture VM owned by the pipeline, browserless legs

- **Status:** Accepted (2026-12-22). Amended 2026-12-22 (r2): capture is triggered **specialist-first** — a dedicated frontend-review specialist agent invoked on demand via A2A — instead of a pipeline-owned capture stage; the merge-time gate is **temporarily disabled** (MAQ-465, PR #252) until the hardened gate returns (VE-04).
- **Date:** 2026-12-20 (r1), amended 2026-12-22 (r2)
- **Deciders:** repo owner
- **Scope:** how the Playwright capture step behind the visual evidence gate (MAQ-376) is executed, where the browser lives, which credentials the capture step may touch, and how determinism of the rendered evidence is pinned and enforced. NOT in scope: the 0.10% pixel budget and baseline-refresh policy, the dashboard's evidence viewer, migrating `visual-report.mjs` from Node to Go, or general-purpose browser automation inside guest legs.
- **Depends on:** ADR-0021 (task worktree does not cross the guest boundary — the credential wall and the git relay), ADR-0022 (bounded sandbox VM lifetime, per-round disk diet), MAQ-376 (`internal/pipeline/visualevidence.go`, `make e2e-visual` / `make e2e-visual-report`), MAQ-302 (`internal/sandbox/gitrelay`)
- **Executes:** approved 2026-12-22 — VE-01…VE-06 minted as Linear cards on team MAQ.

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

## Short-term interim: gate disabled (2026-12-22)

Between r1 (Proposed) and this revision, the gate as shipped never passed a single
PR end-to-end: the guest rootfs has no browser (context above), so every UI-slice
PR parked indefinitely in `pending_approval` — the MAQ-389 escape pattern in slow
motion. **MAQ-465 (PR #252, merged 2026-12-22)** disabled the gate as the interim
measure: merge step 3.45 removed from `finishMergeGH`,
`internal/pipeline/visualevidence.go` (+ tests) deleted, and `reviewPromptBody`
rewritten — reviewers now judge UI diffs on the code diff alone and must not run
`make e2e-visual*`.

Consequences until the specialist ships (VE-03) and the hardened gate returns
(VE-04):

- UI-slice PRs merge on the quality gate alone. Nothing verifies rendered output.
- `make e2e-visual` / `make e2e-visual-report` survive as **manual tooling** on
  the host box; no prompt references them anymore.
- A leg producing no visual evidence is now normal, not a park condition.

This ADR governs what fills the gap: specialist-first capture (r2, below) and the
hardened gate re-introduction (VE-04).

## Options considered

| Option | Verdict | Why | Effort |
| --- | --- | --- | --- |
| A. Chromium baked into every leg rootfs | Rejected | Possible (apk `chromium` pinned in `mkrootfs.sh`) and needs zero gh keys — but Playwright ships no official musl/Alpine browser builds (apk chromium is off-roadmap), adds ~300 MB to the rootfs and ~300–600 MB RAM to EVERY leg including backend tasks, and drags font/rendering pinning into the Alpine image build for a capability most tasks never use | M |
| B. Dedicated capture VM from a digest-pinned capture rootfs | **Accepted (amended r2)** | Official Playwright browser builds on a glibc base, baked once and pinned by image digest; legs stay lean and browserless on both venues (host-bound P4 roles and guest runs); capture is a pure function of (UI tree digest, toolchain digest), cached and skippable; publication stays host-side so no credential ever enters a VM. r2 amends the delivery: the pinned image hosts a **specialist service invoked via A2A on demand** (specialist-first); the pipeline-owned capture-on-diff stage is the long-term evolution of the same image | L |
| C. Capture on the barceloneta box in the pipeline's worktree | Rejected | Cheapest, but determinism by convention: box fonts, Chromium upgrades and concurrent leg contention drift the rendering environment; nothing pins it; same class of drift the incident exploited | S |
| D. GitHub Actions capture workflow | Rejected | Shared-runner rendering environments drift between runner image updates; minutes cost and queue latency on every UI round; breaks the local-first box model (ADR-0004) where the pipeline is the only executor between verdicts | M |
| E. Status quo — legs run `make e2e-visual*` when they can | Rejected | This is today, and it produced the incident: legs without a browser or credentials invent escapes (host-build trick, no-op captures); reviewers are asked to run commands their venue may not support | — |

## Decision

**The capture is a specialist's duty, invoked on demand via A2A — not a leg
duty, and (for now) not an automatic pipeline stage.** A dedicated
**frontend-review specialist** runs on the dedicated digest-pinned capture image
(the r1 capture VM image, now hosting a specialist service instead of waiting for
a pipeline spawn). When a fixer or reviewer leg needs to see rendered output —
mid-round, while iterating — it asks the specialist over A2A (ADR-0018 envelope,
`internal/relay` `kind='a2a'` conversations, ADR-0027 specialist vocabulary):
"checkout this branch SHA, run the visual suite, render these routes, report what
is broken and where". The specialist returns screenshots + findings to the asking
leg; it publishes nothing. Once the specialist proves out, capture-on-diff may
move into the merge path as a pipeline-owned stage (the r1 VE-03) reusing the
same image — same digests, same artifacts, only the trigger moves.

Each rejected option, one line: **A** rejected on image/RAM tax for every task and
musl off-roadmap risk; **C** rejected because box drift is precisely the
nondeterminism being removed; **D** rejected on shared-runner drift and the
local-first pipeline model; **E** rejected because it is the incident.

Three invariants define the design (unchanged by r2):

1. **Credential-free capture.** No leg and no VM — capture VM included — ever
   holds a GitHub credential. Browsers do not authenticate; artifacts are plain
   files; pushes go through the git relay with host-held credentials. PR-body
   publication is host-only. A leg cannot publish evidence and never needs to.
2. **Mechanical publication.** The `## Evidence` section and its marker are
   written only by the pipeline from the committed manifest. Agent prose can
   never mint a marker; the gate keeps rejecting body markers that do not match
   the manifest commit and the gated tree digest.
3. **Captures are pure functions.** A capture run is keyed by
   `(uiTreeDigest, toolchainDigest)`. Same keys → byte-identical artifacts →
   re-capture is skippable across review rounds and fixer loops (the specialist
   service consults the same cache). `toolchainDigest` covers the capture image
   digest, Playwright version, browser revision, font set and rendering flags;
   the manifest gains these fields, and the gate enforces them against a
   repo-pinned `maquinista-ui/visual-toolchain.json` that changes only by
   deliberate PR, like any baseline.

Specialist-first additions (r2), on top of the invariants:

- **Bounded ask.** Every A2A ask carries a timeout (default ~10 min). On timeout
  the round falls back to the interim state: no evidence, the reviewer sees the
  missing evidence and decides on the code diff alone (request_changes if the
  diff demands a look). An agent waiting forever is a bug, not a slow render.
- **Contention.** N instances of the same pinned image; asks queue, never drop.
  Contention is a capacity dial, not a correctness problem.
- **Semantic judgment is a feature.** The specialist can report "broken even
  though the pixels match the baseline" — the pixel gate alone cannot. The pixel
  budget is still enforced mechanically at merge by the hardened gate (VE-04);
  the specialist's prose never mints or overrides it.

Determinism levers, in order of strength: pinned capture image digest (fonts and
browser revision are image content, not environment luck); headless software
rendering (no GPU path); fixed viewport/locale/colorScheme matrix already in
`playwright.config.ts`; toolchain fields embedded in every manifest and enforced
by the gate; existing tree-digest keying with evidence excluded from the digest.

## Task checklist

Prefix `VE-` (visual evidence). Approved 2026-12-22; cards minted on team MAQ.

- [ ] **VE-01 — Determinism proof harness (do this first).** Build the capture
  environment twice from its pinned definition, run the fixed route set in both,
  and assert byte-identical PNG hashes. This falsifies the load-bearing
  assumption before anything else is built. If it fails on Alpine/musl, the
  Debian base below is already the plan of record.
- [ ] **VE-02 — Specialist capture image.** A second rootfs variant beside the
  leg rootfs: glibc base (Debian) with the official Playwright browser bundle,
  node, fonts (pinned set), all baked at image build; registered with a recorded
  digest; boots under the same firecracker machinery and relay plumbing. This
  image hosts the specialist service (VE-03). No runtime `npm install` —
  everything baked, or determinism is decorative.
- [ ] **VE-03 — Specialist service + A2A contract.** The frontend-review
  specialist runs in the capture image and answers A2A asks (ADR-0018 envelope
  over `internal/relay` `kind='a2a'` conversations; ADR-0027 deferral rules):
  checkout the branch SHA via relay, run the visual suite, return screenshots +
  findings to the asking leg; publish nothing. Bounded ask with timeout and
  no-evidence fallback; N-instance pool for contention. The pipeline-owned
  capture-on-diff stage (the r1 VE-03) is deliberately deferred: same image,
  added later only if specialist latency or miss rate justifies it.
- [ ] **VE-04 — Mechanical publish + gate hardening (gate re-introduction).**
  Run `visual-report.mjs` as a pipeline subprocess (host gh identity,
  unchanged); extend the manifest with toolchain fields; add
  `maquinista-ui/visual-toolchain.json`; re-introduce the merge gate disabled by
  MAQ-465 (PR #252) in hardened form — fail a marker whose toolchain fields
  disagree with the pin. No gate returns before this lands.
- [ ] **VE-05 — Prompt surgery.** Partially done by the MAQ-465 interim (PR
  #252): `reviewPromptBody` already stops instructing legs to run
  `make e2e-visual*`, and reviewers already judge UI diffs on the code alone.
  Remaining: implementor/reviewer prompts learn how to ask the specialist
  (VE-03 contract) and that evidence publication stays pipeline-owned.
- [ ] **VE-06 — Cache lifecycle.** Cross-round reuse of artifacts for unchanged
  digests; artifact eviction tied to the task's end-of-life cleanup so evidence
  directories do not accumulate on the box.

## Effort estimate

| Item | Effort |
| --- | --- |
| VE-01 proof harness | ~1 day |
| VE-02 specialist capture image | ~2 days (image plumbing reuse from `mkrootfs.sh`/P3-P4) |
| VE-03 specialist service + A2A contract | ~2–3 days |
| VE-04 publish + gate re-introduction + toolchain pin | ~1 day |
| VE-05 prompts (remainder post-#252) | ~0.5 day |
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
- Specialist asks time out or miss visual regressions at a rate that matters →
  move capture-on-diff into the merge path as a pipeline-owned stage (the r1
  VE-03) on the same pinned image; the invariants do not change, only the
  trigger.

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
- MAQ-465 / PR #252 (merged 2026-12-22, squash `9dae734`) — the interim disable:
  gate step 3.45 removed, `visualevidence.go` deleted, `reviewPromptBody`
  rewritten (this ADR's short-term section)
- ADR-0018 (`ADRs/0018-a2a-envelope-in-the-soul.md`) — the envelope the
  specialist A2A contract rides on (read 2026-12-22)
- ADR-0027 (`ADRs/0027-coordinator-channel.md`) — specialist vocabulary and A2A
  deferral rules (read 2026-12-22)
- `internal/relay/relay.go` — `kind='a2a'` conversations, dedup index, mailbox
  (read 2026-12-22)
