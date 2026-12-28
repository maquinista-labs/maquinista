# ADR-0021: The task worktree does not cross the guest boundary — pipeline roles stay host-bound through P7

> **AMENDED 2026-12-10 (MAQ-304, P5 cutover).** All four unblock conditions
> landed: credentialed git relay (MAQ-302), guest→host completion channel
> (MAQ-303), host-side proof execution (reviewer round + the merge queue's
> quality gate run the repo gates on the pushed tree — no guest toolchain,
> by decision), and worktree staging with a push-capable write-back family
> (MAQ-301 + MAQ-304: thin REAL-SHA pack + `task.meta`, guest branch under
> the host branch name, shallow at the merge-base). `GuestCapableRoles` now
> holds reviewer + implementor + fixer + merger; the box proof ran a full
> ticket (implementor → reviewer → fixer round → merger) with every leg
> inside a VM (`docs/run-logs/2026-12-p5-cutover.md`), and production was
> flipped. The host-bound PIN SURVIVES as default-deny for new roles
> (healer and arbiter remain host-bound); the body below is preserved as
> the record of the original decision.
>
> **Update (2026-12-12, MAQ-351).** Condition 3 (guest proofs) remains
> host-side by decision, now explicit in the guest tooling contract: the
> image bakes no Go toolchain, so a leg validates by pushing and the host
> gates (`go build ./...` + `go test` on `origin/<branch>`) execute on the
> pushed tree. `jq` and `ripgrep` are baked (≈4 MiB installed) because the
> probes need them and they carry no material boot/disk cost. Bake list:
> `scripts/mkrootfs.sh`; record: `docs/run-logs/2026-12-12-maq351-guest-tooling.md`.
>
> **Update (2026-12-28, MAQ-492).** The proof wall's guest side is now real:
> MAQ-483's resolve leg spent 18 commands hunting for a toolchain, skipped the
> PgContainer tests without `psql`, and rewrote a helper because `python3` was
> absent. The rootfs now bakes `go`, `make`, `python3`, and
> `postgresql17-client` (`psql`) on top of the existing probes — measured
> +381 MiB installed against Alpine 3.21.3. A guest leg must produce the
> named `go test`/`go vet` run, not a structural substitute. Module
> dependencies resolve through the public Go proxy: spawn/respawn seeds
> anonymous egress rules for `proxy.golang.org`, `sum.golang.org`, and the
> `storage.googleapis.com` redirect target, and the guest env sets
> `GOPROXY`/`GOSUMDB`/`GOTOOLCHAIN=auto` (no baked module cache or vendor
> tree). The host merge quality gate and pre-review compile gate remain the
> authority on the pushed tree; the in-guest toolchain strengthens the proof,
> it does not remove that seam. Because the rootfs and daemon roll
> separately, the soul contract keeps a host-gate fallback only for an image
> predating MAQ-492; deploy the rebuilt image first. Bake list:
> `scripts/mkrootfs.sh`; receipt:
> `docs/run-logs/2026-12-28-maq492-guest-proof-toolchain.md`.

- **Status:** Accepted (2026-12-07); Amended (2026-12-10, MAQ-304 — worker roles guest-capable)
- **Date:** 2026-12-07
- **Deciders:** repo owner (implementation: MAQ-289; amendment: MAQ-304)
- **Scope:** pipeline role spawn substrate (implementor/reviewer/fixer/merger/healer), `agentspawn.SpawnFresh` backend routing, sandbox guest workload contract
- **Depends on:** ADR-0010 (sandbox.Provider seam), ADR-0014 (microVM sandbox; egress proxy + no-credentials-in-guests), ADR-0008 (turn-end completion contract; `maquinista-done` is the only accepted completion verb), MAQ-288 (per-handle substrate dispatch; mixed fleet as steady state), migration 035 (pipeline souls; the PR is the deliverable)
- **Amends:** none — narrows the P7 cutover claim in `plans/draft/sandbox-deployment.md` for pipeline roles specifically

## Context

MAQ-289: after the 07/12 flip of `MAQUINISTA_SANDBOX_BACKEND=firecracker` on barceloneta, reconcile/respawn spawns honor the backend (real VMs, `sandbox-run/<id>/disk.img`, VM transcript mirrors), but pipeline spawns (implementor/reviewer/healer/fixer) go through `agentspawn.SpawnFresh`, which was hard-wired to tmux — the flip was inert for the pipeline. The task asked for provider-aware `SpawnFresh` plus a decision on the **task worktree → guest** story (git-sync vs image staging, ADR).

A worktree in a guest only helps if the whole pipeline leg works from inside the VM. Audit every pipeline role's host dependencies:

| Role | Needs | Completion |
|---|---|---|
| implementor | task worktree **RW**, `git push` + `gh pr create` (credentialed), repo toolchain (`go test`) | `maquinista-done` → **Postgres write from the pane** |
| reviewer | task worktree **RO** (plan.md, checks.md, full diff in cwd) | `VERDICT:` line parsed host-side from the transcript ✓ |
| fixer | task worktree **RW**, `git push` (credentialed) | `maquinista-done` → Postgres |
| merger | rebase + `gh pr checks` + squash-merge (credentialed) | merge-queue ledger via gh |
| healer | repo checkout, `gh`/git, completion verbs | done verb (scheduler-spawned, `CompletionRolesSQL`) |

Three independent walls, each sufficient on its own:

1. **Credential wall.** Guests hold no tokens (P4 contract: "credentials and workspace repos never leave the host"). The egress proxy serves only allowlisted plain-`http://` with host-side credential injection and **refuses CONNECT for credentialed hosts by design** — a TLS tunnel would need a MITM CA in the guest. GitHub forces `http→https` (301), so a credentialed push or `gh` API call from a guest is fail-closed blocked. The PR is the deliverable of every pipeline role (migration 035); work that cannot be pushed cannot be merged, gated, or reviewed by the machinery that exists. Weakening the egress model to unblock this is exactly the trade ADR-0014 was written to refuse.
2. **Completion wall.** `maquinista-done` is a shell script in the pane that writes Postgres; guests have no NIC and no DB credentials, so the verb cannot run. ADR-0008 keeps the done verb as the *only* accepted completion; its silent-success escape (turn end + artifacts → straight to review) requires `prState == 'open'` — unreachable behind the credential wall. A VM implementor ends in the freeze/nudge loop and parks needs-human: the state machine would not wedge silently, it would park *every task*, loudly.
3. **Proof wall.** The worker soul's contract is "never signal done with a red proof"; proofs are repo gate profiles (`go test ./...` default). The rootfs bakes node + pi only — no Go toolchain, and package fetch through the proxy is not provisioned. A guest implementor cannot produce a green proof, so it cannot legitimately signal done even if walls 1–2 fell.

Secondary: sibling worktrees carry `.git` as a *file* pointing into the host repo's admin dir — any staging mechanism must rebuild git state, not copy a directory.

## Options considered

| Option | Verdict |
|---|---|
| **A. git-sync** — the guest clones the task branch through the egress proxy | Rejected: fails the credential wall (no credentialed push/PR for a private repo), the completion wall, and the proof wall. Viable only for public-repo read-only roles, of which the pipeline has none. |
| **B. image staging** — stage the worktree into the VM (exec-channel tar over vsock, or pre-boot `debugfs` into `disk.img`) | Rejected for now: stage-in is buildable, but write-back has no channel (the transcript is text-only; nothing mirrors guest files to the host) and completion still hits wall 2/3. One-way staging serves no pipeline role. Revisit as the P5/P6 mechanism once the unblock conditions below exist. |
| **C. Host-bound pin** — provider-aware `SpawnFresh` with a default-deny role pin; pipeline roles stay tmux-native through P7 | **Chosen.** The seam becomes real (provider branch, guest semantics, tests), the pin is loud and explicit, and the pipeline keeps working under a firecracker fleet. |

## Decision

1. **`SpawnFresh` routes through the sandbox provider** (`FreshParams.Prov`): the firecracker branch mirrors reconcile `respawnAgent` semantics — `cmd=""` selects the guest's static runner profile, cwd is `sandbox.GuestWorkDir` (`/work`), no tmux readiness wait (readiness is observable only at first drive), transcript mirror starts with the spawn, and the agents row carries the guest path in `cwd` so reconcile respawn stays valid.
2. **Default-deny host-bound pin.** `GuestCapableRoles` (empty) names the roles that may leave the host; everything else spawns tmux-native under any fleet backend, with a log line naming the pin. A role becomes guest-capable by adding it to the map — the cutover is a table edit, not a call-site change. Default-deny, like the egress allowlist: new roles are host-bound until proven otherwise.
3. **Guest env hygiene.** `guestEnvFrom` strips host-shaped values before a VM spawn (`DATABASE_URL`, the tmux-only `$PATH` literal, `MAQUINISTA_DONE`), keeps `AGENT_ID`, `RUNNER_TYPE` (set to the *resolved* runner so role-soul overrides reach the profile lookup), and `MAQUINISTA_PI_MODEL`.
4. **`ResolveRunnerCmd` keys the DATABASE_URL decision off the target substrate, not the fleet backend.** Since MAQ-288 a firecracker fleet legitimately mints tmux-native panes (host-bound roles, tier-3 topics); those panes need the DB as much as ever. Tier-3 (`spawn_topic_agent`) and `SpawnFresh` pass `"tmux"` explicitly; reconcile passes `prov.Backend()`.
5. **Pipeline roles stay host-bound through P7.** ~~The flip's inertness for the pipeline is *correct behavior until the unblock conditions land*, not a bug to force. tmux remains the sanctioned fallback through P7 for exactly this class.~~ **Amended (MAQ-304, 10/12):** the unblock conditions below have all landed; implementor/fixer/merger joined `GuestCapableRoles` and the cutover proof + production flip are recorded in `docs/run-logs/2026-12-p5-cutover.md`. The pin remains default-deny for every role NOT in the map (healer, arbiter, future roles) — tmux stays their sanctioned substrate through P7 (ADR-0010).

### Unblock conditions (all required before any role enters the map)

> **Update (2026-12-09, MAQ-303).** Condition 2 LANDED: the guest→host
> completion channel exists — guest-initiated vsock to CID 2 port 5005
> (protocol.PortDone), one JSON envelope, host-side guarded transition
> (db.MarkDone) via internal/completion; the durable `guest_open_pr` intent
> covers host-side PR delivery; ADR-0008 amended accordingly.
>
> **Update (2026-12-10, MAQ-304) — ALL CONDITIONS CLOSED.** Condition 1
> landed (MAQ-302: git relay). Condition 3 resolved BY DECISION: proofs run
> host-side on the pushed tree — the reviewer round plus the merge queue's
> quality gate (build + test on origin/<branch>) are the red-proof
> detectors; the rootfs gains no toolchain. Condition 4 landed: MAQ-301's
> stage-in plus the MAQ-304 write-back family (thin REAL-SHA pack +
> `task.meta`, guest branch under the host branch name, shallow boundary at
> the merge-base; the authoritative-tip rule and the merge queue's
> fast-forward sync close the stale-worktree hazard). Worker roles joined
> `GuestCapableRoles`; the pin stays default-deny for everyone else.

- **Credentialed git delivery**: a host-side git relay (smart-HTTP over the egress channel with host-held tokens) or a push surrogate — new ADR, never raw credentials in the guest.
- **Guest→host completion channel**: an exec-channel relay or gateway `/inbox` leg plus a STATE TRANSITION the pipeline parses (AGENTS.md rule: add the transition, not a one-off). ADR-0008 would be amended to admit it.
- **Guest proofs**: a Go toolchain in the rootfs (image cost) or host-side gate execution on collected diffs.
- **Worktree staging + write-back**: exec-channel tar-in/tar-out or per-VM disk staging, with crash-consistency semantics and a staged-git story (bundle/clone, not a copied worktree dir).

## Consequences

**Positive**

- `SpawnFresh` and reconcile share one substrate contract; a firecracker fleet no longer has two divergent spawn paths (the MAQ-289 gap closes structurally).
- The mixed fleet is formalized: fleet backend decides where *new panes* go, role pin decides whether a pane may leave the host, instance-handle shape decides how a live agent is driven (MAQ-288).
- Rollback is unchanged — one env line + restart; the pin adds no configuration surface.
- The guest env contract gains enforcement in code (host-shaped values cannot leak into a VM), not just convention.

**Negative / risks**

- Until P5/P6, the flip remains inert for pipeline roles — the original MAQ-289 journal observation (`0 firecracker processes` from the pipeline) stands *by decision*. A reviewer verifying "0 tmux panes for pipeline roles" will find the opposite, deliberately: this ADR is why.
- `GuestCapableRoles` is an attractive shortcut; adding a role without all four unblock conditions parks tasks needs-human in production. The pin log line is the audit trail.
- Database-credential presence in tmux pane env is now decided per call site; a future spawn path that passes the wrong target would silently strip or leak `DATABASE_URL`. The unit tests pin the matrix.

## arch/ impact (AGENTS.md sync duty)

- `arch/sandbox.md` — guest workload contract (no task worktree crosses the boundary), `GuestWorkDir`, host-bound pin, per-target env rule.
- `arch/pipeline.md` — spawn substrate rule for the five pipeline roles; pointer to this ADR.

## References

- MAQ-289 (this implementation): `internal/agentspawn` provider branch + pin; wiring in `cmd/maquinista` (review dispatch, task scheduler, job spawn).
- Journal, 07/12: backend flip confirmed at boot (`sandbox backend: firecracker`), pipeline panes still tmux, `Monitor: source vm discovered 0 sessions`.
- ADR-0014 §Decisions 6 (no NIC; credentials host-side), §Consequences (egress fail-closed); plans/draft/sandbox-deployment.md §7 (git works through the proxy *without credentials* — for clones of public/allowlisted sources), §11 (host-workspace mounts out of scope v1).
- ADR-0008 (done verb as sole completion; silent-success artifacts test `retireSilentSuccess` — `prState == "open"`).
- internal/taskscheduler/freeze.go (CauseSilentSuccess artifacts), internal/db/migrations/035_seed_pipeline_souls.sql (PR-is-the-deliverable contract).
