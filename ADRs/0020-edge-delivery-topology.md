# ADR-0020: Edge & Delivery Topology — Public HTTPS via Cloudflare Tunnel, Fixed k8s UI Tier, Movable Engine Tier

- **Status:** Proposed (2026-12-06, owner directive — target architecture deck approved in chat)
- **Date:** 2026-12-06
- **Deciders:** repo owner
- **Scope:** the network path browser → `maquinista-ui` → `maquinista-router` → gateway → engine; tunnel mechanics (named vs quick); hostnames/TLS; the auth chain at both edges; tier placement rules. NOT slice layout (ADR-0019) and not the auth UX itself (password-first is inherited; Telegram-widget SSO is deck Fase 2, own ticket when scheduled).
- **Depends on:** ADR-0019 (companion; defines the slices this topology wires together), ADR-0015 (gateway `mqn_` token contract — the router's upstream credential), ADR-0009 (B2C product direction — the reason the UI must be publicly reachable without a tailnet)
- **Executes:** [target architecture deck](../plans/reference/target-architecture-deck.html) — Fase 0, and the topology halves of Fases 1–2

## Context

Today's exposure is ephemeral: the Telegram `/dashboard` command spawns a
Cloudflare **Quick Tunnel** (trycloudflare.com, ~15-minute TTL, random URL) to
the Go supervisor's loopback listener (`127.0.0.1:8900`), and operators reach
the box otherwise via tailnet. That is fine for a peek and useless as a
product surface: the URL rots, auth is the only gate, and every restart
re-randomizes. The house already runs the mature pattern on brisar: an
outbound **cloudflared named tunnel** + stable public hostname + ingress, no
inbound ports. brisakube (k3s) exists as the cluster tier and today hosts no
maquinista component.

The deck fixes two placement invariants: the **UI tier is fixed** on
brisakube, and **the engine tier is movable** — orchestrator + gateway +
Postgres stay together (Postgres is the system of record and must not split
from the gateway) and can move between hosts without the public URL changing.

## Options Considered

| Option | Public URL stability | Inbound ports | Tier mobility | Effort |
|---|---|---|---|---|
| **A. Named cloudflared tunnel, k8s UI tier, movable engine (chosen)** | stable (hostname + DNS, no TTL) | zero (outbound only) | engine moves freely, tunnel re-homes | ~1 d (Fase 0) + counted in ADR-0019 |
| B. Quick tunnel kept as the product path | random URL per start, ~15 min TTL | zero | free | 0 d (status quo) |
| C. Tailnet-only access | stable | zero | free | 0 d |
| D. Inbound 443 + cert-manager on the engine box | stable | **opens ports on a home NUC** | free | ~2 d |

## Decision

**Option A**, in three steps matching the deck's phases:

### D1 — Exposure mechanics (Fase 0, MAQ-84)

Replace the quick tunnel with a managed **cloudflared named tunnel** on the
engine box, durably supervised, outbound-only. Fixed hostname first via the
sslip.io wildcard (`maquinista.<box-ip>.sslip.io`), flipped to
`maquinista.brisadigital.com` in M6 (MAQ-91, dns-ops zone + Cloudflare origin
cert). `auth_mode=password` (HTTP Basic) enforced from day one — the URL is
born public. **Zero inbound firewall rules, ever** on this path.

Rejected sub-option: keeping the quick tunnel (B) — a product URL that rots
in 15 minutes is not an edge.

### D2 — Tier placement

- **UI tier (fixed):** `maquinista-ui` (Deployment) + `maquinista-router`
  (Service) run on **brisakube**, behind the k8s ingress (traefik), TLS via
  Cloudflare (origin cert / sslip.io interim). The cluster is the stable half
  of the topology; UI and router deploy independently of engine releases.
- **Engine tier (movable):** orchestrator + gateway + Postgres stay colocated
  on the engine host (barceloneta, systemd) and move TOGETHER. Moving the
  engine = point cloudflared at the new host (or re-home the tunnel
  credential), router's upstream URL unchanged (hostname, not IP), public URL
  identical. The mobility drill (MAQ-90) proves this: systemd restart with
  live firecracker VMs, then a cold move to a second host.
- The router holds **no DB credential** and no business logic — it is a thin
  edge (operator session, rate limit, SSE passthrough), mirroring the
  gateway's transport-only law. Rejected: running the router inside the
  engine binary — that couples UI-tier deploys to engine deploys and kills
  the mobility invariant the deck demands.

Rejected placements: C (tailnet-only) — the B2C path (ADR-0009) requires the
dashboard to work for users outside the tailnet; tailnet stays for operator
ssh/admin, not for the product UI. D (open inbound port on the box) — a
port surface on a home NUC we refuse to maintain; cloudflared gives the same
reachability with zero listener.

### D3 — Auth chain (two edges, both audited)

1. **Browser → router:** operator session. Password/HTTP Basic first
   (carried over from today's `auth_mode=password`); Telegram-widget SSO is
   the deck Fase 2 target and gets its own ticket when scheduled.
2. **Router → gateway:** machine-to-machine — the router's own `mqn_` token
   with `dashboard:read` / `dashboard:act` scopes (minted in MAQ-87), per the
   ADR-0015 token contract. Scopes re-read per request; the router never
   holds user credentials upstream.
3. **Audit:** both edges log — `gateway_audit` (existing, message-text-free)
   on the engine side; router access log on the cluster side.

Rejected sub-option: Cloudflare Access in front of everything — adds a paid
IdP dependency before the auth story settles. Revisit trigger below; it
remains the natural replacement if/when password auth feels thin.

### Task mapping (MAQ cards minted 2026-12-06)

- Fase 0 tunnel — **MAQ-84** (gates everything)
- Fase 1 router + UI on brisakube — **MAQ-86**, **MAQ-88**
- Fase 2 zero-cred UI + decommission — **MAQ-87**, **MAQ-89**
- Mobility drill — **MAQ-90**
- Domain cutover + docs sync + ADR promotion — **MAQ-91**

## Effort Estimate

| Task | Effort |
|---|---|
| Fase 0 named tunnel + runbook (MAQ-84) | 0.5 d |
| Topology-specific work inside M1–M6 (ingress, cert, drill, cutover) | 0.5 d |
| **Total (topology-only; slice work counted in ADR-0019)** | **~1 d** |

**Load-bearing assumption:** SSE streams survive the tunnel + router path
with acceptable latency for dashboard real-time updates (the two existing
update patterns in arch/dashboard.md — persistent outbox-backed and ephemeral
`pg_notify` — both ride SSE through the router in the target state). Quick
tunnels already stream the dashboard live today, which de-risks this; MAQ-86
gates on an SSE-through-tunnel proof before the UI lands.

## Revisit Triggers

1. SSE latency through tunnel+router degrades → colocate the router with the
   engine tier (the ui slice does not move — only its backend endpoint does).
2. Cloudflare tunnels pricing/policy changes materially → re-price the
   self-hosted edge (option D) before switching anything.
3. Password auth feels thin for the B2C surface → Telegram-widget SSO
   (deck Fase 2) or Cloudflare Access; either is an additive edge change.

## References

- Target architecture deck — `plans/reference/target-architecture-deck.html` (owner-approved 2026-12-06)
- [arch/dashboard.md](../arch/dashboard.md) — "Tunnel" section: quick-tunnel status quo (read 2026-12-06)
- [arch/gateway.md](../arch/gateway.md) — `mqn_` tokens, scopes, `gateway_audit` (read 2026-12-06)
- ADR-0015 — gateway contract (Accepted 02/12/2026)
- ADR-0019 — companion slice-layout ADR
- brisar deployment pattern — cloudflared named tunnel + public hostname (house precedent, per owner in chat 2026-12-06)
