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

The baselines are 24 PNGs (12 routes × 2 projects). This PR adds the three
channel/DM routes together with their captured baselines, so `e2e-visual`
compares against a complete matrix. Until a baseline set is committed,
`e2e-visual` stays out of `make ci`; a clean checkout with no baselines must
not report a green gate.

New routes join `VISUAL_ROUTES` only in the same PR that captures and commits
their baselines; adding a route ahead of the baseline set would make a clean
checkout fail with a `new`/ratio-1 row.
