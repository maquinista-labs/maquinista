# Artifacts (ADR-0012 S-1a / MAQ-382)

Agent-published, self-contained HTML bundles. **Viewer-first:** publishing
works with hosting disabled; the dashboard right-panel renders the bundle in
a sandboxed iframe. Hosting (shareable URLs) is a separate seam, off by
default.

## Contract — `artifact/v1`

`maquinista artifact publish <file|->`:

- default agent is `$AGENT_ID` (or `--agent`);
- the `(agent_id, slug)` pair is the stable update key — republishing the same
  slug replaces the bundle and keeps the same artifact id/URL;
- title defaults to "Untitled artifact", slug to the slugified title;
- output is one human-readable line, or `--json` for the DTO
  (`id, agent_id, slug, hosted_slug, title, sha256, bytes, url_stub,
  hosting_enabled, contract, created_at, updated_at`);
- bundle limit is 8 MiB; the publish verifies the agent row exists;
- `artifact list [--agent]` and `artifact show <id>` inspect the store.

Publish always writes a **URL stub** (`url_stub` + `hosted_slug`) and
optionally mirrors the bundle + `.url` file to `MAQUINISTA_ARTIFACT_DIR`
(default `<MAQUINISTA_DIR>/artifacts`). Hosting does not gate the viewer.

## Viewer (always on)

| Route | Scope | What |
|-------|-------|------|
| `GET /agents/{id}/artifacts` | `dashboard:read` | list rows |
| `GET /artifacts/{id}` | `dashboard:read` | metadata |
| `GET /artifacts/{id}/html` | `dashboard:read` | bundle, `text/html` |

The HTML response carries the isolation proof:

```
Content-Security-Policy: sandbox allow-scripts; default-src 'none';
  script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:;
  font-src data:; media-src data: blob:; connect-src 'none'; frame-src 'none';
  object-src 'none'; base-uri 'none'; form-action 'none'
```

The UI's iframe also uses `sandbox="allow-scripts"` (no
`allow-same-origin`) and `referrerPolicy="no-referrer"`. Either layer alone
gives the document an opaque origin; both together make the host-origin
access test fail closed. `X-Content-Type-Options: nosniff`,
`Referrer-Policy: no-referrer`, `X-Robots-Tag: noindex` and `Cache-Control:
no-store` ride along.

## Hosting seam (disabled by default)

`MAQUINISTA_ARTIFACT_HOSTING` accepts `1/true/on/yes` only; empty/anything
else is off. When off, `GET /hosted/{hosted_slug}` is a 404 and the viewer is
the product. When on, that unauthenticated route serves the same bundle with
the same CSP, proving the URL stub resolves. `MAQUINISTA_ARTIFACT_PUBLIC_BASE`
sets the stub prefix (e.g. `https://artifacts.example.com`); empty uses the
local `/hosted` path. On the public edge `/hosted/*` is routed to the gateway
without an operator session (the router bypasses cookie auth for that prefix;
the Next UI slice proxies it for local/e2e runs). A real Cloudflare
Pages/Workers adapter can consume the mirror directory; it is not part of the
falsifier.

## Falsifier verdict (S-1a)

See `plans/maq382-artifact-falsifier.md` for the verdict and evidence.
