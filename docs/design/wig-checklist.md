# Web Interface Guidelines (WIG) checklist — `maquinista-ui`

- **Status:** Binding review checklist. ADR-0028 idea 4 / UI-4.
- **Applies to:** any PR whose diff changes the rendered `maquinista-ui` surface — `maquinista-ui/src/**`, `maquinista-ui/public/**`, design tokens, or `maquinista-ui/DESIGN.md`. Docs-only or non-rendered config changes are exempt.
- **Baseline audit:** [`docs/design/maq451-wig-audit.md`](./maq451-wig-audit.md) (W-01…W-18). Do not regress the items already marked as passing there.
- **Source:** the canonical Web Interface Guidelines categories (Interactions, Forms, Animation, Layout, Content, Performance, Design, Accessibility), adapted to this repo's phone-first ops dashboard. This file is the house artifact; it is not a brisar-derived spec and is never auto-synced from brisar (ADR-0028).

The reviewer convention that makes this checklist binding lives in [`MAQUINISTA.md`](../../MAQUINISTA.md#maquinista-ui-wig-gate-adr-0028-idea-4--ui-4). A UI change without a stated pass (or documented exceptions) is a `request_changes` finding, not a style preference.

## How to run the pass

1. Read the diff with the checklist below in hand.
2. Run the slice's mechanical gates:

   ```bash
   cd maquinista-ui
   npm run lint
   npm test
   npm run build
   ```

3. Check the changed screens at **390 px** (phone) and at a desktop width. Confirm no page-level horizontal scroll, no clipped cards/tables/KPIs, and that the sticky header/nav/composer do not cover content.
4. Measure contrast for every changed text/background and UI-boundary pair. WCAG 2.2 AA: **4.5:1** for normal text, **3:1** for large text and meaningful UI boundaries. Do not claim a pass from visual impression alone.
5. Check keyboard-only use and `prefers-reduced-motion` for the changed interaction. If the environment cannot prove a check, say so explicitly instead of claiming a pass.

## Checklist

### Interactions

- [ ] Every action is reachable by keyboard, and focus is visible on the element that actually receives focus (not only on a child card).
- [ ] Touch targets on the phone path are at least 44×44 px. WCAG 2.2 AA's 24 px is the floor, not the target; a small glyph may sit inside a larger padded hit area.
- [ ] A "Skip to content" link reaches `dash-main` and is visible when focused.
- [ ] Scroll position is not hijacked: auto-scroll only when the user is already pinned to the bottom.
- [ ] Destructive actions require explicit confirmation.
- [ ] Hover/pointer styling is an enhancement, never the only way to discover an action.

### Forms

- [ ] Inputs have persistent labels or accessible names; placeholders are hints only.
- [ ] Validation errors are programmatically associated (`aria-invalid`, `aria-describedby`) and focus moves to the first invalid field.
- [ ] Mobile form controls are at least 16 px and browser zoom is not disabled.
- [ ] Inputs use the right `type`, `inputMode`, `autoComplete`, `autoCapitalize`, `spellCheck`, and `enterKeyHint` for their data.

### Animation

- [ ] `prefers-reduced-motion` is honoured: transforms, springs, and repeating pulses stop while state changes remain legible.
- [ ] Motion is purposeful and does not delay a monitoring interaction.
- [ ] Loading and in-flight states have a non-motion fallback.

### Layout

- [ ] At 390 px there is no page-level horizontal scroll and no clipped card, KPI, table, or control.
- [ ] Labels and values truncate or wrap intentionally; dense numbers use tabular figures where alignment matters.
- [ ] The screen keeps one scroll surface; sticky chrome does not cover the first or last row of content.
- [ ] Dense tables stack on mobile or live inside an explicit overflow container.
- [ ] Safe-area insets are respected on header, bottom nav, and composer.

### Content

- [ ] Status is not conveyed by colour alone; a visible or `sr-only` text equivalent exists.
- [ ] Empty, loading, and error states exist for every new data surface.
- [ ] Labels use operator language; substrate jargon sits behind a disclosure.
- [ ] External links use `target="_blank"` plus `rel="noreferrer noopener"`.

### Performance

- [ ] New interactivity does not pull a client component in where a server component suffices.
- [ ] Images are sized/optimized and do not cause layout shift.
- [ ] Long lists are paginated or virtualized; SSE/live data is not duplicated per row.
- [ ] No blocking script or font is added to the critical path.

### Design

- [ ] Colours, spacing, radius, elevation, and typography come from the owned token layer, not new hard-coded literals.
- [ ] Dark-first defaults still work with system/light themes; `color-scheme` matches the active theme.
- [ ] Changed text, backgrounds, and UI boundaries meet the contrast thresholds above.
- [ ] The change follows the existing card/sheet/bottom-nav grammar rather than inventing a parallel one.

### Accessibility

- [ ] Landmarks are semantic (`header`, `nav`, `main`) and the active nav item carries `aria-current="page"`.
- [ ] Icon-only controls have accessible names.
- [ ] Live status changes are announced without spamming a screen reader.
- [ ] Content reflows without loss at 200% zoom.

## Recording the pass

Put the result in the PR's `## What?` section, or in the review findings for an automated round:

```text
WIG: pass — 390 px (no clipping / page scroll), contrast checked (AA), keyboard + reduced-motion checked.
```

Document any deliberate skip instead of silently dropping it:

```text
WIG: exceptions — <item>: <reason and link to the follow-up task>.
```

A UI-behaviour change with neither a pass nor a documented exception is `VERDICT: request_changes`.
