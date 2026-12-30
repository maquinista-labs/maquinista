// Browser-facing `/api/*` proxy for the UI slice.
//
// In the target topology the k8s ingress routes `/api` straight to
// maquinista-router, so this catch-all is never hit in production. It exists
// for the embedded Next.js path and local/dev runs: it forwards the operator
// cookie to the router and streams the response back untouched. The UI holds
// no database credentials and never talks to Postgres.

import type { NextRequest } from "next/server";

const HOP_BY_HOP = new Set([
  "connection",
  "keep-alive",
  "proxy-authenticate",
  "proxy-authorization",
  "te",
  "trailer",
  "transfer-encoding",
  "upgrade",
]);

export function routerBaseUrl(): string {
  const raw =
    process.env.MAQUINISTA_ROUTER_URL?.trim() ||
    process.env.ROUTER_URL?.trim() ||
    "http://127.0.0.1:8080";
  return raw.replace(/\/+$/, "");
}

function stripHopByHop(headers: Headers): Headers {
  const out = new Headers();
  headers.forEach((value, key) => {
    if (HOP_BY_HOP.has(key.toLowerCase())) return;
    out.append(key, value);
  });
  return out;
}

export async function proxyToRouter(
  req: NextRequest,
  path: string[] = [],
  prefix = "/api",
): Promise<Response> {
  const rest = path.map(encodeURIComponent).join("/");
  const basePrefix = `/${prefix.replace(/^\/+|\/+$/g, "")}`;
  const target = new URL(
    `${routerBaseUrl()}${basePrefix}/${rest}${req.nextUrl.search}`,
  );

  const headers = stripHopByHop(req.headers);
  headers.delete("host");
  headers.delete("content-length");
  headers.delete("accept-encoding");

  // Preserve the inbound forwarding chain. The UI pod is inside the router's
  // ROUTER_TRUSTED_PROXIES, so without this the router would key the request
  // on this pod's IP instead of the real browser/operator client.
  const forwardedFor = req.headers.get("x-forwarded-for");
  if (forwardedFor) headers.set("x-forwarded-for", forwardedFor);

  const init: RequestInit = {
    method: req.method,
    headers,
    redirect: "manual",
    cache: "no-store",
    signal: req.signal,
  };
  if (req.method !== "GET" && req.method !== "HEAD") {
    const body = await req.arrayBuffer();
    if (body.byteLength > 0) init.body = body;
  }

  let upstream: Response;
  try {
    upstream = await fetch(target, init);
  } catch (err) {
    const msg = err instanceof Error ? err.message : String(err);
    return Response.json(
      { error: `upstream unavailable: ${msg}` },
      { status: 502, headers: { "Cache-Control": "no-store" } },
    );
  }

  const outHeaders = stripHopByHop(upstream.headers);
  outHeaders.delete("content-encoding");
  outHeaders.delete("content-length");
  outHeaders.delete("set-cookie");

  const withCookies = upstream.headers as Headers & {
    getSetCookie?: () => string[];
  };
  const setCookies =
    typeof withCookies.getSetCookie === "function"
      ? withCookies.getSetCookie()
      : [];
  if (setCookies.length > 0) {
    for (const c of setCookies) outHeaders.append("set-cookie", c);
  } else {
    const single = upstream.headers.get("set-cookie");
    if (single) outHeaders.append("set-cookie", single);
  }

  return new Response(upstream.body, {
    status: upstream.status,
    statusText: upstream.statusText,
    headers: outHeaders,
  });
}
