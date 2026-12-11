# Heal MAQ-340 — stalled pending_approval MAQ-294 (no PR, no live agent, zero artifacts, three infra blockers)

## Finding

Doctor card MAQ-340 (`doctor_stalled_no_artifact` class, filed 00:19+ CET 11/12
by the state-vs-artifact check, MAQ-321): pipeline task 84ec719a
(`[MAQ-294] Cap/rotate per-VM serial.log in the runDir`) sat `pending_approval`
with `pr_url` NULL and no live `agents` row. The heal task (216e7057, this
task) was minted from the card and claimed by `healer-216e7057` (this
episode).

## Diagnosis

**The stall is total: nothing was ever produced.** Branch `maq294` sits at
`0a0a550` (= origin/main at claim time), was never pushed, the worktree is
clean, no PR exists (`gh pr list --head maq294` → empty). The task burned 97
implementor legs (r1–r97 + the unsuffixed first, `agents.started_at`
20:40:09 → 00:19:06) and wrote **zero `agent_outbox` rows ever**
(`SELECT count(*) FROM agent_outbox WHERE agent_id LIKE '%84ec719a%'` → 0).
Two distinct kill mechanisms, in sequence:

**Phase 1 (r1–r93, 20:40:09 → 22:15, ~62 s each): the reconcile VM sweep
murdered every boot.** The daemon restarted 20:32:08 (PID 2592496) with
MAQ-335's `sweepRetiredVMLegs` active on a 5 s ticker
(cmd/maquinista/cmd_start.go:837,854). The sweep destroys every booted FC leg
whose agents row does not match — but it matches rows by
`agents.tmux_window = ANY($1)` (reconcile_agents.go:533), and `SpawnFresh`
pre-registers the row with `tmux_window=''` (agentspawn.go:431 INSERT), only
writing the window id **after** the VM boot + exec probe complete
(agentspawn.go:383 UPDATE, ~13 s after staging). Inside that ~13 s window the
leg is indistinguishable from a leak: `LiveLegs()` sees the FC process bound
to its runDir, the row lookup misses ("row gone"), and `Destroy`
enforcement-kills the mid-boot VM (journal: one
`reconcile: VM sweep: destroyed leaked leg … (row gone)` per round, 93 total,
20:40:13 → 22:15:13, each "6 artifact(s) removed, ~1.6 GB" — disk, serial,
sockets). The spawn's own error (`ensure_agent …: guest … not ready: exec
probe: uds …/vmux.sock: no such file or directory`) is **downstream of the
murder**, not a boot failure: the destroy's artifact collection is what
removed the socket the probe dials. The comment on the sweep says plain
`stopped` rows are the mid-spawn window and are "never touched" — but the
protection cannot engage, because the column it matches on is still empty in
exactly that window. The race is structural, not a fluke: the heal reproduced
it live twice during diagnosis (a hand-booted FC with standard socket names
was enforcement-killed within ~10 s, `destroy healer-probe340 … (row gone)`,
00:48:59), while the same boot with non-standard socket names (which
`procScan` cannot bind) survived.

**Phase 2 (r94–r97, 22:16 → 00:19, ~31 min each): boots won the race; the
guest model starved.** From r94 the spawn succeeds (`agentspawn: spawned …
backend=firecracker … readiness checked at first drive`, +13 s after
staging; `Monitor: source vm discovered 1 sessions`; sidecar drives the
prompt, MAQ-338's re-send-Enter firing once). The guest pi launches with the
rootfs-baked default provider (`openrouter/nemotron-3.5-lightning:free` —
mkrootfs baked it because "z.ai out of balance",
internal/agentspawn/agentspawn.go:156) and **every completion call fails**:
the r96/r97 guest transcripts show four assistant messages each with
`stopReason: error`, `429 Rate limit exceeded: free-models-per-day-high-balance`,
retried over ~19 s, then pi idles silently — no outbox rows, no errors
host-side. The watchdog freezes each leg at +30 m past the 10 m spawn grace
(22:46:53, 23:17:37, 23:48:22, 00:19:06); the fourth freeze spends the
respawn cap and parks `pending_approval` — the state the card found. The
quota is account-level and still exhausted live at 00:52 CET: a direct
completion call with the daemon's own `MAQUINISTA_EGRESS_CRED_OPENROUTER`
returns 429 with `X-RateLimit-Limit: 1000`, `X-RateLimit-Remaining: 0`,
`X-RateLimit-Reset: 1796947200000` (= 2026-12-11T00:00:00Z, daily tier
reset). The zai fallback is also dead (`1113 Insufficient balance or no
resource package`).

**Blocker 3 (delivery): guest pushes are refused by configuration.** The
boot log (20:32:08): `GIT RELAY FAIL: credential "github" unresolvable: …
(MAQUINISTA_EGRESS_CRED_GITHUB) — every git.relay request will be refused`.
The relay resolves ref `github` → env `MAQUINISTA_EGRESS_CRED_GITHUB`
(gitrelay.go:60 DefaultCredRef; creds.go:77), read live from the **daemon
process environment** (5-min cache, `os.LookupEnv`). The daemon's `.env`
defines `MAQUINISTA_EGRESS_CRED_GH` — a name mismatch — so a guest git push
(403 `credential "github" could not be resolved`) can never deliver VM work;
and VM work lives only in the per-boot `disk.img`, destroyed at teardown. A
requeued round under this condition produces doomed-by-design work: the
implementor can build and commit in `/work`, but the branch cannot leave the
VM and dies with the leg.

## Resolution

The card's two arms ("re-open the round … or close the task out") are both
wrong for the machine to take unilaterally:

- **Re-open is refused** — not because the task shouldn't continue (it
  should: MAQ-294 is real, unstarted work), but because the delivery path is
  dead (blocker 3) and the model path was dead until the 00:00 UTC reset
  (blocker 2). `maquinista requeue` would mint r98 into a round whose
  committed work cannot leave the VM — burning another park cycle and
  manufacturing the next card.
- **Close is refused** — nothing was abandoned; there is no artifact to
  abandon.

Per the card's own contract ("Doctor must NOT auto-repair this — the fix leg
is the merger-phase state transition") and the MAQ-330 precedent (the heal
lands the owed artifact and ships evidence only), this heal ships the
diagnosis and leaves the card standing: it stays loud until an operator
unblocks delivery, which is precisely the card's function.

### Fix shapes (for the follow-up legs — not repaired here)

1. **Sweep race (P-class, code).** Match the row by id as well as window:
   pipeline legs are pre-registered with `agents.id == leg name`, so
   `WHERE tmux_window = ANY($1) OR id = ANY($1)` (or an explicit
   `status='stopped' AND started_at > now()-'<boot grace>'` guard) closes
   the window without weakening the leak sweep. Alternative: `LiveLegs()`
   ignores dirs whose mtime is younger than the boot grace.
2. **Model quota (operator).** Recharge zai (the baked fallback) or raise
   the openrouter free-tier limit; the daily reset (00:00 UTC) temporarily
   unblocks 1000 requests. Until a guest-side model wiring exists
   (agentspawn.go:186), the box default decides — an operator model flip is
   a rootfs/profile concern, not per-task.
3. **Git relay credential (operator, E1 playbook).** Rename
   `MAQUINISTA_EGRESS_CRED_GH` → `MAQUINISTA_EGRESS_CRED_GITHUB` in the
   daemon's `.env` and restart the daemon (`make build` not required; env is
   read at exec and per-request from process env, 5-min cache). The boot
   line `GIT RELAY FAIL` is the falsifier: it must be absent after restart.

## arch/ impact

None — no structural change landed (dossier only). The sweep fix will carry
the arch duty when it lands (`arch/pipeline.md` §Watchdog/sweep semantics,
`arch/workspaces.md` if VM lifecycle wording changes).
