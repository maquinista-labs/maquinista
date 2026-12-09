# MAQ-302 — the credentialed git relay, proven from inside a real VM (green)

- **Date:** 09/12/2026
- **Host:** barceloneta (`/dev/kvm`, assets `~/sandbox-assets`, FC `firecracker-v1.17.0-x86_64`,
  proof run dir `~/sandbox-gitrelay-run/`)
- **Worktree:** `~/code/maquinista.maq302` (branch `maq302`)
- **Gate:** `scripts/sandbox-gitrelay-proof.sh` → `TestGitRelayVMProof`
  (`internal/sandbox/firecracker/gitrelay_proof_test.go`, `MAQUINISTA_GITRELAY_PROOF=1`,
  shared TestMain teardown with the KVM/E2 gates)

## Verdict

**ADR-0021 unblock #1 is closed on the box. A real microVM cloned the task repo and
pushed a guest-made commit to a scratch branch through the credentialed git relay with
ZERO credentials in the guest — 5 authenticated upstream requests, 0 bare — and an
out-of-scope clone was refused pre-contact. Final proof run, 6.14 s wall:**

```
=== RUN   TestGitRelayVMProof
    gitrelay_proof_test.go:154: PROOF boot: relayproof up, exec channel answering
    gitrelay_proof_test.go:179: PROOF fetch: guest cloned acme/widget through the relay (31 bytes output)
    gitrelay_proof_test.go:192: PROOF push: guest commit landed as refs/heads/scratch-proof on the upstream (b60a3c3544e5)
    gitrelay_proof_test.go:203: PROOF no-empty-auth: 5 authenticated requests, 0 bare
    gitrelay_proof_test.go:225: PROOF scope: out-of-scope clone refused with the diagnostic
    gitrelay_proof_test.go:232: PROOF teardown: VM killed, no orphans — MAQ-302 box proof GREEN
--- PASS: TestGitRelayVMProof (6.14s)
PASS
== driver no-orphan re-verify:
ORPHAN_CHECK=clean
```

## What was built

| Piece | Role |
|---|---|
| `internal/sandbox/gitrelay` | The relay: an `http.Handler` that rewrites `http://git.relay/<owner>/<repo>.git/...` → `<upstream>/<same path>` (default `https://github.com`), injects the host-held token, streams both directions (chunked receive-pack included), follows same-host redirects internally (repo renames), refuses cross-host redirects loudly. |
| `internal/egress` — `Proxy.LocalRoutes` | The mount seam: a host with an allowlist row AND a mounted route is served in-process (origin-form, proxy-hop headers stripped); CONNECT to a routed host is refused (`connect_refused`); routing never widens policy (route without rule row stays 403 `not_allowlisted`); every hop audited. |
| `agentspawn.spawnFreshVM` | Spawn-time seam: task-bound VM spawns insert the rule row (`host='git.relay'`, credential_ref NULL — the token never enters the DB) and export `MAQUINISTA_GIT_REMOTE=http://git.relay/<slug>.git` (slug from the worktree origin). Best-effort + loud logs; the ADR-0021 pin (`GuestCapableRoles` empty) is unchanged — this lands the MECHANISM behind the default-deny pin. |
| `cmd_start.egressFactory` | Orchestrator wiring: shared `EnvCredentialSource`, `CheckCredential` at boot (missing token = startup log line), per-agent relay scoped to the task repo slug (no slug → no route, fail closed). |
| `scripts/sandbox-gitrelay-proof.sh` | Box gate driver (mirrors `sandbox-e2-gate.sh`: build test binary, `timeout -s TERM`, pgrep orphan re-verify). |

## Design decisions worth recording

1. **The relay hangs off the egress channel; it does not add a listener.** The guest's
   only host-reachable HTTP path is loopback 3128 → vsock 5004 → the egress Proxy.
   A standalone relay port would be unreachable from any VM, so the relay is an
   in-process handler behind `LocalRoutes` — same allowlist gate, same audit trail,
   and CONNECT tunneling to the routed host is refused BY DESIGN (a TLS tunnel would
   bypass the handler entirely; the route is plain-http by contract, exactly the
   ADR-0021 credential-wall argument).
2. **The relay, not the egress proxy, owns the token.** Ticket-literal ("the relay
   rewrites … injecting the host-held token"; "relay MUST fail loud"): per-request
   resolution through the same `CredentialSource` shape the proxy uses
   (`egress.EnvCredentialSource` satisfies it structurally), loud refusal + upstream
   untouched when missing, guest-supplied Authorization REPLACED (a guest must not
   smuggle its own identity nor shadow the host's). The rule row stays
   `credential_ref NULL`.
3. **Repo scoping is fail-closed.** The host-held PAT must not become an open proxy:
   the per-agent relay serves only the task-repo slug; no slug → no route (and the
   bare rule row then just fails at the dial — loud, no access).
4. **Streaming is the contract, not an optimization.** `git push` past
   `http.postBuffer` sends chunked receive-pack bodies; the relay passes
   `ContentLength=-1` through and the response flushes per chunk. Unit-tested with a
   2 MiB push; the box proof pushes a small commit through the same path.

## Test gates

- `go test ./internal/sandbox/gitrelay/` — 7 tests: real-git clone+small push+chunked
  2 MiB push roundtrip against an authenticated `git http-backend` upstream
  (`TestRelayCloneAndPushRoundtrip`), loud-fail without token (upstream never
  contacted), repo scope, guest-auth override, same-host redirect followed /
  cross-host refused, slug parser, origin slug.
- `go test ./internal/egress/` — the existing 10-scenario proxy suite PLUS 4 new
  LocalRoutes tests (origin-form serving + audit, rule-required, CONNECT refused,
  chunked body streaming).
- `go test ./internal/agentspawn/ ./cmd/... ./internal/...` — full repo suite green
  (run-log note: `go vet ./...` clean; one Go suite at a time per ADR-0119 during the
  box proofs).
- Box proof: the run above.

## Token hygiene

The proof's credential is a proof-scoped value (`basic:x-access-token:gitrelay-proof-token`
encoded into the ready-to-use header form), never a real PAT; `CheckCredential` logs the
ref name, never the value; no token appears in any log line, audit row, or test output.
For production set `MAQUINISTA_EGRESS_CRED_GITHUB=basic:x-access-token:<PAT>` in the
orchestrator env.

## Remaining unblocks (ADR-0021, for the record)

The relay closes #1 only. Still open before any role enters `GuestCapableRoles`:
#2 guest→host completion channel, #3 guest proofs (Go toolchain or host-side gates),
#4 worktree staging + write-back. PR creation remains MAQ-298's completion-channel
ticket.
