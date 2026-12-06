import { NextResponse } from "next/server";

import { getPool } from "@/lib/db";
import { listEgressAudit } from "@/lib/sandbox";

// GET /api/sandbox/egress — recent sandbox_egress_audit rows
// (migration 043), optionally filtered to one agent (MAQ-58). The
// egress proxy's fail-closed 403 rows are the isolation proof — they
// ride along with everything else and the UI highlights them; this
// route deliberately does no filtering by `allowed`.
//   query: ?agent_id=<id>&limit=<n>
export const dynamic = "force-dynamic";
export const revalidate = 0;

export async function GET(req: Request) {
  const url = new URL(req.url);
  const agentId = url.searchParams.get("agent_id");
  const limitRaw = Number(url.searchParams.get("limit"));
  const limit = Number.isInteger(limitRaw) && limitRaw > 0 ? limitRaw : 50;
  try {
    const rows = await listEgressAudit(getPool(), { agentId: agentId ?? undefined, limit });
    return NextResponse.json(
      { rows },
      { headers: { "Cache-Control": "no-store" } },
    );
  } catch (err) {
    return NextResponse.json(
      { error: err instanceof Error ? err.message : String(err) },
      { status: 500, headers: { "Cache-Control": "no-store" } },
    );
  }
}
