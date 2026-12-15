#!/usr/bin/env bash
# Public gate for MAQ-86/MAQ-87: probes -> auth -> dashboard REST -> SSE.
# Requires: ROUTER_URL, ROUTER_USERNAME, ROUTER_PASSWORD.
set -euo pipefail

: "${ROUTER_URL:?set ROUTER_URL=https://maquinista.<ip>.sslip.io}"
: "${ROUTER_USERNAME:?set ROUTER_USERNAME}"
: "${ROUTER_PASSWORD:?set ROUTER_PASSWORD}"

jar="$(mktemp)"
trap 'rm -f "$jar"' EXIT

code() { curl -sS -o /dev/null -w '%{http_code}' "$@"; }

echo "== probes"
test "$(code "$ROUTER_URL/healthz")" = 200
test "$(code "$ROUTER_URL/readyz")" = 200
echo "   healthz/readyz 200"

echo "== auth gate"
test "$(code "$ROUTER_URL/api/healthz")" = 401
echo "   unauthenticated /api/healthz 401"

echo "== login"
test "$(code -X POST -H 'content-type: application/json' \
  --data "$(printf '{"username":"%s","password":"%s"}' "$ROUTER_USERNAME" "$ROUTER_PASSWORD")" \
  -c "$jar" "$ROUTER_URL/api/auth/login")" = 200
test "$(code -b "$jar" "$ROUTER_URL/api/healthz")" = 200
echo "   login session cookie accepted; gateway /healthz reached through tunnel"

echo "== authenticated dashboard REST (router token carries dashboard:read)"
test "$(code -b "$jar" "$ROUTER_URL/api/kpis")" = 200
echo "   /api/kpis reached the gateway through the tunnel"

echo "== SSE passthrough (first frame within 10s)"
sse="$(curl -sS -N --max-time 10 -b "$jar" "$ROUTER_URL/api/stream" 2>/dev/null | head -c 4096 || true)"
printf '%s' "$sse" | grep -q '^event: ready\|^: keepalive\|^event: ' || {
  echo "SSE gate: no frame received" >&2
  exit 1
}
echo "   SSE stream survived router + tunnel"

echo "== GATE GREEN"
