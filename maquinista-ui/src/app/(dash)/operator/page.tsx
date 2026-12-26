// Operator queue — "what do I owe the machine" (ADR-0017 OC-3). Reads the
// operator mirror through the gateway (router), never the Linear API and never
// a database: this slice holds no DSN, exactly like every other dashboard read.

import { OperatorPageClient } from "@/components/dash/operator-page-client";
import { serverGetJSON } from "@/lib/server-api";
import type { OperatorCard } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function OperatorPage() {
  let cards: OperatorCard[] = [];
  let error: string | null = null;
  try {
    const body = await serverGetJSON<{ cards?: OperatorCard[] }>(
      "/api/operator",
    );
    cards = body.cards ?? [];
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  return (
    <section className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-4xl">
      <h2 className="text-title font-semibold sm:text-display">Operator</h2>
      <p className="mb-3 mt-1 text-sm text-muted-foreground">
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
