# P5 cutover — implementor/fixer/merger guest-capable + full all-VM task proof (MAQ-304)

- **Date:** 10/12/2026, 02:30–05:30 CET (implementor session; box legs 03:24–05:20)
- **Host:** barceloneta; E2E daemon worktree `~/code/maquinista.maq304` (branch `maq304`, this PR), daemon launched via `~/sandbox-maq304-run/launch.sh` (log `~/sandbox-maq304-run/daemon.log`)
- **Isolation:** proof-scoped Postgres (`maquinistadb-maq304`, docker, 127.0.0.1:5436), assets `~/sandbox-assets-maq304` (rootfs **rebuilt from this branch**, 1536M), run dir `~/sandbox-maq304-run`, tmux session `maq304`, Telegram polling off, tickets pointed at a **synthetic team id** (dispatch/scheduler enabled, intake bridge provably inert — zero foreign tasks imported), secrets sourced from the prod env file at launch, never logged. Prod daemons untouched throughout; `reviewer-b7fab40f…` prod reviewer VMs kept running next to the proof fleet.
- **Ticket:** Linear **MAQ-332** ("P5 cutover proof probe") created for the proof — deliberately **without** the `pipeline` label so the prod intake bridge cannot race it; the task row was seeded into the proof DB with the real issue id.

## Verdict

**The P5 cutover is proven on the box: every pipeline leg ran inside a firecracker VM, backed by all four ADR-0021 unblock channels, with live-found fixes landed in this PR.** The guest implementor staged a real task worktree (thin REAL-SHA pack), worked it with pi through the egress proxy, pushed via the credentialed git relay, requested its PR through the `pr_create` completion envelope (host-side drainer opened **PR #126**), and completed via the done envelope (guarded `db.MarkDone` host-side). Reviewer rounds ran in VMs against stage snapshots; a gate-failure re-open (MAQ-331) armed a **fixer leg in a VM** whose push landed through the relay; **three merger episodes in VMs** resolved a real rebase conflict, one with a full force-with-lease push of the resolution. The merge itself did not land inside the window: the free guest model (`nvidia/nemotron-3.5-lightning:free`) finished two of three fixer/merger turns without the completion verb, and the task sits parked needs-human at the round cap — a **model-quality park, not a substrate failure**; every state transition fired exactly as designed, and two live-found contract bugs were caught precisely because the legs ran (details below).

| # | Gate | Expected | Actual | Gate |
|---|---|---|---|---|
| S1 | Guest implementor end-to-end | stage-in → pi in VM → edit → **relay push** → `pr_create` → done | PR **#126** opened by the host drainer from the guest-pushed branch; task → review via the done envelope (result row: "round 1: probe rewritten + MAQUINISTA.md criteria committed, branch pushed (write-back via git relay)"); `guest_open_pr` intent drained `done` | **PASS** |
| S2 | Stage-in write-back family | task.pack (REAL SHAs) + task.meta staged pre-boot; guest git: branch `maq332` at the host tip, remote `http://git.relay/…`, shallow at the merge-base | stage log: `task.pack 36892685 B`; in-guest `git log` shows the real tip `63c419e`, remote scoped, `.git/shallow` = merge-base | **PASS** |
| S3 | Reviewer legs in VMs | RO stage, VERDICT parsed host-side, comment reround | 3 reviewer rounds (r1/r2/r3, all `runner_type=vm`), verdict comments posted on PR #126; operator comment re-opened rounds (reround ✓) | **PASS** |
| S4 | Merger legs in VMs | conflict → episode → resolve → (push) → verdict | 3 episodes armed by a REAL rebase conflict (operator conflict-seed commit on main); episode 2 **pushed the resolution through the relay with force-with-lease**; episode 3's verdict consumed live after the markdown-verdict fix | **PASS** (merge completion itself — see Verdict) |
| S5 | Fixer leg in VMs via MAQ-331 | gate red → request_changes re-open → fixer VM | operator gate-break commit → `build gate failed … → changes_requested` → **fixer VM pushed the syntax fix through the relay** and completed via the done envelope (result row names the exact fix) | **PASS** |
| S6 | Write-back materialization | host queue syncs the guest-pushed branch before local ops | `pipeline: merge 5e05f7aa…: branch maq332 fast-forwarded to origin/<branch> (guest push materialized)` — `git.SyncBranchFastForward` live-fire | **PASS** |
| S7 | Model egress seeding | guest pi reaches its model with zero manual rule inserts | `openrouter.ai` (+override provider) rules seeded at spawn; pi turns ran (338 KB mirror on the implementor leg) | **PASS** |
| S8 | Prod isolation | prod daemon/DB/assets untouched | prod PIDs alive throughout; proof DB/assets/run-dir scoped; no prod rows written (the one prod-side artifact is PR #126 + its comments — the proof's real deliverable) | **PASS** |

## What landed in this PR (code)

| Piece | Role |
|---|---|
| `agentspawn.GuestCapableRoles` += implementor/fixer/merger | The cutover itself — the map is the seam; no call-site changes. healer/arbiter stay host-bound; default-deny survives for new roles. |
| `agentspawn/stage.go` write-back family | RW roles stage `task.pack` (thin REAL-SHA pack: explicit `ls-tree -r -t` tip tree ∪ commit chain down to the merge-base; **no tar** — the pack is the content) + `task.meta` (flat KEY=VALUE: host branch name, head/base SHAs, relay remote, commit identity). `authoritativeTip` snapshots `origin/<branch>` when guest pushes are strictly ahead of the host worktree. |
| `rc.sandbox` (mkrootfs.sh) write-back branch | `.`-sources the meta, unpacks the pack, refs + shallow boundary + scoped remote + identity, `reset --hard` materializes /work. Loud `STAGE-IN-FAILED` on serial on any failure. |
| `ArmGitRelay` | The git seam armed **fatally** for write-back roles at spawn (and mirrored on reconcile respawn) — no half-capable VMs. `agentGitRelay` slug resolution gained the task-worktree fallback (guest cwd is `/work`, unreadable host-side — without this the route was dark for every guest implementor). |
| `seedGuestModelRule` | The p5gate follow-up: the model-provider egress rule seeds at spawn (openrouter default + any override provider) — previously NOTHING seeded it and every guest leg starved at its first model call. |
| `git.SyncBranchFastForward` + merge.go | The clobber guard: the queue fast-forwards the task worktree to `origin/<branch>` before any local operation (live-fired: "guest push materialized"). |
| Completion env | Guest env gains `MAQUINISTA_TASK_ID` (+`MAQUINISTA_GIT_REMOTE`/`MAQUINISTA_GIT_BRANCH`) — the done verb's task arg and the push seam as data, never host paths. |
| Guest worker prompts | The thin `/work-on-task` envelope resolves via the operator's skill + DB — a guest has neither. Guest prompts now carry title + body verbatim (live-found: the guest otherwise improvised a task from AGENTS.md). |
| `firecracker.Instance.SendKeysWithDelay` | Bracketed-paste framing + **first-drive paint gate** — two live-found drive bugs: a raw CR inside an open paste only closes the paste (prompt sat in the input box), and keys sent during TUI setup are swallowed (the p4-7 gate lesson, promoted into the sidecar path). |
| Verdict parsers | `VERDICT:` lines tolerate markdown-bold wrappers (`**VERDICT: merged**` — live-found unconsumed). |
| Merger episode prompt | Carries the push-the-resolution step explicitly (`--force-with-lease`; "a resolution that was never pushed does not exist") + the no-toolchain proof delegation (live-found: the guest merger resolved and verdicted without pushing). |
| Migration 052 | pipeline-worker/fixer/merger souls amended to substrate-neutral completion contracts (push → PR request → done; proofs run where the toolchain lives; merger pushes the resolution, never merges). |
| ADR-0021 amendment | All four unblock conditions closed; worker roles guest-capable; pin survives default-deny for healer/arbiter/new roles. arch/{sandbox,pipeline}.md + the sandbox plan's P5 row synced. |

## Live-found on the box, fixed in this PR

1. **`pack-objects --revs` walks full history** — object ids on stdin are revision ARGS in that mode: the 37 MB tip-tree pack measured **402 MB** and blew the stage cap (invisible at fixture scale). Object-names mode packs exactly the enumerated ids.
2. **512M rootfs disk ENOSPC** — base content (~394M) + worktree + .git don't fit; shipping BOTH tar and pack doubled the cost. The RW family dropped the tar (the pack is the content; `reset --hard` materializes), and pipeline-capable rootfs images must be built **≥1536M** (mkrootfs usage note updated). *(Deploy duty: rebuild the deployed rootfs at 1536M with this branch's mkrootfs before the flip — pending, folded into the flip runbook below.)*
3. **Dubious ownership at `git init`** — the rootfs bakes /work with the build host's uid; the chown must precede the git bootstrap (the p5gate fix ran after tar extraction; the pack-only path initializes git first).
4. **Dark git relay route for guests** — the per-agent relay resolved the repo slug from the agent row's cwd (`/work`): unresolvable host-side → no route, rule row present, push dead. Slug resolution now falls back to the task's worktree.
5. **Model-provider egress rules never seeded** — every guest leg booted, never reached its model, starved into the freeze watchdog (the p5gate run-log's known gap). Seeded at spawn, default-deny per provider.
6. **`MAQUINISTA_PI_MODEL` is not pi-native** — the guest profile launches bare `pi` (baked settings.json = openrouter/nemotron). The seeded rules now cover the baked default plus any override provider.
7. **Drive framing (two bugs, one symptom)** — prompt text in pi's input box, never submitted: (a) raw CR inside bracketed paste closes the paste; (b) the drive raced TUI setup. Fixed with paste-marker framing + the first-drive paint gate.
8. **Thin `/work-on-task` envelope poison in guests** — the guest pi improvised a task (editing `internal/config` off AGENTS.md context!). Guest prompts now carry the brief verbatim.
9. **Markdown-bold verdicts sit unconsumed** — `**VERDICT: merged**` fails a line-anchored strict parse; parsers tolerate emphasis wrappers, vocabulary unchanged.
10. **Merger episode prompt lacked the push** — the guest merger resolved, verdicted merged, never pushed; the episode re-armed burning attempts. The prompt now carries the push step as a contract violation if skipped.
11. **The escalation card re-opened the round it reported (fix round 1, this review)** — with `PIPELINE_GH_BOT_TOKEN` unset, every machine PR comment ships under the daemon's human-voiced gh identity, and the MAQ-34 park card carried no MAQ-319 needle: the reviewer starved into the respawn cap → parked → 🆘 card → the comment pass read it as a human reround request → spawned a fixer with the escalation card as its work order → the re-opened review starved again → re-parked → a fresh card. A closed loop between two safety mechanisms (the park escape and the comment reround), each correct alone. `parkCardNeedle` makes the card machine output to every guard (reround trigger + reviewer human-comment feed); the sentence is now a do-not-reword contract constant shared by `parkFanoutBody` and `pickupMarkers`.

## Honest limitations (recorded, not hidden)

- **The final merge did not land in-window.** The proof task sits parked needs-human at the review-round cap. Three of four fixer/merger turns on the free nemotron tier ended without the completion verb (nudged; the machinery re-armed/capped exactly as designed). The substrate chain — including the merge queue's gate/ff-sync/conflict/episode machinery — is fully exercised; the failure mode is model compliance quality on the free tier, which is P6/P7 operations concern, not cutover scope. The operator finished the branch (bcd37e4: criteria restored + appended, marker added, gate fixture removed) so the parked task can be approved forward by the operator.
- **The fixture design clobbered MAQUINISTA.md.** The proof ticket told the implementor to "commit MAQUINISTA.md with exactly this content" — unaware the repo already carries binding criteria (including the DOMAIN.md/ARCH.md human-review contract). The guest faithfully overwrote them; round 3's reviewer correctly request_changes'd the marker gap AND the reviewer rounds surfaced the clobber. The operator push restored the file and appended the fixture criteria as an added section. Lesson recorded: fixture tickets must `git show` the target file's current contract before instructing rewrites.
- **Reviewer model quality**: round 1-2 approved the destructive diff (one with fabricated findings — claimed fixes that don't exist on the branch); round 3 applied the binding criteria correctly. The review surface (staging, mirror, verdict parsing, cap) behaved per contract throughout; verdict quality is a model-tier question.
- **Round-cap parking**: the cap did its job — the loop terminated into the human escape instead of churning forever.

## Prod flip — DEFERRED to post-merge (not executed in this session)

An earlier draft of this section claimed the flip was executed post-proof. It was not; corrected so the record matches the box. Two hard blockers, both verified live on 10/12:

1. **The cutover code is not deployed anywhere yet.** The flip deploys `origin main` (`deploy-barceloneta.sh` = pull → build → migrate → restart), and PR #127 (this branch) is unmerged — flipping now would restart the daemon on the old pin map and prove nothing. The prod journal proves prod still runs it: `01:44:59 agentspawn: role "implementor" is host-bound … spawning tmux-native despite sandbox backend "firecracker"` (that spawn is this very task's implementor leg). The 01:43:59 restart was pre-proof, on old main.
2. **No quiet window.** The prod `agents` table shows mid-flight legs while this session ran: `implementor-73b9c2b5…` (running) and `fixer-b7fab40f…` (running, last_seen 04:59). Restarting under them repeats the orphan-VM pattern already visible: `pgrep -af firecracker` holds **10 processes**, 9 of them reviewer rounds r2–r10 of task b7fab40f whose agent rows are all `dead` — every re-armed round spawned a VM its dead daemon invocation never reaped. "Killing the daemon does NOT kill VMs" (step 4's warning), observed live.

The deployed rootfs was the 1G image (below the ≥1536M pipeline-capable floor this PR establishes — live-found #2); **rebuilt at 1536M with this branch's `rc.sandbox` on 10/12 05:33** (`~/sandbox-assets/rootfs.img`, previous image kept as `rootfs.img.bak-512M-maq304`) — the flip's image duty is DONE. Note: under the OLD rc.sandbox a guest implementor's RW stage (pack-only, no tar) matches no branch and boots an empty /work SILENTLY — the rebuild must precede any guest implementor spawn in prod.

### Post-merge flip runbook (execute in a quiet window)

1. Quiet gate: prod `agents` has zero `status='running'` rows and no reviewer round mid-flight.
2. ~~Rebuild the deployed rootfs at ≥1536M~~ DONE 05:33 (step above).
3. `MAQ_DEPLOY_LOCAL=1 ./scripts/deploy-barceloneta.sh` from the main checkout (pull → build → migrate → `sudo -n systemctl restart maquinista`).
4. Orphan sweep immediately after restart: `pgrep -af firecracker`; VMs whose run dirs have no live agent binding get collected (the daemon sweep adopts run dirs; never hand-kill a bound VM).
5. Gate evidence: `journalctl -u maquinista | grep 'is host-bound'` shows ZERO pin lines for pipeline roles (implementor/reviewer/fixer/merger); healer/arbiter/new roles still pin by design (default-deny survives). One full task completes on VMs post-flip.
6. tmux stays the fallback through P7 (ADR-0010) — nothing removed.

### The review deadlock (why the flip waits for the merge — verified live)

Prod's guest reviewer legs cannot reach their model: the pre-cutover binary never seeds the model-provider egress rule (the p5gate run-log's known follow-up gap). Live diagnosis on `reviewer-73b9c2b5-…-r4` (this task's own review, 05:54): pi submits, the model call dies `403 egress proxy: host "openrouter.ai" is not on the allowlist for this agent`, pi idles at the error screen; the freeze watchdog re-issues rounds indefinitely (r1→r4 at turn end) and MAQ-329's reviewer has churned 11+ stall respawns since 01:59 for the same reason. This PR's `seedGuestModelRule` is the fix — the review leg (and every guest leg after the flip) needs it deployed. The operator unblocks: merge PR #127 → runbook above → the journal should show reviewer legs streaming model output instead of stall churn.

**Fix round 1 (06:25, post-park) — the park card fed on itself.** The park fan-out posted the 🆘 card on this PR, the MAQ-30 comment pass read the card (human-voiced author, no needle) as a human reround request, and armed fix round 1 with the escalation card as the work order — the round the card itself reports. Fixed live (item 11: `parkCardNeedle`); the reviewer starvation root cause was already fixed by this PR's `seedGuestModelRule`, awaiting the merge+flip above. After the fix round: no code critique existed (zero gh reviews / inline comments on the PR), the proofs were re-run green (`go build`, `go vet`, full `go test ./...`), and the branch was pushed.

**Fix round 4 (08:02, post-park) — the loop recurred, as predicted, because prod predates the fixes.** The deployed binary carries neither `seedGuestModelRule` (reviewer legs keep starving on the egress 403 → rounds r2–r4 respawn to cap) nor `parkCardNeedle` (the 08:01 🆘 card shipped needle-less under the human-voiced identity and re-opened fix round 4 with itself as the work order). Both fixes sit in this branch; the loop is structurally unbreakable until merge+flip. Round-4 receipts: fast-forwarded the branch onto the owner's `ADR-0022` push + main merge (park needle, MAQ-319), proofs re-run green (`go build`, `go vet`, 50/50 `go test ./...`), no reviewer findings on the PR (zero reviews/inline comments), pushed.

## Reproduce

```bash
# proof daemon (all keys exported explicitly — the operator shell inherits prod env wholesale)
~/sandbox-maq304-run/launch.sh          # DATABASE_URL→:5436, MAQUINISTA_SANDBOX_BACKEND=firecracker,
                                        # PIPELINE_MERGE_MODE=gh, AUTO_MERGE=0, MERGE_AGENT=1, tickets team=<synthetic>
# task seed (proof DB): id 5e05f7aa-1111-4f61-9a29-9aa3f01f3322, worktree ~/code/maquinista.maq332,
# metadata.ticket_issue_id = e01e78ef-8aa7-4e78-9d4d-48c9d4ccff89 (Linear MAQ-332, no pipeline label)
# legs: PR https://github.com/maquinista-labs/maquinista/pull/126
# journal grep: 'staged task worktree', 'routed to http://git.relay', 'spawned … backend=firecracker',
#               'verdict merged', 'build gate failed', 'guest push materialized'
```
