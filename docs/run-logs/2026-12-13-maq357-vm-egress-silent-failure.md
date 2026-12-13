# MAQ-357 — VM egress `host dial: connection reset by peer` no longer kills a leg silently

- **Date:** 2026-12-13
- **Scope:** `internal/sandbox/firecracker/guestagent/egress.go` (guest dial
  resilience), `internal/monitor/conn_errors.go` + `monitor.go` (early signal)
- **Evidence source:** MAQ-355 fixer legs `78c7e652` r1/r2 (serial/transcript),
  plus the earlier MAQ-86 round-churn family.

## What the failure looked like

The transcript of a sandbox implementor/fixer ended on repeated assistant
entries of this exact shape:

```json
{"type":"message","message":{"role":"assistant","content":[],
 "stopReason":"error","errorMessage":"Connection error.",
 "usage":{"inputTokens":0,"outputTokens":0}}}
```

about every 10 s, then stopped growing. `serial.log` of the same VM carried
the matching guest-agent spam:

```
egress: host dial: connection reset by peer
```

until the log ended. The monitor's last `source=vm` activity preceded the
silence; no outbox row explained it. The only remaining actor was the 30-minute
freeze watchdog, which retired the leg and burned the round.

## Cause classification

This is the **host side of the egress channel**, not the model, the prompt, or
the guest runner. The guest's `forwardEgressConn` dials AF_VSOCK CID 2 / port
5004; Firecracker bridges that connect to the host unix listener
`<uds_path>_5004` served by `firecracker.serveEgress`. A reset at *dial* time
means the host-side bridge/listener was not accepting at that instant:

- the listener was being re-served (snapshot resume / adopted-VM attach
  re-serving egress on the stable UDS), or
- the transient vsock muxer/host path reset under concurrent spawn load, or
- the host-side HTTP server/listener lifecycle closed the path under the
  running leg.

The previous forwarder treated **one** such reset as terminal: it logged
`egress: host dial`, closed the guest client immediately, and returned. The pi
LLM client then reconnected as fast as its own retry loop allowed — producing
the ~10 s transcript cadence and the serial spam — with zero tokens and no
completion signal. The early failure was invisible to the pipeline because the
transcript entries carry empty content (`parsePiLine` returns nil) and therefore
never reached `agent_outbox`.

The unit test below reproduces the classified failure (dial-fail → retry →
success) without a VM; the live box evidence is the transcript/serial pair in
the ticket.

## Changes

1. **Guest egress dial retry/backoff.** `forwardEgressConn` now calls
   `dialEgressWithRetry`: up to 5 attempts with 100/200/400/800 ms backoff. A
   transient reset is absorbed and the client request continues; recovery is
   logged (`host dial recovered on attempt N`). A genuinely dead host still
   fails after the bound with a loud
   `egress: host dial failed after 5 attempts: …; closing client` line instead
   of a silent reset. `TestEgressForwarderDialRetrySucceeds` pins
   fail-twice-then-success and the full ping/pong round trip.
2. **Early host-side signal.** `monitor.detectConnectionErrors` tails the VM
   transcript mirror on growth. Three consecutive assistant connection-error
   entries (zero-token, `stopReason=error`) produce:
   - one structured journal line,
   - one `task_context` observation (`connection-error: …`),
   - one Pipeline notification via the stock outbox→relay path.
   One alert per continuous error run; any successful/non-error message closes
   the run so a later outage fires fresh. The detector intentionally does **not**
   write an `agent_outbox` row for the agent: that would reset the watchdog's
   liveness clock and hide a genuinely dead host. The normal freeze transition
   remains the backstop.
3. **Regression tests:** `internal/monitor/conn_errors_test.go` covers the tail
   counter, the VMSource glue, one-alert-per-run, recovery/reset, below-threshold
   silence, and stale-backlog silence.

## Out of scope (as specified)

- Watchdog budget/round tuning (MAQ-92/MAQ-353).
- Transport migration of the microVMs.
- Any manual healing of a leg.
