# maquinista-ui — Design Tokens

**Status:** Owned token artifact for `maquinista-ui` (MAQ-453 / ADR-0028 UI-3). The colour layer is adopted across existing components; typography, spacing, elevation, container, and shape tokens are defined here as the owned contract but are only applied incrementally by later mechanical passes.
**Source of truth:** [`src/app/tokens.css`](./src/app/tokens.css) (Tailwind 4 `@theme`).
**Concrete theme colours outside CSS:** [`src/lib/design-tokens.ts`](./src/lib/design-tokens.ts).
**Companion audit:** [`../docs/design/maq451-wig-audit.md`](../docs/design/maq451-wig-audit.md) (W-14/W-15/W-16).

This file follows the *section pattern* of brisar `DESIGN.md` @ `f81ff17d`
(Colors, Typography, Layout, Elevation, Shapes, Components) and brisar ADR-0013's
plain-token approach. It is a one-time snapshot adoption under ADR-0028, **not** a
tracking dependency and **not** a copy of the Aurora palette. maquinista is an
operator surface: dark-first, compact, and optimised for status legibility rather
than consumer-brand expression.

## Colors

The palette is a cool graphite scale with one cyan signal accent. State hues are
semantic and separate from the accent so "brand" never reads as "healthy". The
semantic tokens below are the canonical values; there is no parallel raw scale
to drift out of sync.

### Dark theme (owned default)

| Token | Value | Role |
|---|---|---|
| `--background` | `#0b1117` | App canvas, PWA background/theme. |
| `--foreground` | `#e6edf5` | Primary text. |
| `--card` / `--card-foreground` | `#131b24` / `#e6edf5` | Resting panels and list rows. |
| `--popover` / `--popover-foreground` | `#18222d` / `#e6edf5` | Menus, dropdowns, sheets. |
| `--primary` / `--primary-foreground` | `#38bdf8` / `#06202c` | Primary action and focus accent. |
| `--secondary` / `--secondary-foreground` | `#1c2836` / `#dbe7f2` | Quiet actions and secondary surfaces. |
| `--muted` / `--muted-foreground` | `#18222d` / `#94a6b8` | Metadata, timestamps, disabled copy. |
| `--accent` / `--accent-foreground` | `#17293a` / `#e6f6ff` | Hover/selected rows and highlights. |
| `--border` / `--input` / `--ring` | `#5b7186` / `#647c94` / `#38bdf8` | Structure, form edges, keyboard focus. Border and input clear 3:1 against `--background`, `--card`, and `--popover`. |
| `--status-success` | `#34d399` | Working/fresh/healthy/done. |
| `--status-warning` | `#fbbf24` | Stale, adopted, near-budget. |
| `--status-danger` | `#fb7185` | Stopped/error/blocked/destructive. |
| `--status-info` | `#60a5fa` | Hibernated/informational. |
| `--status-neutral` | `#94a3b8` | Never seen, absent, inactive. |
| `--backend-vm` / `--backend-vm-foreground` | `#a78bfa` / `#1b1030` | VM execution-substrate chip. |
| `--chart-1..5` | `#38bdf8`, `#34d399`, `#fbbf24`, `#f472b6`, `#a78bfa` | Cost/token chart slices. |
| `--overlay` | `rgb(0 0 0 / 0.6)` | Modal/sheet scrim. |

### Light theme (explicit opt-out)

| Token | Value | Role |
|---|---|---|
| `--background` | `#f7f9fb` | App canvas. |
| `--foreground` | `#0f172a` | Primary text. |
| `--card` / `--card-foreground` | `#ffffff` / `#0f172a` | Resting panels. |
| `--primary` / `--primary-foreground` | `#0e7490` / `#ecfeff` | Primary action. |
| `--muted` / `--muted-foreground` | `#edf2f7` / `#526174` | Metadata and quiet surfaces. |
| `--border` / `--input` / `--ring` | `#7b8da0` / `#6b7e92` / `#0891b2` | Structure and focus. Border and input clear 3:1 against `--background`, `--card`, and `--muted`. |
| `--status-success` | `#047857` | Healthy/done. |
| `--status-warning` | `#b45309` | Stale/caution. |
| `--status-danger` | `#b91c1c` | Error/destructive. |
| `--status-info` | `#1d4ed8` | Informational. |
| `--status-neutral` | `#64748b` | Inactive/absent. |
| `--chart-1..5` | `#0284c7`, `#047857`, `#b45309`, `#be185d`, `#6d28d9` | Cost/token chart slices. |

Rules:

- Use semantic utilities (`bg-card`, `text-muted-foreground`, `text-status-warning`),
  never palette literals such as `emerald-500` or `hsl(...)`.
- State is carried by a token *and* text/`aria` semantics; colour alone is not a
  status channel (see WIG audit W-05).
- `color-scheme` is `dark` on `:root`/`.dark` and `light` on `.light`, so native
  controls and scrollbars follow the active theme.
- The PWA manifest and document `themeColor` read `src/lib/design-tokens.ts`, which
  is asserted against `tokens.css` by `tests/unit/design-tokens.test.ts`.

## Typography

Fonts are loaded through `next/font` and exposed as Tailwind tokens.

| Token | Stack | Use |
|---|---|---|
| `--font-sans` / `--font-heading` | Inter, system UI | Body, labels, headings. |
| `--font-mono` | JetBrains Mono, SFMono, monospace | Agent IDs, commands, transcript tool calls, numeric tables. |

| Token | Size / line-height | Use |
|---|---|---|
| `--text-micro` | `0.6875rem` / `1rem` | Timestamps, badge counts, dense metadata. |
| `--text-caption` | `0.75rem` / `1.125rem` | Secondary labels, status chips. |
| `--text-body` | `0.875rem` / `1.375rem` | Default body and list rows. |
| `--text-title` | `1rem` / `1.5rem` | Card/section titles, mobile page title. |
| `--text-display` | `1.25rem` / `1.75rem` | Desktop page headings, KPI values. |

Density rules: micro/caption only for non-critical metadata; interactive form
controls stay at 16 px on mobile (WIG W-01); numerals use `tabular-nums` in KPI
and execution rows so values do not jitter while live.

## Layout

| Token | Value | Role |
|---|---|---|
| `--spacing-gutter` | `1rem` | Default page/card gutter. |
| `--spacing-nav` | `3.25rem` | Bottom-nav visual height (52 px before safe area). |
| `--spacing-touch` | `2.75rem` | Minimum 44 px touch target. |
| `--spacing-control-sm` | `1.75rem` | Dense desktop control; must grow to touch size on mobile. |
| `--spacing-control-md` | `2rem` | Default control height. |
| `--container-console` | `90rem` | Max width for the desktop console shell. |
| `--container-prose` | `46rem` | Max line length for transcript prose. |

The shell is one header, one scroll surface, and one bottom nav per route. The
phone layout is phone-first but keeps monitoring density: KPI tiles become a
horizontal rail, not a new navigation level. Safe-area padding belongs to the
header, nav and composer, not to page content.

## Elevation

Ops surfaces prefer tone and borders over large shadows; elevation marks
transient layers only.

| Token | Value | Use |
|---|---|---|
| `--shadow-elevation-0` | `none` | Default cards and inline panels. |
| `--shadow-elevation-1` | `0 1px 2px 0 rgb(0 0 0 / 0.24)` | Sticky header/nav lift. |
| `--shadow-elevation-2` | `0 8px 24px -12px rgb(0 0 0 / 0.45)` | Popovers and raised panels. |
| `--shadow-elevation-3` | `0 24px 64px -24px rgb(0 0 0 / 0.6)` | Sheets and modal surfaces. |

Cards use `ring-1 ring-foreground/10` plus `bg-card`; do not add a shadow to every
list row.

## Shapes

The base radius is `0.5rem` (8 px). Tailwind's radius scale derives from it so
the whole UI moves together.

| Token | Derivation | Use |
|---|---|---|
| `--radius-sm` | `0.6 × --radius` | Badges, micro controls. |
| `--radius-md` | `0.8 × --radius` | Inputs, small buttons. |
| `--radius-lg` | `1 × --radius` | Cards, primary buttons. |
| `--radius-xl` | `1.4 × --radius` | Panels and sheets. |
| `--radius-2xl..4xl` | `1.8–2.6 × --radius` | Auth panel, pills, nav badge. |

Status dots are circles; badges are pills; panels are rounded rectangles. Avoid
mixed corner languages inside one card.

## Components

Component recipes are semantic combinations of the tokens above.

- **Buttons:** `h-8`/`h-9` default, `bg-primary text-primary-foreground` for the
  main action, `border-border bg-background` for outline, `bg-destructive/10
  text-destructive` for destructive. All interactive targets reach
  `--spacing-touch` on touch layouts.
- **Cards / panels:** `bg-card text-card-foreground ring-1 ring-foreground/10`,
  radius `--radius-lg`/`--radius-xl`, no shadow at rest.
- **Badges / status chips:** pill radius, `--text-caption`, semantic status token;
  a chip always pairs colour with its label.
- **Agent rows:** status dot (`--status-*`) + visible/sr-only status text, backend
  chip (`--backend-vm` for VM, outline for tmux), muted last-seen metadata.
- **KPI strip:** `--text-display` values with `tabular-nums`, `--text-micro`
  labels; horizontally scrollable below `sm` and never clipped.
- **Forms / inputs:** `border-input`, focus ring `--ring`, background
  `--background` or `--card`; mobile controls are 16 px to avoid iOS zoom.
- **Header / bottom nav:** `bg-background/80` + backdrop blur, border
  `--border/60`, safe-area padding, active item in `--foreground`, inactive in
  `--muted-foreground`.
- **Sheets / overlays:** `--overlay` scrim, `--shadow-elevation-3`, panel radius
  `--radius-xl`; confirmations use the house sheet, not native `confirm()`.
- **Tool calls / transcript:** mono type for tool names, `--status-success` for
  done, `--status-danger` for error, muted for running metadata; motion must
  respect `prefers-reduced-motion`.

## Boundaries and receipts

- Adopted pattern: brisar `DESIGN.md` @ `f81ff17d` §Colors/Typography/Layout/
  Elevation/Shapes/Components; brisar ADR-0013 plain-CSS token base — read
  2026-12-21, recorded in ADR-0028.
- Not adopted: Aurora brand values, a shared UI package, brisar as a canonical
  sync target. Revisit only through ADR-0028's triggers.
- Values here are maquinista-owned. Change `tokens.css` and this document in the
  same PR, plus `design-tokens.ts` when a theme/PWA colour moves.
