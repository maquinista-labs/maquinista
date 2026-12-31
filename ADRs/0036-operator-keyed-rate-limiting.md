# ADR-0036: Operator-keyed, split read/mutation rate limiting at the router

- **Status:** Accepted (2026-12-30, MAQ-520)
- **Date:** 2026-12-30
- **Deciders:** repo owner
- **Scope:** `maquinista-router` request admission only. Not ingress-level
  limiting, auth, or a shared/Redis limiter store.
- **Depends on:** ADR-0019 (router slice), ADR-0020 (edge topology)

## Context

The router's in-memory sliding-window limiter keyed every `/api/*` request by
the resolved client IP. In the house topology the direct peer is always a pod
inside `ROUTER_TRUSTED_PROXIES`, and the UI's server-side relay did not carry
the browser's `X-Forwarded-For`. The key therefore degenerated to a UI or
ingress pod IP shared by every operator. The dashboard's own polling (a 3 s
conversation refetch plus 5 s inbox/general refetches and RSC prefetch bursts)
exhausted the single 600/min bucket, so unrelated composer POSTs failed with
`too many requests`. The rejection path returned before logging, making the
failure invisible in router logs.

## Decision

1. **Key authenticated API requests by the verified session operator**, not by
   IP. The router already resolves the username from its signed session before
   proxying. Unauthenticated API traffic and public `/hosted/*` keep an IP
   fallback; login keeps its own per-IP budget.
2. **Split the budget by request class.** `GET`/`HEAD`/`OPTIONS` use the read
   budget (`ROUTER_RATE_LIMIT_PER_MIN`, default 600 per operator);
   `POST`/`PUT`/`PATCH`/`DELETE` use a separate mutation budget
   (`ROUTER_MUTATION_RATE_LIMIT_PER_MIN`, default 120 per operator). A polling
   storm can exhaust only its own window.
3. **Preserve the forwarding chain in the UI relay** so the IP fallback still
   resolves a real client. This keeps auth/audit lines honest even for paths
   that legitimately use the IP key.
4. **Make rejection visible:** one log line per rejection carries the rate
   key, limit/window, and cumulative rejection count; `/readyz` exposes the
   per-budget counters.
5. **Make SSE primary for conversation views**, polling only while the stream
   is not open. This removes the 3 s read driver rather than relying on the
   limiter to absorb it.

The limiter remains in-memory and per replica. A shared budget is explicitly
out of scope; if the router ever scales past one replica that belongs in a
shared store or upstream ingress.

## Consequences

- Two operators sharing a pod IP no longer share a budget; one operator's
  polling cannot 429 another operator's composer.
- Operators are identified after session verification, so unauthenticated
  requests never charge an operator's budget.
- In-memory counters reset on restart and are per replica, consistent with the
  existing single-replica, `Recreate` deployment invariant.
- Rate-limit knobs are now class-specific; the old emergency
  `ROUTER_RATE_LIMIT_PER_MIN=3000` raises only the read budget and is no longer
  a substitute for the split.
- The router does not trust client-supplied identity headers; keying follows
  the signed session, so a client cannot choose another operator's bucket.
