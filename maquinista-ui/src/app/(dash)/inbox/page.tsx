// Inbox page — unified "what needs me" surface: external signals entering
// the system (webhook/scheduled job triggers) plus operator action cards.
// Reads both through the router (zero DB credential in the UI slice).

import { UnifiedInbox } from "@/components/dash/unified-inbox";
import { FetchErrorNotice } from "@/components/dash/server-offline";
import { normalizeInboxFilter } from "@/lib/inbox-query";
import { serverGetJSON } from "@/lib/server-api";
import type { GlobalInboxRow, OperatorCard } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

type SearchParams = Record<string, string | string[] | undefined>;

function first(value: string | string[] | undefined): string {
  return Array.isArray(value) ? (value[0] ?? "") : (value ?? "");
}

export default async function InboxPage({
  searchParams,
}: {
  searchParams: Promise<SearchParams>;
}) {
  const params = await searchParams;
  const filter = normalizeInboxFilter(
    first(params.filter) || first(params.type),
  );

  let rows: GlobalInboxRow[] = [];
  let cards: OperatorCard[] = [];
  let inboxError: string | null = null;
  let operatorError: string | null = null;

  const [inboxResult, operatorResult] = await Promise.allSettled([
    serverGetJSON<{ items?: GlobalInboxRow[] }>("/api/inbox"),
    serverGetJSON<{ cards?: OperatorCard[] }>("/api/operator"),
  ]);

  if (inboxResult.status === "fulfilled") {
    rows = inboxResult.value.items ?? [];
  } else {
    inboxError =
      inboxResult.reason instanceof Error
        ? inboxResult.reason.message
        : String(inboxResult.reason);
  }

  if (operatorResult.status === "fulfilled") {
    cards = operatorResult.value.cards ?? [];
  } else {
    operatorError =
      operatorResult.reason instanceof Error
        ? operatorResult.reason.message
        : String(operatorResult.reason);
  }

  return (
    <section className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-4xl">
      <h2 className="mb-1 text-title font-semibold sm:text-display">Inbox</h2>
      <p className="mb-3 text-sm text-muted-foreground">
        Everything that needs you — external webhook and scheduled signals plus
        operator actions. Agent mail is counted on the Agents page.
      </p>
      {inboxError && (
        <FetchErrorNotice testId="inbox-error" detail={inboxError} />
      )}
      {operatorError && (
        <FetchErrorNotice testId="operator-error" detail={operatorError} />
      )}
      <UnifiedInbox
        initialInbox={rows}
        initialOperator={cards}
        initialFilter={filter}
      />
    </section>
  );
}
