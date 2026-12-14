// Operator queue — "what do I owe the machine" (ADR-0017 OC-3). Reads the
// local watcher mirror (operator_queue_state), never the Linear API, exactly
// like every other dashboard read.

import { OperatorPageClient } from "@/components/dash/operator-page-client";
import { getPool } from "@/lib/db";
import { listOperatorCards } from "@/lib/queries";
import type { OperatorCard } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function OperatorPage() {
  let cards: OperatorCard[] = [];
  let error: string | null = null;
  try {
    cards = await listOperatorCards(getPool());
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  return (
    <section className="mx-auto max-w-screen-sm px-4 py-6">
      <h2 className="text-xl font-semibold">Operator</h2>
      <p className="mb-4 mt-1 text-sm text-muted-foreground">
        What do I owe the machine?
      </p>

      {error && (
        <p
          data-testid="operator-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {error}
        </p>
      )}

      {!error && <OperatorPageClient initial={cards} />}
    </section>
  );
}
