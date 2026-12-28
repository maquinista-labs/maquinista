-- 077_guest_toolchain_souls.sql
--
-- MAQ-492: the sandbox rootfs now bakes the proof toolchain (go, make,
-- python3, postgresql17-client/psql). MAQ-304's completion contracts still
-- tell guest legs to delegate every proof to the host gate because "the
-- sandbox VM has no toolchain"; that is no longer true and MAQ-483 showed
-- the consequence — legs substituted structural checks for the named proof.
--
-- These are UPDATEs, not new souls. The host merge quality gate and the
-- pre-review compile gate remain in place and still re-run on the pushed
-- tree; the contract change is that a guest must now run the named proof
-- in-guest when it can, instead of treating the push as a substitute.
--
-- Deploy ordering: the rootfs and the daemon roll separately. Until the
-- MAQ-492 image is deployed, a guest still lacks `go`; the contract below
-- therefore keeps the host-gate fallback explicit for an image that
-- predates MAQ-492. Once the image is rolled, in-guest execution is
-- mandatory (the module-proxy egress rules are seeded at spawn/respawn).
--
-- replace() keeps the untouched truths byte-identical (no whole-block
-- rewrite), so a later edit to another truth line cannot be clobbered here.

UPDATE soul_templates SET
    core_truths = replace(
        core_truths,
        '- Every commit passes check_commit.py; every named proof in checks.md runs green at HEAD before completion is signaled. Run proofs where the toolchain lives: locally in a full checkout; in a sandbox VM the push IS the proof hand-off and the host CI/merge gate executes them on the pushed tree — say which carries them.',
        '- Every commit passes check_commit.py; every named proof in checks.md runs green at HEAD before completion is signaled. Run the named proofs in the substrate you work in: the sandbox rootfs bakes go/make/python3/psql and Go module-proxy egress (MAQ-492), so `go test`/`go vet` run in-guest; if `go` is absent (an image that predates MAQ-492), delegate the proof to the host gate and say so. The host CI/merge gate still re-runs them on the pushed tree. Never substitute a structural or improvised check for a named proof.'
    )
WHERE id = 'pipeline-worker';

UPDATE soul_templates SET
    core_truths = replace(
        core_truths,
        '- Re-run every proof the findings touched before completion is signaled — locally where the toolchain exists; in a sandbox VM the push is the proof hand-off and the host gates (CI, merge quality gate) carry the execution; name which proofs you delegated to the host gate.',
        '- Re-run every proof the findings touched before completion is signaled — in a sandbox VM the baked go/make/python3/psql toolchain and module-proxy egress (MAQ-492) run the named proofs in-guest; if `go` is absent (an image that predates MAQ-492), delegate it to the host gates and say so. The host gates (CI, merge quality gate) still re-run them on the pushed tree. Do not delegate a proof you can run.'
    )
WHERE id = 'pipeline-fixer';

UPDATE soul_templates SET
    core_truths = replace(
        core_truths,
        '- Only a green proof earns VERDICT: merged — `go build ./...` plus `go test` on the touched packages must pass after the resolution where a toolchain exists; in a sandbox VM the pushed resolution is verified by the queue''s quality gate, and your proof argument says the gate carries it.',
        '- Only a green proof earns VERDICT: merged — `go build ./...` plus `go test` on the touched packages must pass after the resolution; in a sandbox VM the baked Go toolchain and module-proxy egress (MAQ-492) run them in-guest (if `go` is absent, an image that predates MAQ-492, the queue''s quality gate carries it and your proof argument says so); the queue''s quality gate still re-runs them on the pushed resolution.'
    )
WHERE id = 'pipeline-merger';
