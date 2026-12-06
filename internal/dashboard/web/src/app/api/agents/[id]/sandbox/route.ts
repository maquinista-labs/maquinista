import { NextResponse } from "next/server";

import { getPool } from "@/lib/db";
import {
  listEgressAudit,
  listEgressRules,
  resolveRunDir,
  resolveSandboxDir,
  scanVmProcesses,
  vmInfoFor,
} from "@/lib/sandbox";

export const dynamic = "force-dynamic";
export const revalidate = 0;

// GET /api/agents/:id/sandbox — the VM panel payload for one agent
// (MAQ-58). tmux rows answer { backend: "tmux", vm: null, egress: null }:
// the badge on the header is all they get. VM rows (runner_type='vm',
// the monitor's window-ownership marker) additionally carry the
// instance state derived from the sandbox run dir, the agent's overlay
// image, the egress allowlist and the tail of the agent's audit trail.
export async function GET(
  _req: Request,
  ctx: { params: Promise<{ id: string }> },
) {
  const { id } = await ctx.params;
  try {
    const pool = getPool();
    const { rows } = await pool.query(
      `SELECT id, runner_type, status, COALESCE(tmux_window,'') AS tmux_window
       FROM agents WHERE id = $1`,
      [id],
    );
    if (rows.length === 0) {
      return NextResponse.json({ error: "not_found", id }, { status: 404 });
    }
    const a = rows[0];
    if (a.runner_type !== "vm") {
      return NextResponse.json(
        { backend: "tmux", vm: null, egress: null },
        { headers: { "Cache-Control": "no-store" } },
      );
    }
    const instanceId = a.tmux_window || a.id;
    const vm = await vmInfoFor({
      runDir: resolveRunDir(),
      sandboxDir: resolveSandboxDir(),
      instanceId,
      agentId: a.id,
      agentStatus: String(a.status),
      procs: await scanVmProcesses(),
    });
    const [rules, recent] = await Promise.all([
      listEgressRules(pool, a.id),
      listEgressAudit(pool, { agentId: a.id, limit: 50 }),
    ]);
    return NextResponse.json(
      { backend: "vm", vm, egress: { rules, recent } },
      { headers: { "Cache-Control": "no-store" } },
    );
  } catch (err) {
    return NextResponse.json(
      { error: err instanceof Error ? err.message : String(err) },
      { status: 500, headers: { "Cache-Control": "no-store" } },
    );
  }
}
