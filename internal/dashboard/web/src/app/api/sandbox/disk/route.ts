import { NextResponse } from "next/server";

import { getPool } from "@/lib/db";
import {
  gcDryRun,
  readDiskSummary,
  resolveSandboxDir,
} from "@/lib/sandbox";

// GET /api/sandbox/disk — overlay store summary for the fleet card
// (MAQ-58): totals + per-agent files, mirroring
// `maquinista sandbox disk ls --json`, plus the display budget
// (SANDBOX_MAX_VMS × SANDBOX_VM_DISK_MB) and GC dry-run candidates.
// Read-only — GC itself is POST /api/sandbox/disk/gc, which surfaces
// the existing CLI verb.
export const dynamic = "force-dynamic";
export const revalidate = 0;

export async function GET() {
  try {
    const summary = await readDiskSummary(resolveSandboxDir());
    let gc_candidates: Awaited<ReturnType<typeof gcDryRun>>["candidates"] = [];
    try {
      gc_candidates = (await gcDryRun(getPool())).candidates;
    } catch {
      // DB unavailable: the summary is filesystem-derived and still
      // useful; candidates just stay empty.
    }
    return NextResponse.json(
      { ...summary, gc_candidates },
      { headers: { "Cache-Control": "no-store" } },
    );
  } catch (err) {
    return NextResponse.json(
      { error: err instanceof Error ? err.message : String(err) },
      { status: 500, headers: { "Cache-Control": "no-store" } },
    );
  }
}
