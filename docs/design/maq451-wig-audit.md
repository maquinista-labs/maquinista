# MAQ-451 — maquinista-ui WIG + ADR-0028 audit (UI-1 receipts)

- **Status:** Audit complete. Gates UI-2 / UI-3 / UI-4. No `src/**` changes in this card. UI-4 has since landed the durable checklist at [`docs/design/wig-checklist.md`](./wig-checklist.md); the W-17/W-18 rows below remain the pre-UI-4 receipts.
- **Date:** 2026-12-22
- **Surface:** `maquinista-ui` at `07cffc3` (branch `maq451`).
- **Inputs:** ADR-0028 (UI idea list + the load-bearing assumption), `docs/design/dashboard-ui-v2.md`, the `maquinista-ui` source tree, PWA assets, and the existing Vitest/Playwright suites.
- **Method:** Static read of routes, components, primitives, and PWA files. No running fixture or browser capture was used in this pass; contrast and exact pixel overflow therefore remain **not verified** where noted. The KPI clipping mechanism is diagnosed from layout classes, not from the 2026-12-21 screenshot itself.

## 1. Checklist source

The house WIG checklist is referenced by ADR-0028 (`ADRs/0028-brisar-ui-ideas-snapshot.md:8,28,32`) but **is not committed in this repo** — a tree-wide search finds only those ADR references. This audit uses the canonical WIG categories (Interactions, Forms, Animation, Layout, Content, Performance, Design, Accessibility) as the operational checklist, and records that missing artifact as a UI-4 gap. A “pass” below means the code has evidence for the item; it does not mean a browser/contrast audit was run.

## 2. Load-bearing assumption — VERDICT: FALSIFIED

Assumption: *brisar's mobile shell patterns (bottom nav, screen-per-route) transfer to this monitoring dashboard without destroying information density; a 7-card session list + 6-metric strip is denser than brisar's consumer console.*

Receipts:

- The bottom nav already exists, with four 52 px targets, safe-area padding, and `aria-current` (`maquinista-ui/src/components/dash/bottom-nav.tsx:22-76`).
- The screen-per-route shell already exists: one header, one scrollable `main`, one bottom nav (`maquinista-ui/src/app/(dash)/layout.tsx:16-26`).
- But `/agents` stacks **six KPI tiles + the whole agent list + sandbox + UI health** on that one screen (`maquinista-ui/src/app/(dash)/agents/page.tsx:50-56`; `maquinista-ui/src/components/dash/kpi-strip.tsx:62-77`).
- Agent detail adds a four-tab surface plus a sticky composer (`maquinista-ui/src/components/dash/agent-detail-tabs.tsx:41-73`; `maquinista-ui/src/app/(dash)/agents/[id]/page.tsx:91-95`).
- Jobs keeps a three-column execution table even behind disclosure (`maquinista-ui/src/components/dash/jobs-page-client.tsx:230-276`).

Conclusion: brisar's **nav mechanics** already survive here (bottom nav + route-per-screen), but its **frozen shell shape does not transfer to the session/metric level**. Extending it to a session-sheet or a screen-per-session model would add navigation cost and hide the at-a-glance monitoring density the dashboard exists for. **UI-2 therefore takes the fallback: keep the existing four-tab nav and screen-per-route shell, and make the stats strip a scrollable rail. Do not add a bottom-nav/session-sheet extension for sessions or metrics.**

## 3. Gap list — WIG

Verdicts name the card that owns the fix. “Skip” is a decision, not an omission.

| ID | Checklist item / gap | Receipts (`file:line`) | Why it matters | Verdict |
|---|---|---|---|---|
| W-01 | **Zoom is disabled; mobile inputs are 14 px.** `maximumScale: 1` blocks pinch-zoom. When zoom is re-enabled, `text-sm` inputs will trigger iOS focus-zoom. | `src/app/layout.tsx:40-44`; `src/components/dash/composer.tsx:96`; `src/components/dash/global-inbox-list.tsx:109`; `src/components/dash/login-form.tsx:65,78`; `src/components/dash/rename-agent.tsx:111`; `src/components/dash/job-form-modal.tsx:144,155,204` | Fails WCAG 2.2 resize-text guidance and penalises low-vision operators. | **Adopt — UI-2:** remove the scale cap; make mobile form controls ≥16 px. |
| W-02 | **KPI strip does not survive 390 px.** Six tiles are forced into `grid-cols-3`, with `text-lg` values and no `min-w-0`/truncation. Long values or labels clip inside a tile (the shared `Card` is `overflow-hidden`); the 3×2 block also pushes the 7-card session list below the first screen. | `src/components/dash/kpi-strip.tsx:62-77`; `src/app/(dash)/agents/page.tsx:52`; `src/components/ui/card.tsx:15` | Directly produces the clipped “Month proj.”/stats-strip failure named in ADR-0028. | **Adopt — UI-2:** horizontal scroll rail below `sm`, with `min-w-0`, truncation and tabular numbers. Keep the existing bottom nav; no session sheet. |
| W-03 | **Many row/action targets are below the house 44 px target.** Base sizes are `h-6`/`h-7`/`h-8`/`size-8`; job-run/delete are `h-6`, inbox Reply is `h-6`, and the execution-history toggle has no minimum height. WCAG 2.2 AA's 24 px minimum is mostly met, but the brisar/ADR-0028 44 px objective is not. | `src/components/ui/button.tsx:23-35`; `src/components/dash/jobs-page-client.tsx:185-213,231-243`; `src/components/dash/global-inbox-list.tsx:89-97`; `src/components/dash/agent-actions.tsx:60-66`; `src/components/dash/workspaces-card.tsx:160-177`; `src/components/dash/theme-toggle.tsx:42` | Miss-taps on the phone operator path, especially on destructive job controls. | **Adopt — UI-2:** raise hit areas to ≥44 px (visual glyph may stay small through padding / pseudo-element). |
| W-04 | **Keyboard focus is invisible on agent cards.** The link removes its outline (`focus-visible:outline-none`); the focus ring lives on the inner `Card`, which is not the focused element. | `src/components/dash/agent-card.tsx:59-66` | Keyboard users cannot see which session they are about to open. | **Adopt — UI-2:** put the focus ring on the link or use `focus-visible` styling on the link itself. |
| W-05 | **Status is conveyed by colour alone.** The status dot is `aria-hidden`; green/amber/red/gray is not exposed as text. | `src/components/dash/agent-card.tsx:18-44,68-75` | Colour-vision and screen-reader users cannot distinguish stale, stopped, or stop-requested sessions. | **Adopt — UI-2:** add a visible/sr-only status label driven by the existing `agentStatusDot` result. |
| W-06 | **Animations ignore `prefers-reduced-motion`.** Framer Motion spring/fade/scale and repeating pulse animations run unconditionally; no reduced-motion media query or `useReducedMotion` guard exists. | `src/components/dash/conversation-view.tsx:225-232,246-253,270-277,310-318,326-346`; `src/components/dash/live-tool-call-banner.tsx:27-45,57-78`; `src/app/globals.css:1-130` | WIG/animation and WCAG motion sensitivity gap; unnecessary motion on a monitoring surface. | **Adopt — UI-2:** honour reduced motion by dropping transforms/repeats (keep state changes). |
| W-07 | **Conversation auto-scroll hijacks the scroll position.** Every data/live-event change forces the outer `main` to the bottom. | `src/components/dash/conversation-view.tsx:140-155` | An operator reading history is yanked to the newest row; breaks the “one scroll surface” pattern. | **Adopt — UI-2:** pin-to-bottom only when the user is already at the bottom; otherwise preserve position/show a “new messages” affordance. |
| W-08 | **Several inputs have no persistent label/accessible name.** The composer, inbox reply box, and new-workspace fields rely on placeholders. | `src/components/dash/composer.tsx:93-113`; `src/components/dash/global-inbox-list.tsx:105-125`; `src/components/dash/workspaces-card.tsx:241-254` | Placeholder text disappears on input and is not a reliable label; fails WIG forms/accessibility. | **Adopt — UI-2:** add labels or `aria-label`; keep placeholders as hints only. |
| W-09 | **Validation errors are not programmatically associated.** Rename/spawn/login errors are visual text only; inputs lack `aria-invalid`/`aria-describedby`. | `src/components/dash/rename-agent.tsx:103-129`; `src/components/dash/spawn-agent.tsx:235-254`; `src/components/dash/login-form.tsx:52-59` | Screen-reader users do not hear why submit failed. | **Adopt — UI-2:** wire `aria-invalid`, `aria-describedby`, and focus the first invalid field. |
| W-10 | **Input semantics are incomplete on operator forms.** Handles, cron expressions, and paths lack `autoComplete`/`autoCapitalize`/`spellCheck`/`inputMode`; the composer has no `enterKeyHint`. | `src/components/dash/spawn-agent.tsx:211-218`; `src/components/dash/rename-agent.tsx:105-112`; `src/components/dash/job-form-modal.tsx:138-156,229-237`; `src/components/dash/composer.tsx:93-113` | WIG forms: mobile keyboards and password managers get worse defaults than necessary. | **Adopt — UI-2:** mechanical attribute pass while inputs are already being touched for W-01. |
| W-11 | **Native `confirm()` is used for destructive job deletion.** | `src/components/dash/jobs-page-client.tsx:57-58` | Inconsistent with the house Sheet confirmation used by agent actions; blocks and is not styleable. | **Skip for UI-2:** native confirm remains accessible and this is a secondary scheduler console; replace with the Sheet pattern when job actions move into the v2 run surface (`docs/design/dashboard-ui-v2.md`). |
| W-12 | **Execution-history table can overflow on mobile.** The three-column table sits in an unconstrained `w-full`; dates are long and there is no stacked/scroll wrapper, so the enclosing `overflow-hidden` Card clips it. The disclosure itself is good. | `src/components/dash/jobs-page-client.tsx:230-243,256-276`; `src/components/ui/card.tsx:15` | Horizontal overflow/clipped history at 390 px; WIG responsive-table gap. | **Adopt — UI-2:** stack rows at mobile width or wrap the table in an explicit overflow container. |
| W-13 | **No skip link / bypass block.** The header and four-tab nav precede content on every dashboard route. | `src/app/(dash)/layout.tsx:16-26`; `src/components/dash/header.tsx:7-17`; `src/components/dash/bottom-nav.tsx:38-76` | Keyboard users must tab through chrome on every route. | **Adopt — UI-2:** add a visually-hidden-until-focused “Skip to content” link targeting `dash-main`. |
| W-14 | **No owned token artifact; values are shadcn defaults plus scattered hard-coded palettes.** `@theme inline` only maps shadcn variables; status/KPI colours are literals in components. | `src/app/globals.css:7-49,51-118`; `src/components/dash/kpi-strip.tsx:100-105`; `src/components/dash/backend-badge.tsx:29-41`; `src/components/dash/agent-card.tsx:37-43`; `src/components/dash/sandbox-card.tsx:168-172` | ADR-0028 idea 3 is not implemented; token changes require hunting literals, and dark/light can drift. | **Adopt — UI-3:** add `maquinista-ui` token file + `DESIGN.md`; migrate literals to semantic tokens. |
| W-15 | **Light is still the default, not dark-first.** `:root` is a light palette; `.dark` is an override; `defaultTheme="system"`. | `src/app/globals.css:51-118`; `src/app/layout.tsx:63-67`; `src/app/manifest.ts:20-21` | Contradicts ADR-0028 idea 3 (“dark-first, density-tolerant”) and makes the PWA splash darker than the default app. | **Adopt — UI-3:** make dark the owned default while keeping system/light available; align manifest/theme colours. |
| W-16 | **No `color-scheme`; theme colour metadata can disagree with the active theme.** The manifest is hard-coded `#0a0a0a` while a light theme can be active. | `src/app/globals.css:1-130`; `src/app/layout.tsx:45-48`; `src/app/manifest.ts:19-21` | Native controls, scrollbars, and PWA chrome can flash/mismatch the app theme. | **Adopt — UI-3:** declare `color-scheme` per theme and derive theme colours from tokens. |
| W-17 | **The WIG gate is not durable.** The checklist is absent from the repo and the PR template contains only `## What?` / `## Why?`; nothing tells a reviewer to run a UI-guidelines pass for `maquinista-ui` changes. | `ADRs/0028-brisar-ui-ideas-snapshot.md:8,28,32-35`; `.github/pull_request_template.md:1-6`; tree-wide search for WIG/guideline files | UI-4's whole purpose; without it these gaps regress silently. | **Adopt — UI-4:** commit or link the house checklist, add the `maquinista-ui` review line to the PR template/review pass. |
| W-18 | **Contrast and zoom at 390 px are not proven.** The audit is static; `text-muted-foreground` on card/background and the status palette were not measured. | `src/app/globals.css:51-118`; `src/components/dash/agent-card.tsx:37-43`; `src/components/dash/backend-badge.tsx:29-41` | Cannot claim a WIG pass without measurement. | **Not a code gap yet — UI-4:** make contrast + 390 px clipping checks part of the durable WIG pass; measure before claiming green. |

## 4. ADR-0028 idea-list audit

| ADR idea | Current state | Receipts | Verdict |
|---|---|---|---|
| 1. PWA installable shell (MAQ-446) | Implemented: manifest, icons, iOS metas, no-op `sw.js`, registration, and auth middleware exclusions. The service worker deliberately has no fetch handler, so the SSE stream is untouched. | `src/app/manifest.ts:10-38`; `src/app/layout.tsx:19-49`; `src/components/pwa-register.tsx:8-12`; `public/sw.js:1-15`; `src/middleware.ts:17-21` | **Skip — already correct.** Keep the cache-less boundary; no offline leg in this chain. |
| 2a. Bottom navigation | Already present with four destinations, 52 px targets, safe-area padding, active route detection, and `aria-current`. | `src/components/dash/bottom-nav.tsx:22-76`; `src/app/(dash)/layout.tsx:25` | **Skip adding anything new.** The nav survives; see the assumption verdict. |
| 2b. Screen-per-route / session sheet | Route-per-screen already exists, but `/agents` stacks four blocks and detail uses tabs + composer. A session-sheet/per-session extension would reduce monitoring density. | `src/app/(dash)/layout.tsx:16-26`; `src/app/(dash)/agents/page.tsx:50-56`; `src/components/dash/agent-detail-tabs.tsx:41-73`; `src/app/(dash)/agents/[id]/page.tsx:91-95` | **Reject extension.** UI-2 takes scrollable-rail only; no bottom-nav/session-sheet restructuring. |
| 2c. WCAG 2.2 touch targets | Existing nav meets the 44 px house target; many row actions do not. | `bottom-nav.tsx:55`; `button.tsx:23-35`; `jobs-page-client.tsx:185-213`; `global-inbox-list.tsx:89-97` | **Adopt — UI-2** (W-03). |
| 2d. Progressive disclosure | Jobs history is already behind a toggle; tabs are progressive. The table itself remains mobile-hostile. | `jobs-page-client.tsx:230-276`; `agent-detail-tabs.tsx:41-73` | **Partially pass.** Keep disclosure; fix W-12. |
| 3. Tokens as a named artifact | No `DESIGN.md`; no owned Tailwind 4 token file beyond shadcn mapping; light-first; literals scattered across components. | `globals.css:7-49,51-118`; `kpi-strip.tsx:100-105`; `backend-badge.tsx:29-41`; `agent-card.tsx:37-43` | **Adopt — UI-3** (W-14/15/16). Values must be chosen for the ops context, not copied from Aurora. |
| 4. WIG review pass | No in-repo checklist; PR template has no UI gate. | ADR-0028 references; `.github/pull_request_template.md:1-6` | **Adopt — UI-4** (W-17). |

## 5. WIG items that already pass (receipts)

These are not gaps; they are recorded so UI-2 does not regress them.

- **Semantic shell:** `<header>`, `<nav aria-label="Primary">`, and one `<main data-testid="dash-main">` (`header.tsx:9`; `bottom-nav.tsx:39-44`; `(dash)/layout.tsx:19-24`).
- **Current-page semantics:** `aria-current="page"` on the active tab (`bottom-nav.tsx:53`).
- **Safe areas:** header top, bottom nav bottom, composer bottom (`header.tsx:12`; `bottom-nav.tsx:43`; `composer.tsx:64`).
- **External-link safety:** ticket links use `target="_blank"` + `rel="noreferrer noopener"` (`operator-page-client.tsx:94-100,120-125`).
- **Artifact isolation:** sandboxed iframe without `allow-same-origin` (`artifact-panel.tsx:135-142`).
- **Loading/empty/error states exist** for agents, inbox, operator, conversation, artifacts, and jobs (`agents-list-client.tsx:25-32`; `global-inbox-list.tsx:174-182`; `operator-page-client.tsx:62-70`; `conversation-view.tsx:157-188`; `artifact-panel.tsx:41-72`; `jobs-page-client.tsx:78-110`).
- **Disabled states are real `disabled` attributes**, not colour-only (`composer.tsx:117`; `spawn-agent.tsx:312`; `job-form-modal.tsx:245`).
- **Login credentials have correct autocomplete/types** (`login-form.tsx:62-83`).
- **PWA boundary:** no fetch handler in `sw.js`; SSE remains a direct network stream (`public/sw.js:1-15`).

## 6. Handoff acceptance criteria

### UI-2 (mobile layout + WCAG)

At 390 px, and with the existing four-tab nav retained:

1. The six KPI tiles live in one horizontal scroll rail; page-level horizontal scroll is zero; labels/values do not clip (W-02).
2. No session-sheet or per-session bottom-nav extension is introduced (assumption verdict).
3. Every interactive row/action has a ≥44 px hit area, or a documented WCAG 2.2 AA 24 px exception (W-03).
4. Zoom is allowed; mobile form controls are ≥16 px (W-01).
5. Agent-card focus is visible; status has a text/sr-only equivalent (W-04/W-05).
6. Reduced motion is honoured; conversation scroll is not hijacked (W-06/W-07).
7. Inputs have labels/associated errors; jobs history does not overflow (W-08/W-09/W-12).
8. A skip link reaches `dash-main` (W-13).

### UI-3 (tokens)

1. `maquinista-ui` has an owned Tailwind 4 `@theme` token file and a `DESIGN.md` describing colours/typography/layout/elevation/shapes for the ops context.
2. Dark-first defaults, with system/light still available; `color-scheme` set per theme.
3. Component literals from W-14 move to semantic tokens; manifest/theme colours derive from the same source.

### UI-4 (durable WIG gate)

1. The house WIG checklist is committed or linked from the repo.
2. The PR template/review convention names the `maquinista-ui` WIG pass and requires the 390 px + contrast checks (W-18).

## 7. Out of scope / explicitly not proposed

- Offline/PWA fetch handler, caching, push, or background sync (needs its own ADR per ADR-0028).
- Full v2 route re-ranking, transcript-as-home, or moving jobs/operator into the run surface (`docs/design/dashboard-ui-v2.md` is a proposal, not this card).
- Aurora brand/palette adoption from brisar.
- Voice input, i18n, or a shared UI package across brisar/maquinista.
