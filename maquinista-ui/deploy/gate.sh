#!/usr/bin/env bash
# Public completion gate for MAQ-88.
#
# Proves the target path end to end from a public URL:
#   browser -> cloudflared -> traefik -> {maquinista-ui, maquinista-router}
#           -> gateway tunnel -> engine/Postgres
#
# Requires: UI_URL, ROUTER_USERNAME, ROUTER_PASSWORD.
# Optional: KUBECONFIG/kubectl context pointed at brisakube, for the
# zero-DB-cred proof. The HTTP legs always run.
set -euo pipefail

: "${UI_URL:?set UI_URL=https://maquinista.<ip>.sslip.io}"
: "${ROUTER_USERNAME:?set ROUTER_USERNAME}"
: "${ROUTER_PASSWORD:?set ROUTER_PASSWORD}"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
jar="$(mktemp)"
trap 'rm -f "$jar"' EXIT

code() { curl -sS -o /dev/null -w '%{http_code}' "$@"; }
body() { curl -sS "$@"; }

echo "== zero DB credential in the UI deployment"
if grep -R -n -E 'DATABASE_URL|PG(USER|PASSWORD|HOST|DATABASE)|postgres(ql)?://' \
  "$here/deployment.yaml" "$here/service.yaml" "$here/ingress.yaml" >/dev/null; then
  echo "UI manifests carry a database credential/DSN" >&2
  exit 1
fi
if command -v kubectl >/dev/null 2>&1; then
  envjson="$(kubectl get deployment maquinista-ui -o json)"
  if printf '%s' "$envjson" | grep -E 'DATABASE_URL|postgres(ql)?://' >/dev/null; then
    echo "live UI Deployment carries a database credential/DSN" >&2
    exit 1
  fi
fi
echo "   no DSN in manifests / live Deployment"

echo "== public auth gate"
# NextResponse.redirect defaults to a method-preserving 307.
test "$(code "$UI_URL/agents")" = 307
test "$(code "$UI_URL/api/agents")" = 401
echo "   unauthenticated page redirects; unauthenticated API 401s"

echo "== login through the router"
test "$(code -X POST -H 'content-type: application/json' \
  --data "$(printf '{"username":"%s","password":"%s"}' "$ROUTER_USERNAME" "$ROUTER_PASSWORD")" \
  -c "$jar" "$UI_URL/api/auth/login")" = 200
test "$(code -b "$jar" "$UI_URL/api/auth/session")" = 200
echo "   operator session cookie accepted at the edge"

echo "== dashboard pages render from the public URL"
# `/` is not a page body: it redirects to /agents via Next `redirect()`, so it
# answers 307 (the same method-preserving status the auth gate emits).
test "$(code -b "$jar" "$UI_URL/")" = 307
for path in /agents /inbox /jobs; do
  test "$(code -b "$jar" "$UI_URL$path")" = 200
done
# /operator is a legacy deep-link: it redirects (307) to the unified Inbox
# Actions filter instead of rendering its own page.
test "$(code -b "$jar" "$UI_URL/operator")" = 307
echo "   pages 200 (root 307 -> /agents, /operator 307 -> /inbox?filter=actions)"

echo "== data path is router -> gateway (no local process)"
for path in /api/agents /api/fleet /api/jobs /api/inbox /api/operator; do
  test "$(code -b "$jar" "$UI_URL$path")" = 200
done
# /api/healthz is the UI's own probe (exempt from the auth gate), not router data.
test "$(code -b "$jar" "$UI_URL/api/healthz")" = 200
echo "   authenticated REST 200 for agents/fleet/jobs/inbox/operator + local healthz"

echo "== SSE survives tunnel + ingress + router"
sse="$(curl -sS -N --max-time 12 -b "$jar" "$UI_URL/api/stream" 2>/dev/null | head -c 4096 || true)"
printf '%s' "$sse" | grep -q '^event: ready\|^event: agent_\|^: keepalive' || {
  echo "SSE gate: no frame received" >&2
  exit 1
}
echo "   SSE stream delivered frames"

echo "== GATE GREEN"
