# ADR-0028: Brisar UI ideas port — snapshot adoptions, never a canonical tracking dependency

- Status: Accepted (2026-12-21)
- Date: 2026-12-21
- Deciders: repo owner
- Scope: **In** — the enumerated idea list below, each adopted as a ONE-TIME snapshot, re-decided (not auto-synced) whenever brisar changes. **Not in scope** — treating brisar as a canonical UI reference to follow, a shared UI package or runtime dependency between the repos, cloning the Aurora brand palette/identity into an ops dashboard, and any offline/PWA service-worker fetch handler (needs its own ADR if an offline leg is ever designed — SSE surface).
- Depends on: ADR-0019 (maquinista-ui owns the dashboard surface), ADR-0020 (edge delivery topology), MAQ-446 (PWA slice, already executed — commit 67a311c)
- Related: `docs/design/dashboard-ui-v2.md` (comparison matrix already evaluates brisar as one input), house Web Interface Guidelines (WIG) checklist — [`docs/design/wig-checklist.md`](../docs/design/wig-checklist.md)

## Context

The dashboard is a phone-first surface for the owner (single-user live-ops: watch sessions, push intervention). MAQ-446 proved the working pattern: copy a brisar *recipe* (PWA installable shell: manifest + no-op `sw.js` + iOS metas), adapt it to this stack (React 19 + Tailwind 4, Next.js app), land it in one slice. Owner steer (2026-12-21): brisar is still evolving and the two products may legitimately diverge — so the policy must adopt **ideas**, not brisar as a reference standard. Evidence: mobile screenshot 2026-12-21 shows the stats strip clipping (MONTH PROJECTION card cut off at 390px) on the current surface.

## Options Considered

| Option | Verdict | Effort | Why |
|---|---|---|---|
| A. Adopt brisar as canonical UI reference (follow-and-sync) | **REJECTED** | — | Brisar still evolving; couples two roadmaps; consumer-product look vs ops-tool needs; every brisar change becomes a pending debt here |
| B. Extract a shared UI package consumed by both repos | **REJECTED** | XL | Cross-org coupling (brisar vs maquinista-labs), versioning tax, single consumer here — the package only pays off with a second dashboard-class product |
| C. **Snapshot port of an enumerated idea list; each adopted on its own merit, adapted to maquinista-ui's stack, owned here after landing** | **CHOSEN** | S per idea | Reuses proven patterns (MAQ-446 precedent) without a sync obligation; each idea stands alone as an ADR-cited decision this repo owns |
| D. Fully independent UI evolution, no idea imports | **REJECTED** | — | Re-argues every task from zero; ignores patterns already proven in a sibling product |

## Decision — the idea list (receipts)

1. **PWA installable shell — DONE (MAQ-446, commit 67a311c).** Recipe mirrored from the brisar web pattern (`frontend/public/manifest.webmanifest` + no-op `sw.js` + iOS metas). Boundary kept: the service worker stays a no-op cache-less passthrough until an offline leg gets its own ADR.
2. **Mobile-first shell patterns** (brisar ADR-0018 mobile-first console shell — bottom navigation, screen-per-route; ADR-0023 mobile parity — WCAG 2.2 touch-target sizes, progressive disclosure). Idea for maquinista: the phone session is a live-ops cockpit; evaluate a bottom-nav / session-sheet pattern against the current clipping stats strip. The *pattern* (touch targets, disclosure, route-per-screen) ports; brisar's frozen shell shape does NOT bind us.
3. **Design tokens as a named artifact** (brisar `DESIGN.md` §Colors/Typography/Layout/Elevation/Shapes/Components @ f81ff17d; ADR-0013 plain-CSS token base). Idea for maquinista: maquinista-ui gets its OWN token file + DESIGN.md (Tailwind 4 `@theme`), with values chosen for the ops context — dark-first, density-tolerant. NOT a copy of Aurora values.
4. **UI guidelines gate** — the surface must pass the house WIG checklist ("Mr. UI is not following the guidelines", 2026-12-21). Idea adopted as a review pass, not as a brisar-derived spec.

ID'd task checklist (minted as MAQ cards AFTER this ADR merges — owner pre-approved queuing on merge, 2026-12-21):

- **UI-1** Audit maquinista-ui against the WIG checklist + this idea list → gap list with `file:line` receipts and per-gap adopt/skip verdicts (S)
- **UI-2** Mobile layout: stats strip → decision (scrollable rail vs bottom-nav/session sheet) + fix clipped cards; WCAG 2.2 touch targets on interactive rows/buttons (M, depends UI-1)
- **UI-3** Tokens: Tailwind 4 `@theme` token file + DESIGN.md artifact for maquinista-ui, dark-first values for the ops context (M, depends UI-1)
- **UI-4** Make the WIG pass durable: checklist reference in PR template / review pass for maquinista-ui changes (S, depends UI-1)

## Effort Estimate

| Task | Effort | Notes |
|---|---|---|
| UI-1 | S | Audit only, receipts file |
| UI-2 | M | One layout rework + regression pass at 390px |
| UI-3 | M | Token file + DESIGN.md + mechanical class migration |
| UI-4 | S | PR template line + review convention |

Total ≈ one week elapsed across independent slices; UI-2/UI-3/UI-4 can run in parallel worktrees after UI-1 lands.

Load-bearing assumption to falsify FIRST (by UI-1's receipts): brisar's mobile shell patterns (bottom nav, screen-per-route) transfer to a monitoring dashboard without destroying information density — a 7-card session list + 6 metric strip is denser than brisar's screen-per-route consumer console. If the audit says no, UI-2 falls back to the scrollable-rail option only.

## Revisit Triggers

- Brisar ships a redesign or extracts a design-system package → re-open this ADR and re-pick ideas by explicit decision; never auto-sync.
- A second ops dashboard-class product appears → revisit Option B (shared package) with two consumers to amortize it.
- Idea 1 changes shape (service worker fetch handler, offline cache, push) → new ADR for that leg; this one stays closed.

## References

- `~/code/brisar/DESIGN.md` @ f81ff17d (read 2026-12-21) — token spec sections, lines 122–244
- brisar ADR-0013 "Brisar Aurora design system" (read 2026-12-21, Accepted 2026-09-08)
- brisar ADR-0023 "Mobile UI improvements and console feature parity" (read 2026-12-21, Accepted 2026-09-11); brisar ADR-0018 mobile-first console shell (read 2026-12-21, frozen shell)
- `docs/design/dashboard-ui-v2.md` (read 2026-12-21) — §2 comparison matrix
- MAQ-446 "Dashboard PWA: installable mobile app (brisar recipe)", commit 67a311c on origin/main (2026-12-21)
