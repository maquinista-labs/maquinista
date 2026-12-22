# ADR-0029: Fleet pulse replaces cost KPIs — the agents list becomes a server-paged, filtered, searchable operator surface

- Status: Proposed
- Date: 2026-12-22
- Deciders: repo owner (steer given 2026-12-22 on mobile screenshots of the live surface)
- Scope: **In** — the top KPI band content on `/agents` (retire tokens/price, replace with work-state counts), gateway pagination/filters/search for the agents list, readable session identity, honest status taxonomy, chat-tab prompt rendering. **Not in scope** — mobile strip *layout* (rail vs bottom-nav, owned by MAQ-452), the WIG audit and design tokens (MAQ-451/453/454), the chat-first console shell restructure itself (`docs/design/dashboard-ui-v2.md` Option C decision, §6 questions still open), any new billing/cost product, auth.
- Depends on: ADR-0009 Rev 6 (product thesis — operator watches work, not cost), ADR-0019 (maquinista-ui owns the dashboard), ADR-0025 (worker names / durable `(task, role)` aliases — Proposed, identity leans on it when it lands)
- Related: ADR-0017 (operator queue — the "needs human" tile deep-links there), ADR-0028 (PWA done via MAQ-446; snapshot policy), `docs/design/dashboard-ui-v2.md` §1.1 (KPI strip demotion) and §6 (open owner decisions), MAQ-451..454 (UI audit / mobile layout / tokens / WIG pass — complementary, already filed)

## Context

The `/agents` top band still answers the grok-bot-era question: **"what did compute cost today?"** — Tokens In/Out, Today $, Month Projection $ plus a per-model cost donut (`src/components/dash/kpi-strip.tsx`). Under ADR-0009 Rev 6 nothing in the product bills or reasons about per-token cost; the owner steered on 2026-12-22: *"we had token count and price and that is not relevant anymore"*. Meanwhile the numbers that DO matter to a live-ops operator are nowhere on the surface: what's running, what's parked on the human gate, what's queued to merge.

The list under it is worse mechanically: `dashListAgents` (`internal/gateway/dashboard_agents.go:100`) selects **every non-archived agent** (1,857 rows on the live fleet) plus a last-message subquery scanning the **entire `agent_outbox`**, and `agents-list-client.tsx` re-fetches and re-renders the full set on every SSE event. No pagination, no filters, no search — scrolling to a week-old reviewer round by hand. Cursor pagination already exists in the same file for inbox/outbox (`dashListInbox`, `before` + `LIMIT`), so the pattern is in-house.

Card identity compounds the scan cost: titles are raw handles like `implementer-25512c04-187e-4deb-9a56-b653d372fec6-r9`, and every terminal state renders as an identical gray `stopped`, so finished/failed/frozen are visually indistinguishable. The chat tab dumps the session-opening prompt as a raw escaped-JSON envelope (`\u0026`, `\u003c`) into the transcript.

## Options Considered

| Option | Verdict | Effort | Why |
|---|---|---|---|
| A. Keep cost tiles, collapse them on mobile | **REJECTED** | S | Collapses a dead question instead of answering the live one; owner already ruled the content irrelevant |
| B. Client-side filter/search over the full 1,857-row payload | **REJECTED** | S | Every filter tap re-renders 1.8k nodes on a phone; the full-list payload is already the bottleneck; search over terminated sessions must be server-side to ever scale |
| C. Virtualization library (react-window) over the unbounded list | **DEFERRED** | M | Treats render cost, not payload cost; SSR + capped pages meet the need; complexity tax now, revisit trigger below |
| D. **Server-side keyset pagination + state/role filters + text search; top band becomes fleet-pulse work-state counts** | **CHOSEN** | M | Copies the in-house inbox/outbox cursor pattern; answers the operator's actual questions at the top; bounded payloads end the full-refetch churn |

## Decision

**D1 — The top band is a fleet pulse: work-state counts, not cost.** Retire Tokens In/Out, Today $, Month Projection $ and the cost donut from `/agents`; the gateway stops *surfacing* those aggregates (raw token columns stay in the DB — nothing is deleted). The band becomes ≤5 tiles, each **a button that applies the matching view** (tap = filtered list / deep-link, zero → navigate):

1. **Running** — sessions with a live VM/pane (tap → list filter `running`)
2. **Needs human** — tasks in `pending_approval` + open operator cards (tap → Operator queue, ADR-0017)
3. **In review** — tasks in `review` (tap → task-centric filter)
4. **Merge queue** — tasks in `ready_to_merge` (tap → task-centric filter)
5. **Failed 24h** — kills/error exits + watchdog retirements in the last 24h (tap → list filter `failed,frozen`)

Counts come from **one** endpoint (`/api/fleet` or a slimmed `/api/kpis`) computing agents-by-status and tasks-by-status in a single round; SSE refreshes it with the list. Zero-count tiles render muted, not missing — a clean fleet must read at a glance.

**D2 — The list is server-paged, filtered, searchable.** `GET /api/agents` gains `limit` (default 30, max 100), a keyset cursor on `(last_seen, id)` — stable under inserts, unlike offsets — plus `state=`, `role=` (implementer/reviewer/fixer/merger/other, from the handle prefix now, from ADR-0025 aliases later) and `q=` (ILIKE over handle; task-ref matching upgrades when aliases land). Response carries `next_cursor` and `total` (cheap cached count). The UI reuses the established `src/lib/infinite.ts` IntersectionObserver pattern already running on inbox/outbox: SSR page 1, sentinel + infinite scroll, hard cap ≈600 rendered nodes with a **"showing X of Y — refine filters"** footer. **Default view = last 7 days + any non-stopped state**; terminated sessions are reachable by filter/search, never by scrolling 1,000+ rows. SSE events refetch the *current pages*, not the whole set.

**D3 — Readable identity.** Card headline becomes `Reviewer · MAQ-455 · r7` (role · task · round). Interim source: parse `<role>-<uuid>-r<N>` handles client-side; durable source: ADR-0025 `(task, role)` aliases once merged. The UUID shrinks to an 8-char mono chip (tap = copy full id). Non-pipeline agents keep their given handle.

**D4 — Honest status.** Replace the gray catch-all `stopped` with five states mapped from `agents.status` + sidecar signals: `running` (live), `idle` (live pane, ≥10m quiet), `stopped` (clean exit), `failed` (error exit or kill), `frozen` (watchdog retirement). Distinct colors (green/amber/gray/red/slate) + a one-line legend pinned above the list. The existing `!` warning badge binds to a concrete state and explains itself on tap (mobile: no hover).

**D5 — The chat tab renders the prompt, not the envelope.** The session-opening prompt currently lands as a raw escaped-JSON blob. Render time: detect the envelope, decode, render the prose as markdown inside a collapsed **"System prompt"** disclosure; raw JSON stays reachable behind a "raw" toggle. Conversation turns keep today's timeline treatment.

## Derived cards (filed on Linear as MAQ-456..461, Backlog, no `pipeline` label until this ADR merges)

- **OS-1** (S, gateway): fleet-pulse counts endpoint; retire cost aggregates from the dashboard payload
- **OS-2** (M, gateway): agents list — keyset pagination, `state`/`role` filters, `q` search, `total`
- **OS-3** (M, UI): Fleet Pulse band (tiles as filters/deep-links, muted zero-state) — depends OS-1
- **OS-4** (M, UI): paged infinite list, 7-day default view, cap + refine footer — depends OS-2
- **OS-5** (M, UI): identity + status taxonomy on `agent-card`, legend, warning tooltip
- **OS-6** (S, UI): chat prompt envelope decode + disclosure + raw toggle

Sequencing: OS-1/OS-2 first (they unblock the visible work), OS-3/OS-4 land together as the surface change, OS-5/OS-6 independent. Mobile-strip layout polish rides MAQ-452's verdict, not this ADR.

## Effort Estimate

| Task | Effort | Notes |
|---|---|---|
| OS-1 | S | One aggregate query round, payload trim |
| OS-2 | M | Keyset cursor + filters + search + count (inbox/outbox precedent) |
| OS-3 | M | New band component replacing `kpi-strip.tsx` |
| OS-4 | M | Rework `agents-list-client.tsx` onto `useInfiniteQuery` pattern |
| OS-5 | M | Handle parsing, status mapping, legend, tooltip |
| OS-6 | S | Envelope detection + markdown disclosure |

≈ one week elapsed across parallel worktrees; OS-3+OS-4 should merge in the same window so the surface never shows half a redesign.

## Consequences

- `/api/kpis` shape changes → gateway and UI land together or keep old fields one release (pick: land together, single-user surface).
- Payload per agents view drops from O(all agents + all outbox) to O(page size); SSE refetch cost drops proportionally.
- Operators lose the $ figures on the dashboard by decision — if a billing product ever returns, that's a new ADR, not a revert.
- Search quality over terminated sessions is handle-grade until ADR-0025 aliases merge; the ADR does not block on it.

## Revisit Triggers

- Agent rows >10k → the count query and keyset index get revisited (auto-archive of >30d stopped sessions is the next lever, its own decision).
- Operators routinely scroll past the ≈600-node cap → revisit Option C (virtualization).
- MAQ-452's strip-layout verdict (rail vs sheet) lands → the band's *shape* may change; its *content* (this ADR) does not.
- ADR-0025 merges → OS-5's handle parsing is replaced by alias reads (cheap, expected).

## References

- Owner steer 2026-12-22 (Telegram, mobile screenshots of quinista live surface): tokens/price irrelevant; demanded pagination/infinite scroll + state filters/search
- `docs/design/dashboard-ui-v2.md` (2026-12-16) §1.1 route inventory, §6 open decisions — this ADR answers none of §6; it constrains whatever B/C wins
- `internal/gateway/dashboard_agents.go:100-150` — unbounded list query; `:222-234` inbox cursor pattern to copy
- `maquinista-ui/src/components/dash/kpi-strip.tsx`, `agents-list-client.tsx`, `agent-card.tsx` — the three components this redesigns
- `src/lib/infinite.ts` — in-house infinite-scroll pattern (inbox/outbox)
- ADR-0028 (2026-12-21): PWA done (MAQ-446); MAQ-451..454 own audit/layout/tokens/WIG — complementary surfaces
