// URL-driven filter contract for the unified Inbox feed. Mirrors
// agents-query.ts: values live in the query string so Signals/Actions are
// deep-linkable and the old /operator route can redirect straight to the
// Actions view.

export type InboxFilter = "all" | "signals" | "actions";

export const INBOX_FILTERS = [
  { value: "all", label: "All" },
  { value: "signals", label: "Signals" },
  { value: "actions", label: "Actions" },
] as const satisfies ReadonlyArray<{ value: InboxFilter; label: string }>;

export function normalizeInboxFilter(
  raw: string | null | undefined,
): InboxFilter {
  const value = (raw ?? "").trim().toLowerCase();
  if (value === "signals" || value === "signal") return "signals";
  if (value === "actions" || value === "action") return "actions";
  return "all";
}

export function inboxFilterPath(filter: InboxFilter): string {
  return filter === "all" ? "/inbox" : `/inbox?filter=${filter}`;
}
