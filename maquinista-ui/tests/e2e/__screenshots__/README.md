# Visual baselines

Committed PNG baselines live here, one directory per Playwright project:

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
