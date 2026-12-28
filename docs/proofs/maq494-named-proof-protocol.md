# MAQ-494 — named proof protocol and resolve-leg rehearsal

- **Status:** implemented (automated rehearsal; host gate executes on the pushed branch)
- **Contract:** `internal/proofcontract`
- **Gate:** `internal/pipeline/proofgate.go` + merger verdict pass

## Named protocols

Every sandbox completion summary / merger verdict carries exactly one line:

```text
PROOF: go-test packages=<comma-separated packages>
PROOF: host-gate branch=<branch> sha=<pushed-commit>
PROOF: docs-check checks=<diff-check,diff-scope,no-workflow-edit,links,yaml-parse,file-exists:path>
```

- `go-test` — toolchain present; build, vet and test on those packages passed.
- `host-gate` — no toolchain (sandbox VM); the push is the hand-off and the
  host pre-review/merge gate runs build+vet+test on `origin/<branch>`.
- `docs-check` — docs/config-only changes; only the enumerated structural
  checks above, never an ad-hoc script.

Forbidden evidence classes: ad-hoc brace/bracket/paren balance or counting
scripts, workflow-file pushes, "looks right"/"seems fine"/visual claims, and
line/word counts or file existence alone.

## Resolve-leg rehearsal

`TestMergerVerdict_SandboxNamedProofResolveRehearsal` in
`internal/pipeline/merger_test.go` drives one real rebase-conflict episode end
to end:

1. the conflict arm writes `merge_conflict` and releases the queue entry;
2. a sandbox merger (`runner_type='vm'`) resolves keep-both, force-pushes the
   resolution, and emits
   `PROOF: host-gate branch=<branch> sha=<pushed-commit>` before
   `VERDICT: merged`;
3. the verdict pass validates the named protocol, consumes the episode, and
   the normal merge path completes (`done/merged`).

`TestMergerVerdict_SandboxImprovisedProofParks` is the negative control: a
`PROOF: brace-balance ...` line is gate-red and parks needs-human.
`TestRunProofContractGate` pins the merge-boundary rejection for sandbox
worker results.
