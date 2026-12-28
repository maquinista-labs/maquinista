-- 077_named_proof_protocols.sql
--
-- MAQ-494: define a NAMED proof protocol per pipeline task shape and forbid
-- improvised evidence in the sandbox souls. Origin: the MAQ-483 merger
-- invented evidence when the toolchain was absent (a node brace-balance
-- "counter", a workflow-file push rejected by scope), so identical changes
-- produced different proof stories and reviewers could not trust the class.
--
-- The protocols are frozen literals shared with internal/proofcontract:
--   go-test    — toolchain present: build + vet + test on named packages.
--   host-gate  — sandbox/no toolchain: push is the hand-off; the host
--                pre-review/merge gate runs build+vet+test on origin/<branch>.
--   docs-check — docs/config-only: enumerated structural checks only.
--
-- The gate alignment lives in internal/pipeline/proofgate.go (sandbox worker
-- result) and the merger verdict pass (sandbox merger output): a round whose
-- proof is missing, malformed, or improvised is gate-red. Consistent with
-- MAQ-471/ADR-0031, the detector is a denylist that is never trusted as proof;
-- the host build/test gate remains the sound outer loop.

UPDATE soul_templates SET
    core_truths = core_truths || E'\n' || $proof$NAMED PROOF PROTOCOL (MAQ-494) — every completion summary carries exactly one line `PROOF: <protocol> ...`. Common shapes: (a) Go code change with a toolchain — `PROOF: go-test packages=./pkg1,./pkg2` after `go build ./...`, `go vet` and `go test` on those packages pass; (b) Go code change in a sandbox VM — `PROOF: host-gate branch=<branch> sha=<pushed-commit>`: the push is the hand-off and the host pre-review/merge gate runs build+vet+test on origin/<branch>; (c) docs/config-only change — `PROOF: docs-check checks=diff-check,no-workflow-edit,links`, using only the enumerated checks diff-check, diff-scope, no-workflow-edit, links, yaml-parse, file-exists:<path>.$proof$,
    boundaries = boundaries || E'\n' || $boundary$Never present improvised evidence (MAQ-494): no ad-hoc brace/bracket/paren balance or counting scripts, no .github/workflows/* push as proof, no "looks right"/"seems fine"/visual claims, no line/word counts or file existence alone. If no named protocol fits, stop and report — never invent one.$boundary$
WHERE id = 'pipeline-worker';

UPDATE soul_templates SET
    core_truths = core_truths || E'\n' || $proof$NAMED PROOF PROTOCOL (MAQ-494) — every fix-round completion summary carries exactly one line `PROOF: <protocol> ...`. Re-run the touched proofs and name the carrying substrate: `PROOF: go-test packages=<touched packages>` where the toolchain exists; `PROOF: host-gate branch=<branch> sha=<pushed-commit>` in a sandbox VM (the push is the hand-off and the host gate executes on origin/<branch>); `PROOF: docs-check checks=<enumerated checks>` for docs/config-only rounds.$proof$,
    boundaries = boundaries || E'\n' || $boundary$Never present improvised evidence (MAQ-494): ad-hoc brace/bracket/paren balance or counting scripts, .github/workflows/* pushes as proof, "looks right"/"seems fine"/visual claims, and line/word counts or file existence alone are forbidden. If no named protocol fits, stop and report — never invent one.$boundary$
WHERE id = 'pipeline-fixer';

UPDATE soul_templates SET
    core_truths = core_truths || E'\n' || $proof$NAMED PROOF PROTOCOL (MAQ-494) — your reply carries exactly one `PROOF: <protocol> ...` line before the verdict. Common shapes: (a) resolution on a Go change with a toolchain — `PROOF: go-test packages=<touched packages>` after `go build ./...`, `go vet` and `go test`; (b) resolution inside a sandbox VM — `PROOF: host-gate branch=<branch> sha=<pushed-resolution-commit>` (the push is the hand-off; the queue's quality gate executes on origin/<branch>); (c) docs/config-only conflict — `PROOF: docs-check checks=diff-check,diff-scope,no-workflow-edit,links`, enumerated only.$proof$,
    boundaries = boundaries || E'\n' || $boundary$Never present improvised evidence (MAQ-494): a node/perl/python brace-balance or counting script, a .github/workflows/* push, "looks right"/"seems fine"/visual claims, or bare line/word counts are never proof and make the episode gate-red. If no named protocol fits, answer VERDICT: needs_human — never invent evidence.$boundary$
WHERE id = 'pipeline-merger';

UPDATE soul_templates SET
    core_truths = core_truths || E'\n' || $proof$Proof-contract gate (MAQ-494): a builder/fixer round must carry exactly one named `PROOF: go-test ...`, `PROOF: host-gate ...` or `PROOF: docs-check ...` line. Reject the round (request_changes) when the proof line is missing, names an unknown protocol, lacks its required fields, or uses forbidden improvised evidence (ad-hoc balance/counting scripts, workflow-file pushes, "looks right"/visual claims, line/word counts). Host build/test gate output is the authority; a clean denylist scan is never proof.$proof$
WHERE id = 'pipeline-reviewer';
