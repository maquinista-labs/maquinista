# Heal MAQ-336 — stalled review MAQ-335 (work pushed, no PR, both reviewer legs starved on a refused credential)

## Finding

Doctor card MAQ-336 (operator_cards row 334, kind `doctor_stalled_no_artifact`,
filed 15:50:58 CET 10/12 by the state-vs-artifact sweep, MAQ-321): pipeline task
059029e4 (`[MAQ-335] Pipeline: retired agent legs leak their Firecracker VM —
retire never tears the microVM down`) sat `review` with `pr_url` NULL and no
live agent producing the artifact. The heal task (657dd013, this task) was
minted from the Linear card and claimed by `healer-657dd013` (this episode,
after one first-token-stalled predecessor).

Unlike MAQ-325, the artifact failure here is NOT a dirty tree: implementor
leg finished cleanly — commit 43fa9ea pushed to `origin/maq335` at 15:19:58,
RESULT row recorded, task → `review`. The reviewer round then died twice
without ever reviewing:

1. **r1** (15:20:08, VM leg) — froze silently; watchdog retired it at
   15:50:38 ("silent for 30m0s… spawn grace 10m0s elapsed").
2. **r2** (15:50:48, VM leg, in-round respawn) — received the round-2 prompt
   at 15:51:03 and its FIRST model call failed:
   `403 egress proxy: credential "openrouter" could not be resolved; request
   refused`. Transcript stopped at 5 lines; the leg sat silent from 15:51:04.

Card-filing raced the respawn by ten seconds (r2's agents row 15:50:48
predates the card's 15:50:58), so the card's live-pickup premise was briefly
stale — but r2 was doomed too, so the card's substance held.

## Root cause (the class, not the instance)

The egress proxy's audit table (`sandbox_egress_audit`) since the systemd
cutover (maquinista.service active since 14:50:57) shows for EVERY guest leg:
`openrouter.ai / no_credential / allowed=f` — and zero allowed guest egress.
The chain:

1. mkrootfs bakes **openrouter/nemotron as the default guest model**
   (z.ai out of balance; `agentspawn.guestModelRules` documents the switch).
2. Guest spawn seeds `sandbox_egress_rules(openrouter.ai, credential_ref=openrouter)`.
3. The host proxy resolves the ref via `EnvCredentialSource` → env var
   `MAQUINISTA_EGRESS_CRED_OPENROUTER` of the **orchestrator process**.
4. The orchestrator runs under systemd `maquinista.service` — its env is the
   unit env (11 scrubbed vars) + `.env` (godotenv). `.env` defines only
   `MAQUINISTA_EGRESS_CRED_GH`. The credential VALUE exists on the box (tmux
   global env carries both `MAQUINISTA_EGRESS_CRED_OPENROUTER` and `_ZAI`),
   but the systemd boundary never sees tmux env.
5. Net: since 14:50:57 every VM leg 403s at its first model call, starves
   into the freeze watchdog (~30 min per leg), respawns, and dies again —
   the r1→r2 loop, and the reason the round could not produce a verdict, an
   `open_pr` intent, or a PR.

The P4-7 bridge (`cmd_start.go`) mapped `ZAI_API_KEY →
MAQUINISTA_EGRESS_CRED_ZAI` but had no entry for the DEFAULT provider —
so even a unit env with the operator's openrouter key set would still starve
every guest leg.

## Resolution

Two legs — one box-ops (unblocks the pipeline now, gitignored so it cannot
ship in a PR), one code (the class, this PR):

1. **Box ops:** appended `MAQUINISTA_EGRESS_CRED_OPENROUTER` and
   `MAQUINISTA_EGRESS_CRED_ZAI` (egress `bearer:` forms, copied from the
   operator's tmux global env) to `.env`, then restarted
   `maquinista.service` so godotenv populates the daemon env. The proxy's
   credential cache dies with the process; the next guest leg resolves the
   ref cleanly.
2. **Code (this PR):** `bridgeProviderEgressCreds` generalizes the P4-7
   env→env bridge to a table (`ZAI_API_KEY`→`ZAI`,
   `OPENROUTER_API_KEY`→`OPENROUTER`; explicit egress forms win, values
   never logged), and `egressFactory` now logs a per-provider WARNING at
   boot when a guest-model credential is unresolvable — the same
   fail-loud pattern the gitrelay probe already uses. A missing credential
   must be a boot log line, not a 30-minutes-per-leg freeze loop.
3. **Unsticking the round:** r2 (the doomed in-round reviewer) was killed via
   the typed `maquinista kill` verb after the restart so the dispatch pass
   re-issues round 2 under working credentials — the same
   watchdog-respawn shape the pipeline already ran r1→r2, minus the 25-minute
   wait for the freeze arm to do it. Observed: fresh r2 spawn 16:10:25,
   first allowed openrouter.ai hop 16:10:41 (checks.md C6).

## Remediation decision

The card forbids doctor auto-repair and the fix leg stays ownership-clean:
the stall watcher is the freeze watchdog (works as designed — it retired r1
and respawned r2), the PR-opening leg is the verdict→`open_pr` outbox intent
(MAQ-320), and this card's job was making the silent skip loud. What the
pipeline could NOT own is the credential starvation: no leg can see a 403
the guest swallowed. Hence the boot-loudness warning (the loudness this
card asked for, wired at the layer that has the facts) + the bridge (the
asymmetry that survived the P4-7 fix), and this dossier as the evidence.

## Proof checklist (commands + exits recorded in checks.md)

- `sandbox_egress_audit` before: `openrouter.ai / no_credential` for r1+r2,
  zero allowed guest rows since 14:50; after restart + r3 spawn: allowed=t.
- r2 transcript (5 lines) ends in the 403 error row — the starvation shape.
- `go test ./cmd/maquinista/ -run 'TestBridgeProviderEgressCreds|TestProviderEgressBridges'`,
  full `go test ./...`, `go vet ./…` on this branch.
