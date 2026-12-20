# MAQ-382 / ADR-0012 S-1a artifact falsifier — verdict

**Date:** 2026-12-18
**Slice:** S-1a (1 d): one agent publishes a self-contained HTML app; dashboard
renders it in a sandboxed iframe panel; publish path writes the bundle + a
shareable URL stub.
**Status:** PASS on the viewer contract; hosting seam parked OFF by default.

## (a) Can agent-produced HTML be safely sandboxed?

**Yes, for the viewer surface.**

- The bundle is served from the gateway (`GET /artifacts/{id}/html`) with
  `Content-Security-Policy: sandbox allow-scripts; default-src 'none'; …
  connect-src 'none'; frame-src 'none'; base-uri 'none'; form-action 'none'`.
  The CSP `sandbox` directive gives the document an opaque origin even if the
  embedding frame drops its attribute.
- The dashboard iframe sets `sandbox="allow-scripts"` (never
  `allow-same-origin`) and `referrerPolicy="no-referrer"`.
- Inline scripts/styles keep an interactive app usable; network destinations
  are all denied, so `fetch(location.origin)`/host-origin storage reads fail
  closed. `internal/artifact/artifact_test.go` pins the CSP contents,
  `maquinista-ui/src/components/dash/artifact-panel.test.tsx` pins the iframe
  attribute (no same-origin), and `maquinista-ui/tests/e2e/artifacts.spec.ts`
  exercises the served bundle in the real browser and asserts the in-frame
  host-origin fetch is blocked (`data-host-origin="blocked"`), not merely that
  a header string is present.
- Hosting is not required for this proof: the viewer is viewer-first.

**Caveat:** this sandbox is for display/interaction, not for secrets. An
artifact must be treated as untrusted agent output; it can run inline script
inside its opaque-origin frame and cannot read host-origin state. If a future
artifact type needs network access, it must get an explicit, reviewed CSP
extension (not `default-src *`).

## (b) Is the publish contract stable?

**Yes enough to proceed with the viewer lane.**

- Contract string `artifact/v1`; stable update key `(agent_id, slug)`; durable
  artifact UUID; JSON DTO implemented by the CLI (`--json`) and gateway.
- Publish verifies the agent exists and caps the bundle at 8 MiB.
- `url_stub`/`hosted_slug` are always written; republishing a slug keeps the
  artifact id and hosted key stable.
- The bundle survives agent-row deletion (agent_id is text, no FK) — the
  durability differentiator vs Laze's ephemeral `app_not_found`.

**Unstable parts parked:** deck format polish (present mode, hash routing, PDF
export), multi-app registry, and the actual Cloudflare adapter are out of
scope for S-1a.

## Hosting decision

The hosting seam exists and is **disabled by default**
(`MAQUINISTA_ARTIFACT_HOSTING`). Acceptance is verified both ways:
`GET /hosted/{hosted_slug}` is 404 with the switch off (viewer still works),
and serves the same CSP-protected bundle with the switch on
(`internal/gateway/dashboard_artifacts_test.go`).

Because (a) and (b) pass, hosting is not parked permanently; it remains an
explicit opt-in behind the seam. If either property regresses, turn the flag
off and keep the viewer local-only, per ADR-0012.
