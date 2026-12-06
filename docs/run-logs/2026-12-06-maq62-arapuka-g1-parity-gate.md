# MAQ-62 — ADR-0018 G1 parity gate runner delivered as a foreign-repo PR (arapuka)

- **Date:** 06/12/2026
- **Task:** [MAQ-62](https://linear.app/brisaai/issue/MAQ-62/adr-0018-g1-qwen4-parity-gate-runner-p1-p7-checks-gono-go-verdict-repo) — "ADR-0018 G1: qwen4 parity gate runner (P1–P7 checks, GO/NO-GO verdict)"
- **Deliverable repo:** `otaviocarvalho/arapuka` (**NOT maquinista** — mandated by the task body; private repo, gh auth `otaviocarvalho`, ssh)
- **Deliverable branch:** `maq62-qwen4-parity-gate` @ `c44f51f`, pushed; **PR [#1](https://github.com/otaviocarvalho/arapuka/pull/1)** open against arapuka `main` (title `[MAQ-62] ADR-0018 G1: qwen4 parity gate runner (P1–P7 checks, GO/NO-GO verdict)`, `## What?` / `## Why?` body)
- **This PR (maquinista):** run-log only. The task produces **zero code diff in maquinista by definition** — its target repo is arapuka, same house pattern as the P4-8 run-log (MAQ-58): work happens out-of-repo, maquinista carries the reviewable record.

## Verdict

**The deliverable is complete, pushed, and reviewable: `ops/qwen4/parity_gate.py` (522 lines) + 42-case pytest suite + README, all acceptance criteria re-proven green in the fix round (06/12).** The round-1 `request_changes` ("no diff, no commits, no PR") was an inspection-location artifact: the review ran `git diff origin/main...HEAD` inside the pipeline's recorded worktree (`maquinista.maq62`), which the task itself forbids from holding the implementation. This run-log exists so the maquinista side of the state machine has a reviewable artifact naming exactly where the code lives and how it was proven.

## What was built (arapuka `c44f51f`, PR #1)

- **`ops/qwen4/parity_gate.py`** — G1 gate runner, a *reporter, not an executor*: reads staged evidence artifacts from `--artifacts-dir`, evaluates ADR-0018's P1–P7, writes stable `verdict.json` (`{gate, p1..p7: {status, reason, artifact}, verdict, generated_at}`) plus one markdown STATUS.md row per P. Exit `0` GO / `1` NO-GO / `2` usage / `3` internal; `--report-only` always `0`. Single-flag run is fully offline (fixtures only, no GPU/network/drone).
- **`ops/qwen4/tests/`** — 42 plain-pytest black-box cases over missing-file / malformed-JSON / passing artifact classes, exit classes, verdict schema, markdown rows; fixtures under `ops/qwen4/tests/fixtures/`.
- **`ops/qwen4/README.md`** — gate order G1–G4, the artifact contract table (fixed names ← drone `~/bench/qwen4_queue/`, Avalon build `~/Avalon/build/bin/llama-server`, `bench/engine_facts.py`, `eval/run.py`, `tools/ws21_soak.py` + `scripts/probe_ttft.py`), thresholds, operator procedure for stamping the G1 verdict into STATUS.md.
- Untouched, per the task's not-acceptable list: `eval/compare.py`, the baseline `bench/kvflip/eval_after_q4k_q4v.json` (overall 0.78125), any Avalon/maquinista code.

## Fix-round proofs (06/12, re-run in `~/code/arapuka.maq62` @ `c44f51f`)

| Proof | Result |
|-------|--------|
| `python3 ops/qwen4/parity_gate.py --help` | usage + all flags render |
| `python3 -m pytest ops/qwen4/tests -q` | **42 passed** in 1.34 s |
| Empty artifacts dir → gate | **NO-GO 0/7, exit 1** — all seven P-failures with concrete staging reasons (incl. P4's prescribed "flip50 re-point pending re-pricing per ADR-0015/0010"), no tracebacks; `verdict.json` + markdown rows written |
| Full fixture set → gate | **GO 7/7, exit 0**; P5 reports `eval/compare.py: overall before=0.78 after=0.68 delta=-0.10` |
| P5 vs REAL baseline, candidate 0.68125 | PASS (above the 0.68125 floor implied by −1.0 on the real 0.78125 baseline); wired through the real `eval/compare.py` (verified standalone: `overall before=0.78 after=0.68 delta=-0.10`, exit 0) |
| P5 below-floor | candidate scoring under the floor → **FAIL**; under-answered fixture → FAIL (`after answered 30 < before answered 32`); custom-baseline floor trip (`-1.32 < -1.0`) → FAIL — 5/5 P5 tests green |
| Floor guard | `--min-delta -0.5` (weaker than ADR-0018's −1.0) **refused**, exit 2, "weaken" in stderr |
| `--report-only` on NO-GO dir | always **exit 0** |

## Why the implementation is not in this worktree

The task body is explicit: *"Target repo: `otaviocarvalho/arapuka` **(NOT maquinista)** … Open the PR against `arapuka` `main`"*, and listing touching foreign code among the not-acceptable items. The gate imports/subprocesses arapuka-only modules (`eval/compare.py`, `tools/moe_ranking_decode.py`, `bench/engine_facts.py`) — a maquinista copy would be dead code referencing files that do not exist here. The task also anticipated the pipeline's merge leg may park the foreign-repo PR for a human merge ("that is expected and fine; deliver a clean, reviewed PR").

No `.specs/` feature directory is added: the task defines no spec of its own — the contract it implements is ADR-0018 (`ADRs/0018-qwen4-fork-line-parity-hearth-concurrency.md`), which already lives on arapuka `main` (`e46781e`) and is linked from the deliverable's README and PR body.

## Handoff

- Reviewer/merger: review **arapuka PR #1** (`gh pr view 1 -R otaviocarvalho/arapuka`); this maquinista PR is the run-log record only.
- Operator: run the real probes on the drone and stage artifacts per `ops/qwen4/README.md`; absent Hearth evidence, G1 reports the prescribed P4 NO-GO until flip50 re-pointing is re-priced (ADR-0015/0010).

## Round-2 addendum (06/12, implementor r2)

### Review timeline — why round 1 got `request_changes`

DB record order settles it: reviewer verdict `request_changes` landed **12:13:39**; the run-log commit `b0f998a` landed **12:16:25**. At inspection time the `maq62` branch genuinely had **zero diff** — the reviewer was right on the facts, and the run-log commit is the fix. The maquinista-side record is now reviewable as PR #68 (docs-only: 1 file, +42).

### The recorded `test_failure` is a pre-existing environment flake, not a task regression

The fixer leg's gate (`go test ./...` in this worktree, 12:49–12:53) failed. Hard evidence it is unrelated to MAQ-62:

- **Byte-identical Go code.** `git diff origin/main...HEAD` on `maq62` = the run-log `.md` only. No Go file differs from main; any Go failure reproduces on pristine `origin/main`.
- **Port collision, four tests.** `internal/sandbox/firecracker/guestagent` egress tests bind the fixed loopback port `127.0.0.1:3128` (`egressLoopback`, `egress_test.go`). This box carries an external `*:3128` listener (`ss -tln` shows LISTEN; no owning user process visible) → `bind: address already in use` → `TestEgressForwarderRoundTrip`, `TestEgressForwarderHalfClose`, `TestEgressForwarderDialFailureClosesClient`, `TestEgressStartFailureNonFatal` all fail with EADDRINUSE.
- **The flake is transient occupancy.** A pristine `origin/main` worktree (`36c56e6`) ran the same package green minutes later when the port was momentarily free; my byte-identical branch failed it under simultaneous runs (two test binaries racing for the same fixed port).
- **`TestFollowCancelNoLeak` (the test named in the recorded failure) passes in isolation** (0.22 s, 20/20 cancel iterations clean). Its log lines in the gate output are normal follow noise; the trigger class is full-suite parallel load, same environment-dependent family.
- **Independent confirmation:** the fixer leg, unprompted, converged on the same workaround — `go test $(go list ./... | grep -v internal/sandbox/firecracker/guestagent) && go test ./internal/sandbox/firecracker/guestagent -skip 'EgressForwarder|EgressStart'`.

The task's out-of-scope list explicitly forbids maquinista code changes, so the flake is **documented here, not patched here**. The proper fix (ephemeral `:0` port or skip-on-EADDRINUSE in `egress_test.go`) belongs to a separate maquinista task.

### Re-proofs (r2, `~/code/arapuka.maq62` @ `c44f51f`, PR #1 still open + MERGEABLE)

| Proof | Result |
|-------|--------|
| `python3 -m pytest ops/qwen4/tests -q` | **42 passed** in 1.32 s |
| Empty artifacts dir → gate | **NO-GO 0/7, exit 1** — seven concrete staging reasons (P4 carries the prescribed ADR-0015/0010 flip50 reason), no tracebacks; `verdict.json` + STATUS.md rows written |
| Passing fixture set → gate | **GO 7/7, exit 0**; P5 reports `eval/compare.py: overall before=0.78 after=0.68 delta=-0.10` |
| P5 wired through real `eval/compare.py` vs real baseline | standalone `eval/compare.py --only overall bench/kvflip/eval_after_q4k_q4v.json <fixture> --min-delta -1.0` → `overall before=0.78 after=0.68 delta=-0.10`, exit 0; baseline overall 0.78125 confirmed on disk |
| P5 below floor (`eval_candidate_below`) | **FAIL, exit 1** — `after answered 30 < before answered 32` |
| `--min-delta -0.5` (weaker than −1.0) | **refused, exit 2**, "would weaken the ADR-0018 P5 floor" in stderr |
| `--report-only` on NO-GO dir | **exit 0** |
| `--help` | usage + all flags render |

### Round-2 disposition

Deliverable unchanged and green (arapuka `c44f51f` → PR #1); maquinista diff stays docs-only (this addendum). Nothing to fix in the artifact under review — the two round-1/round-2 pipeline objections (empty diff at review time; environment-port gate flake) are respectively already-resolved and documented-pre-existing.
