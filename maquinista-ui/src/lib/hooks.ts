"use client";

import { useQuery } from "@tanstack/react-query";

async function fetchInboxCount(): Promise<number> {
  const res = await fetch("/api/inbox/count", { cache: "no-store" });
  if (!res.ok) throw new Error(`GET /api/inbox/count ${res.status}`);
  const body = (await res.json()) as { count: number };
  return body.count;
}

// useInboxCount returns the number of actionable external signals — the
// exact same dataset the /inbox page lists (scheduled/webhook rows in
// pending, processing, failed, or dead). Agent mail queued to agents is a
// separate count on the Agents page (FleetPulse), not this badge.
// Query key ["inbox","count"] is invalidated by useDashStream when
// agent_inbox_new fires. The trigger also fires on status updates, so the
// 5s poll is a fallback for missed/throttled notifications and keeps the
// badge fresh without waiting for an SSE reconnect.
export function useInboxCount(initialCount?: number) {
  return useQuery({
    queryKey: ["inbox", "count"],
    queryFn: fetchInboxCount,
    initialData: initialCount,
    staleTime: 5_000,
    refetchInterval: 5_000,
  });
}
