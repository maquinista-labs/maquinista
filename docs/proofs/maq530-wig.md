# MAQ-530 — channel/directory WIG receipt

This receipt records the WIG result for the rendered `maquinista-ui` change on
the MAQ-530 branch. The binding checklist is
[`docs/design/wig-checklist.md`](../design/wig-checklist.md); the baseline gap
list is [`docs/design/maq451-wig-audit.md`](../design/maq451-wig-audit.md).

## Result

```text
WIG: exceptions — 390 px layout not re-run in this sandbox (npm registry 403); committed Playwright regression covers 360 px no-horizontal-scroll. Contrast: pass — inactive directory rows use --muted-foreground at 7.29:1 on the directory card (opacity-60 removed), danger status dot 6.76:1. Compact directory rows are 28 px (WCAG 2.2 AA 24 px floor, below the house 44 px target): documented W-03 exception (docs/design/maq451-wig-audit.md).
```

## 390 px layout

- The mobile directory regression,
  `maquinista-ui/tests/e2e/channels.spec.ts` ("mobile directory keeps the page
  inside a 360px viewport"), asserts that `documentElement.scrollWidth` and
  `body.scrollWidth` do not exceed the viewport and that both directory
  columns stay inside the 360 px box. 360 px is stricter than the 390 px WIG
  width.
- The changed rows keep `min-w-0`, `truncate`, and `max-w-full`/`break-words`
  on the affected labels and error text, so the overflow fix is structural,
  not dependent on a screenshot.
- The browser run was not repeated in this sandbox because the npm registry is
  blocked (`E403`). The host gate runs the committed suite on the pushed
  branch.

## Contrast

Measured from the owned tokens in `maquinista-ui/src/app/tokens.css` and the
directory surface (`bg-card/50`, i.e. `#131b24` at 50% over `#0b1117` →
`#0f161e`):

| Pair | Ratio | Threshold |
| --- | --- | --- |
| `--muted-foreground` `#94a6b8` on directory card `#0f161e` | 7.29:1 | 4.5:1 normal text |
| `--foreground` `#e6edf5` on directory card `#0f161e` | 15.42:1 | 4.5:1 normal text |
| `--status-danger` `#fb7185` on directory card `#0f161e` | 6.76:1 | 3:1 UI boundary |

The previous `opacity-60` on dead/archived rows blended muted metadata to
3.39:1 and the danger dot to 3.16:1. This branch removes the opacity and
quiets those rows with the semantic `--muted-foreground` token instead, so the
inactive state now clears AA without changing the status dot's meaning.

## Touch-target exception (W-03)

The compact directory rows keep the deliberate mIRC density: `py-1` plus
`leading-5` gives a ~28 px row. That clears WCAG 2.2 AA's 24 px floor but not
the house 44 px target. The existing W-03 handoff in
`docs/design/maq451-wig-audit.md` already permits a documented 24 px exception;
this card preserves the density and leaves a 44 px hit-area pass to the next
density/accessibility change.
