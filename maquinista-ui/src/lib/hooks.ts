"use client";

import { useQuery } from "@tanstack/react-query";

async function fetchInboxCount(): Promise<number> {
  const [inboxRes, operatorRes] = await Promise.all([
    fetch("/api/inbox/count", { cache: "no-store" }),
    fetch("/api/operator", { cache: "no-store" }),
  ]);
  if (!inboxRes.ok) throw new Error(`GET /api/inbox/count ${inboxRes.status}`);
  if (!operatorRes.ok) throw new Error(`GET /api/operator ${operatorRes.status}`);
  const [inboxBody, operatorBody] = await Promise.all([
    inboxRes.json() as Promise<{ count?: number }>,
    operatorRes.json() as Promise<{ cards?: unknown[] }>,
  ]);
  const signals = typeof inboxBody.count === "number" ? inboxBody.count : 0;
  const actions = Array.isArray(operatorBody.cards)
    ? operatorBody.cards.length
    : 0;
  return signals + actions;
}

// useInboxCount returns the unified Inbox badge: actionable external signals
// (scheduled/webhook rows in pending, processing, failed, or dead) plus the
// operator action cards the Inbox Actions filter lists. Agent mail queued to
// agents is a separate count on the Agents page (FleetPulse), not this badge.
// Query key ["inbox","count"] is invalidated by useDashStream when
// agent_inbox_new fires. The trigger also fires on status updates, so the
// 5s poll is a fallback for missed/throttled notifications and keeps the
// badge fresh without waiting for an SSE reconnect.
export function useInboxCount(initialCount?: number) {
  return useQuery({
    queryKey: ["inbox", "count"],
    queryFn: fetchInboxCount,
    initialData: initialCount,
    // The layout hydrates only the signal half of the count, so treat it as
    // stale immediately and fetch the combined signals+actions total on mount.
    initialDataUpdatedAt: initialCount === undefined ? undefined : 0,
    staleTime: 5_000,
    refetchInterval: 5_000,
  });
}
