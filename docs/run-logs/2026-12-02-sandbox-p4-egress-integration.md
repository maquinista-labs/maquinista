## Sandbox P4-6: egress proxy — integration report

### Goal
Give agents inside the sandbox outbound HTTP reach through an allowlist + credential-injection HTTP proxy on the host, while keeping zero credentials in the guest.

### What landed (PR #62)

| File | What |
|------|------|
| `internal/egress/egress.go` | Host-side proxy — connect to allowlist, follow redirects within it, inject credentials, refuse CONNECT for credentialed hosts with a diagnostic body mentioning the http:// URL. Audit rows always written. Fail-closed on DB error. |
| `internal/egress/store.go` | pgx Store — RulesForAgent (SELECT * FROM sandbox_egress_rules WHERE agent_id) + InsertAudit (INSERT INTO sandbox_egress_audit). |
| `internal/egress/creds.go` | EnvCredentialSource reading MAQUINISTA_EGRESS_CRED_<REF> env vars (bearer:, basic:<user>:<pass>, or bare token), TTL cache 5 min. |
| `migrations/043_sandbox_egress.sql` | Tables sandbox_egress_rules + sandbox_egress_audit; arch/database.md updated. |
| `guestagent/egress.go` | Loopback forwarder on 127.0.0.1:3128; per accepted conn dials AF_VSOCK CID 2 port 5004 (realEgressDial); pipeEgress respects half-close where supported. Best-effort start via startEgressForwarder. |
| `guestagent/egress_test.go` | 6 tests (round-trip, half-close, dial-retry, close-takedown, two clients, stale listener cleanup) using TCP pairs not net.Pipe so CloseWrite semantics are tested honestly. |
| `firecracker/provider.go` | Provider.Egress field (injected EgressFactory func); Spawn wires serveEgress(uds, proxy), decorates child env with HTTP_PROXY/HTTPS_PROXY/etc + NO_PROXY, registers server as instance closer. |
| `firecracker/instance.go` | closers slice + addCloser method; Kill drains closers (e.g. egressServer.Close drops socket file). |
| `firecracker/egress.go` | serveEgress: listens on `<uds_path>_5004`, serves http.Server with internal/egress Proxy. Close stops serving and removes socket file. |
| `firecracker/protocol/protocol.go` | PortEgress = 5004, EgressLoopback = "127.0.0.1:3128". |
| `arch/sandbox.md` | Updated: Decision 6 now includes proxy path; new Consequence paragraph; TODO item marked done. |
| `docs/run-logs/2026-12-02-sandbox-p4-egress-probe.md` | Proves guest→host vsock direction (AF_VSOCK CID 2 → `<uds_path>_<port>` unix socket). |

### Tests run
- `./internal/sandbox/firecracker`: **3 pass** (TestServeEgressUDSNaming, TestServeEgressProxyOverUDS, TestEgressEnv)
- `./internal/egress`: **33 pass** — all original egress tests stay green; race detector clean
- `./internal/sandbox/firecracker/guestagent`: **7 pass** (round-trip, half-close over TCP, no-dial-on-stop, client-takedown, two-concurrent, stale-close, follow-cancel-no-leak)
- Full suite `go test ./internal/sandbox/... ./internal/egress/`: **all pass**, no fail

### Notable decisions / trade-offs
1. **Direction**: guest-initiated vsock (CID 2 port 5004) proved correct on FC v1.17 at box; host never needs to initiate a channel. This is simpler than reservoir/pool.
2. **No credentials in guest**: the guest only speaks plain HTTP to its loopback; TLS happens entirely on the host side. The redirect-following is also done by the host-proxy (git's http→https is resolved internally).
3. **Half-close not propagated on vsock**: production AF_VSOCK wrapper lacks CloseWrite (vsockConnFromFD returns an os.File-backed Conn that has no CloseWrite method). Guests using HTTP 1.1 keep-alive work fine because the proxy pipes both directions concurrently. For git which opens short-lived connections, this is not a problem — the client reads to EOF regardless of whether its own half-close reached the proxy.

### Unfinished (for P4-7 gate)
- Box VM gate: real VM clone of public GitHub repo through the proxy + audit row verification.
- CI pipeline entrypoint wiring (who calls Provider.Spawn with egress enabled).
