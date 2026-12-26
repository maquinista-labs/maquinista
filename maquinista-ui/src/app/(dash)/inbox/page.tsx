// Inbox page — external signals entering the system that are pending,
// in-flight, failed, or dead. Reads through the router (zero DB credential
// in the UI slice).

import { GlobalInboxList } from "@/components/dash/global-inbox-list";
import { serverGetJSON } from "@/lib/server-api";
import type { GlobalInboxRow } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function InboxPage() {
  let rows: GlobalInboxRow[] = [];
  let error: string | null = null;
  try {
    const body = await serverGetJSON<{ items: GlobalInboxRow[] }>(
      "/api/inbox",
    );
    rows = body.items ?? [];
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  return (
    <section className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-4xl">
      <h2 className="mb-1 text-title font-semibold sm:text-display">Inbox</h2>
      <p className="mb-3 text-sm text-muted-foreground">
        External signals only — webhook and scheduled job triggers that are
        pending, in-flight, failed, or dead. Agent mail is counted on the
        Agents page.
      </p>
      {error ? (
        <p
          data-testid="inbox-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {error}
        </p>
      ) : (
        <GlobalInboxList initial={rows} />
      )}
    </section>
  );
}
