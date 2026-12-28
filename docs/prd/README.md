# PRDs

Product requirement documents and their prioritization decisions.

| Date | Document | Status |
|---|---|---|
| 2026-12-18 | [PRD Priority Ranking — Web-App-First Product](2026-12-18-prd-priority-ranking.md) ([PDF](2026-12-18-prd-priority-ranking.pdf)) | Decision |
| 2026-12-28 | [F-lane fact-check and re-rank proposal (MAQ-500)](2026-12-28-f-lane-fact-check.md) | Proposal — owner decision pending |

The PDF is generated without external tooling (no browser, LaTeX, or PDF packages):

```bash
node scripts/prd-pdf.mjs
```

Source inputs live in `ADRs/` — principally ADR-0009 (product/pricing) and
ADR-0012 (Laze benchmark and trigger checks).
