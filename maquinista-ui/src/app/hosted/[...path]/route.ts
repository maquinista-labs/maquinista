// Public `/hosted/*` artifact passthrough (MAQ-382 / ADR-0012 S-1a).
//
// The gateway owns the hosting seam switch: off returns 404, on serves the
// bundle with the sandbox CSP. This route keeps the shareable URL stub on
// the same public origin as the dashboard for local/e2e runs; in production
// the router Ingress routes `/hosted` directly to maquinista-router.

import type { NextRequest } from "next/server";

import { proxyToRouter } from "@/lib/router-proxy";

export const dynamic = "force-dynamic";
export const revalidate = 0;

type Ctx = { params: Promise<{ path: string[] }> };

async function handle(req: NextRequest, ctx: Ctx) {
  const { path } = await ctx.params;
  return proxyToRouter(req, path ?? [], "/hosted");
}

export const GET = handle;
export const HEAD = handle;
