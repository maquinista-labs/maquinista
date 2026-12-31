"use client";

import { useQuery } from "@tanstack/react-query";
import { ExternalLinkIcon, ListTodo } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Card } from "@/components/ui/card";
import type { OperatorCard } from "@/lib/types";

// operatorAge renders the age of a queue anchor in a compact operator-facing
// form: "just now", "42m", "7h", "3d". Exported for unit tests.
export function operatorAge(
  iso: string | null | undefined,
  now = Date.now(),
): string {
  if (!iso) return "unknown";
  const ms = new Date(iso).getTime();
  if (!Number.isFinite(ms)) return "unknown";
  const sec = Math.max(0, Math.floor((now - ms) / 1000));
  if (sec < 60) return "just now";
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m`;
  const hr = Math.floor(min / 60);
  if (hr < 24) return `${hr}h`;
  return `${Math.floor(hr / 24)}d`;
}

export function OperatorPageClient({
  initial,
}: {
  initial: OperatorCard[];
}) {
  const q = useQuery<OperatorCard[], Error>({
    queryKey: ["operator"],
    queryFn: async () => {
      const res = await fetch("/api/operator", { cache: "no-store" });
      if (!res.ok) throw new Error(`GET /api/operator ${res.status}`);
      const body = (await res.json()) as { cards: OperatorCard[] };
      return body.cards;
    },
    initialData: initial,
    // The watcher writes operator_queue_state without a NOTIFY trigger, so
    // poll the mirror while the page is open rather than inventing an SSE
    // signal. A reload always reads the current ledger.
    refetchInterval: 30_000,
    staleTime: 15_000,
  });

  const cards = q.data ?? initial;

  return (
    <div data-testid="operator-page" className="flex flex-col gap-3">
      {q.isError && (
        <p
          data-testid="operator-refresh-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {q.error.message}
        </p>
      )}

      {cards.length === 0 ? (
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
          {cards.map((card) => (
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
  );
}

export function OperatorCardView({ card }: { card: OperatorCard }) {
  const title = card.title.trim() || card.issue_key;
  const href = card.url || undefined;

  return (
    <Card className="p-3">
      <div className="flex items-start gap-2">
        <a
          href={href}
          target="_blank"
          rel="noreferrer noopener"
          data-testid={`operator-key-${card.issue_key}`}
          className="inline-flex min-h-11 min-w-11 shrink-0 items-center sm:min-h-0 sm:min-w-0"
          aria-label={`Open ${card.issue_key} in Linear`}
        >
          <Badge variant="secondary" className="font-mono">
            {card.issue_key || card.issue_id}
          </Badge>
        </a>

        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap gap-1">
            <Badge
              variant="outline"
              data-testid={`operator-source-${card.issue_key}`}
              data-source-type="operator-action"
              className="gap-1 border-primary/40 bg-primary/10 text-[10px] uppercase tracking-wide text-primary"
            >
              <ListTodo className="h-3 w-3" aria-hidden />
              Action
            </Badge>
            {card.labels.map((label) => (
              <Badge
                key={label}
                variant={label === "operator" ? "default" : "destructive"}
                className="text-[10px] uppercase tracking-wide"
                data-testid={`operator-label-${card.issue_key}-${label}`}
              >
                {label}
              </Badge>
            ))}
          </div>
          <a
            href={href}
            target="_blank"
            rel="noreferrer noopener"
            data-testid={`operator-title-${card.issue_key}`}
            className="inline-flex min-h-11 items-center gap-1 font-medium hover:underline sm:min-h-0"
          >
            <span className="line-clamp-2">{title}</span>
            <ExternalLinkIcon className="h-3 w-3 shrink-0" aria-hidden />
          </a>

          <div className="mt-1 flex flex-wrap gap-x-3 gap-y-1 text-xs text-muted-foreground">
            <span data-testid={`operator-age-${card.issue_key}`}>
              age {operatorAge(card.queued_at)}
            </span>
            <span data-testid={`operator-event-${card.issue_key}`}>
              last event: {card.last_event} ·{" "}
              {operatorAge(card.last_event_at)} ago
            </span>
            {card.board_state && <span>state: {card.board_state}</span>}
          </div>
        </div>
      </div>
    </Card>
  );
}
