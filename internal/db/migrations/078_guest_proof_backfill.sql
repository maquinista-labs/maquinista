-- 078_guest_proof_backfill.sql
--
-- MAQ-492 review fix: two leftovers kept telling guest legs that a sandbox
-- VM proves via host-gate delegation, contradicting 077_guest_toolchain_souls
-- ("the sandbox rootfs bakes go/make/python3/psql ... run the proof in-guest").
--
-- (1) Fresh-DB ordering bug: 077_guest_toolchain_souls.sql rewrites the
--     MAQ-304 completion truths, but 077_named_proof_protocols.sql sorts
--     AFTER it alphabetically and APPENDS a MAQ-494 block whose sandbox
--     lines still say "(b) Go code change in a sandbox VM — PROOF:
--     host-gate ...". Any DB migrated by the pair ends with both statements
--     in the same core_truths. Rewrite the stale sandbox→host-gate wording
--     in place on the templates.
-- (2) Clone backfill: agent_souls rows are cloned from the templates at
--     spawn, so template fixes never reach agents that spawned before the
--     fix (077_read_discipline.sql is the precedent for touching both
--     tables). Apply the same replacements to existing clones — both the
--     pre-077 MAQ-304 wording and the stale MAQ-494 sandbox→host-gate line.
--
-- replace() is a no-op when the needle is absent, so re-runs and fresh DBs
-- (no clones yet) are safe by construction.

DO $mig$
DECLARE
    -- Stale MAQ-494 sandbox→host-gate wording appended by 077_named_proof_protocols.sql
    w494_old text := $s$(b) Go code change in a sandbox VM — `PROOF: host-gate branch=<branch> sha=<pushed-commit>`: the push is the hand-off and the host pre-review/merge gate runs build+vet+test on origin/<branch>;$s$;
    w494_new text := $s$(b) Go code change in a sandbox VM — the rootfs bakes go/make/python3/psql with module-proxy egress (MAQ-492), so run `PROOF: go-test packages=<packages>` in-guest; `PROOF: host-gate branch=<branch> sha=<pushed-commit>` is the explicit fallback only when `go` is absent (an image that predates MAQ-492 — then the push is the hand-off and the host pre-review/merge gate runs build+vet+test on origin/<branch>);$s$;
    f494_old text := $s$Re-run the touched proofs and name the carrying substrate: `PROOF: go-test packages=<touched packages>` where the toolchain exists; `PROOF: host-gate branch=<branch> sha=<pushed-commit>` in a sandbox VM (the push is the hand-off and the host gate executes on origin/<branch>);$s$;
    f494_new text := $s$Re-run the touched proofs and name the carrying substrate: `PROOF: go-test packages=<touched packages>` in the substrate you work in — the sandbox rootfs bakes go/make/python3/psql with module-proxy egress (MAQ-492); `PROOF: host-gate branch=<branch> sha=<pushed-commit>` only when `go` is absent (an image that predates MAQ-492: the push is the hand-off and the host gate executes on origin/<branch>);$s$;
    m494_old text := $s$(b) resolution inside a sandbox VM — `PROOF: host-gate branch=<branch> sha=<pushed-resolution-commit>` (the push is the hand-off; the queue's quality gate executes on origin/<branch>);$s$;
    m494_new text := $s$(b) resolution inside a sandbox VM — the baked Go toolchain and module-proxy egress (MAQ-492) run `PROOF: go-test packages=<touched packages>` in-guest; `PROOF: host-gate branch=<branch> sha=<pushed-resolution-commit>` is the fallback only when `go` is absent (an image that predates MAQ-492: the push is the hand-off; the queue's quality gate executes on origin/<branch>);$s$;
    -- Pre-077 MAQ-304 wording (077_guest_toolchain_souls.sql needles)
    w304_old text := $s$- Every commit passes check_commit.py; every named proof in checks.md runs green at HEAD before completion is signaled. Run proofs where the toolchain lives: locally in a full checkout; in a sandbox VM the push IS the proof hand-off and the host CI/merge gate executes them on the pushed tree — say which carries them.$s$;
    w304_new text := $s$- Every commit passes check_commit.py; every named proof in checks.md runs green at HEAD before completion is signaled. Run the named proofs in the substrate you work in: the sandbox rootfs bakes go/make/python3/psql and Go module-proxy egress (MAQ-492), so `go test`/`go vet` run in-guest; if `go` is absent (an image that predates MAQ-492), delegate the proof to the host gate and say so. The host CI/merge gate still re-runs them on the pushed tree. Never substitute a structural or improvised check for a named proof.$s$;
    f304_old text := $s$- Re-run every proof the findings touched before completion is signaled — locally where the toolchain exists; in a sandbox VM the push is the proof hand-off and the host gates (CI, merge quality gate) carry the execution; name which proofs you delegated to the host gate.$s$;
    f304_new text := $s$- Re-run every proof the findings touched before completion is signaled — in a sandbox VM the baked go/make/python3/psql toolchain and module-proxy egress (MAQ-492) run the named proofs in-guest; if `go` is absent (an image that predates MAQ-492), delegate it to the host gates and say so. The host gates (CI, merge quality gate) still re-run them on the pushed tree. Do not delegate a proof you can run.$s$;
    m304_old text := $s$- Only a green proof earns VERDICT: merged — `go build ./...` plus `go test` on the touched packages must pass after the resolution where a toolchain exists; in a sandbox VM the pushed resolution is verified by the queue's quality gate, and your proof argument says the gate carries it.$s$;
    m304_new text := $s$- Only a green proof earns VERDICT: merged — `go build ./...` plus `go test` on the touched packages must pass after the resolution; in a sandbox VM the baked Go toolchain and module-proxy egress (MAQ-492) run them in-guest (if `go` is absent, an image that predates MAQ-492, the queue's quality gate carries it and your proof argument says so); the queue's quality gate still re-runs them on the pushed resolution.$s$;
BEGIN
    -- (1) Templates: fix the appended MAQ-494 wording, whatever the apply order was.
    UPDATE soul_templates
       SET core_truths = replace(replace(replace(core_truths, w494_old, w494_new), f494_old, f494_new), m494_old, m494_new);

    -- (2) Clones: agents spawned before 077/078 carry the pre-fix text.
    UPDATE agent_souls
       SET core_truths = replace(replace(replace(core_truths, w494_old, w494_new), f494_old, f494_new), m494_old, m494_new);
    UPDATE agent_souls
       SET core_truths = replace(replace(replace(core_truths, w304_old, w304_new), f304_old, f304_new), m304_old, m304_new);
END
$mig$;
