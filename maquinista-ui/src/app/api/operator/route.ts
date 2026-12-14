import { NextResponse } from "next/server";

import { getPool } from "@/lib/db";
import { listOperatorCards } from "@/lib/queries";

// GET /api/operator — active human-action cards from the local mirror
// (operator_queue_state, ADR-0017 OC-2/OC-3). Never calls Linear.
export const dynamic = "force-dynamic";
export const revalidate = 0;

export async function GET() {
  try {
    const cards = await listOperatorCards(getPool());
    return NextResponse.json(
      { cards },
      { headers: { "Cache-Control": "no-store" } },
    );
  } catch (err) {
    return NextResponse.json(
      { error: err instanceof Error ? err.message : String(err) },
      { status: 500, headers: { "Cache-Control": "no-store" } },
    );
  }
}
