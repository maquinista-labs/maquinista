# Visual baselines

PNG baselines live here, one directory per Playwright project:

```
__screenshots__/chromium-desktop/<route>.png
__screenshots__/mobile-safari/<route>.png
```

They are written **only** by the explicit baseline target:

```bash
make e2e-visual-update
```

Then review the PNG diff and commit it with the same PR. `make e2e-visual`
never writes this directory; a missing baseline is reported as `new` and fails
the gate so the first capture is a deliberate, reviewable baseline change.

The initial 14 PNGs (7 routes × 2 projects) still have to be bootstrapped by
that explicit update run. Until they are committed, `e2e-visual` stays out of
`make ci`; a clean checkout with no baselines must not report a green gate.

New routes (the channel/DM pages included) join `VISUAL_ROUTES` only in the
same PR that captures and commits their baselines; adding the route ahead of
the baseline set would make a clean checkout fail with a `new`/ratio-1 row.
