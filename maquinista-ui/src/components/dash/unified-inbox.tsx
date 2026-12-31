"use client";

import { useQuery } from "@tanstack/react-query";
import { usePathname, useRouter, useSearchParams } from "next/navigation";

import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import {
  INBOX_FILTERS,
  normalizeInboxFilter,
  type InboxFilter,
} from "@/lib/inbox-query";
import type { GlobalInboxRow, OperatorCard } from "@/lib/types";

import { InboxRowItem } from "./global-inbox-list";
import { OperatorCardView } from "./operator-page-client";

// Unified Inbox — external signals + operator actions in one feed. The
// filter lives in the URL (?filter=signals|actions) so /operator can
// redirect to the Actions slice and every view stays deep-linkable.
export function UnifiedInbox({
  initialInbox,
  initialOperator,
  initialFilter,
}: {
  initialInbox: GlobalInboxRow[];
  initialOperator: OperatorCard[];
  initialFilter: InboxFilter;
}) {
  const router = useRouter();
  const pathname = usePathname();
  const searchParams = useSearchParams();

  const filter = normalizeInboxFilter(
    searchParams.get("filter") ?? searchParams.get("type") ?? initialFilter,
  );

  const inboxQ = useQuery<{ items: GlobalInboxRow[] }, Error>({
    queryKey: ["inbox", "global"],
    initialData: { items: initialInbox },
    queryFn: async () => {
      const res = await fetch("/api/inbox", { cache: "no-store" });
      if (!res.ok) throw new Error(`GET /api/inbox ${res.status}`);
      return res.json() as Promise<{ items: GlobalInboxRow[] }>;
    },
    refetchInterval: 5_000,
  });

  const operatorQ = useQuery<OperatorCard[], Error>({
    queryKey: ["operator"],
    queryFn: async () => {
      const res = await fetch("/api/operator", { cache: "no-store" });
      if (!res.ok) throw new Error(`GET /api/operator ${res.status}`);
      const body = (await res.json()) as { cards: OperatorCard[] };
      return body.cards;
    },
    initialData: initialOperator,
    // The watcher writes operator_queue_state without a NOTIFY trigger, so
    // poll the mirror while the page is open rather than inventing an SSE
    // signal. A reload always reads the current ledger.
    refetchInterval: 30_000,
    staleTime: 15_000,
  });

  const signalRows = inboxQ.data?.items ?? initialInbox;
  const operatorCards = operatorQ.data ?? initialOperator;
  const showSignals = filter !== "actions";
  const showActions = filter !== "signals";

  function selectFilter(next: InboxFilter) {
    const params = new URLSearchParams(searchParams.toString());
    params.delete("type");
    if (next === "all") {
      params.delete("filter");
    } else {
      params.set("filter", next);
    }
    const query = params.toString();
    router.replace(query ? `${pathname}?${query}` : pathname, {
      scroll: false,
    });
  }

  return (
    <div data-testid="unified-inbox" className="flex flex-col gap-3">
      <div
        role="group"
        aria-label="Filter inbox feed"
        data-testid="inbox-filters"
        className="inline-flex w-full rounded-lg border border-border/60 bg-muted/30 p-1 sm:w-auto sm:self-start"
      >
        {INBOX_FILTERS.map((option) => {
          const active = filter === option.value;
          return (
            <Button
              key={option.value}
              type="button"
              size="sm"
              variant={active ? "secondary" : "ghost"}
              aria-pressed={active}
              data-testid={`inbox-filter-${option.value}`}
              onClick={() => selectFilter(option.value)}
              className="flex-1 sm:flex-none"
            >
              {option.label}
            </Button>
          );
        })}
      </div>

      <div data-testid="inbox-feed" className="flex flex-col gap-3">
        {showActions && (
          <div
            data-testid="operator-page"
            data-source-type="operator-action"
            className="flex flex-col gap-3"
          >
            {operatorQ.isError && (
              <p
                data-testid="operator-refresh-error"
                className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
              >
                {operatorQ.error.message}
              </p>
            )}

            {operatorCards.length === 0 ? (
              <Card className="p-6 text-center">
                <p
                  data-testid="operator-empty"
                  className="text-sm font-medium text-muted-foreground"
                >
                  no human action pending
                </p>
              </Card>
            ) : (
              <ul className="flex flex-col gap-2">
                {operatorCards.map((card) => (
                  <li
                    key={card.issue_id}
                    data-testid={`operator-card-${card.issue_key}`}
                    data-source-type="operator-action"
                  >
                    <OperatorCardView card={card} />
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}

        {showSignals &&
          (signalRows.length === 0 ? (
            <Card
              data-testid="inbox-empty"
              className="p-4 text-sm text-muted-foreground"
            >
              No pending external signals. Webhook and scheduled triggers are
              caught up.
            </Card>
          ) : (
            <ul data-testid="inbox-list" className="flex flex-col gap-2">
              {signalRows.map((r) => (
                <InboxRowItem key={r.id} r={r} />
              ))}
            </ul>
          ))}
      </div>
    </div>
  );
}
