"use client";

import {
  useInfiniteQuery,
  type QueryKey,
} from "@tanstack/react-query";

import {
  agentFiltersKey,
  buildAgentsPath,
  normalizeAgentFilters,
} from "@/lib/agents-query";
import type {
  AgentListFilters,
  AgentListPage,
  InboxRow,
  OutboxRow,
} from "@/lib/types";

type Page<T> = { rows: T[]; nextCursor: string | null };

async function fetchPage<T>(
  url: string,
  cursor: string | undefined,
): Promise<Page<T>> {
  const u = new URL(url, window.location.origin);
  if (cursor) u.searchParams.set("before", cursor);
  const res = await fetch(u.toString(), { cache: "no-store" });
  if (!res.ok) throw new Error(`GET ${u.pathname} ${res.status}`);
  return (await res.json()) as Page<T>;
}

export function useInbox(agentId: string) {
  return useInfiniteQuery<Page<InboxRow>, Error>({
    queryKey: ["inbox", agentId] as QueryKey,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) =>
      fetchPage<InboxRow>(
        `/api/agents/${encodeURIComponent(agentId)}/inbox?limit=50`,
        pageParam as string | undefined,
      ),
    getNextPageParam: (last) => last.nextCursor ?? undefined,
  });
}

export function useOutbox(agentId: string) {
  return useInfiniteQuery<Page<OutboxRow>, Error>({
    queryKey: ["outbox", agentId] as QueryKey,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) =>
      fetchPage<OutboxRow>(
        `/api/agents/${encodeURIComponent(agentId)}/outbox?limit=50`,
        pageParam as string | undefined,
      ),
    getNextPageParam: (last) => last.nextCursor ?? undefined,
  });
}

// fetchAgentsPage normalizes the two cursor spellings the gateway emits;
// everything else is already in the ADR-0029 page shape.
async function fetchAgentsPage(
  filters: AgentListFilters,
  cursor: string | undefined,
): Promise<AgentListPage> {
  const res = await fetch(buildAgentsPath(filters, cursor), {
    cache: "no-store",
  });
  if (!res.ok) throw new Error(`GET /api/agents ${res.status}`);
  const body = (await res.json()) as AgentListPage;
  return {
    agents: body.agents ?? [],
    next_cursor: body.next_cursor ?? body.nextCursor ?? null,
    total: body.total ?? body.agents?.length ?? 0,
  };
}

export function useAgentsInfinite(
  filters: AgentListFilters,
  initial?: AgentListPage,
) {
  const normalized = normalizeAgentFilters(filters);
  return useInfiniteQuery<AgentListPage, Error>({
    queryKey: ["agents", "infinite", agentFiltersKey(normalized)] as QueryKey,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) =>
      fetchAgentsPage(normalized, pageParam as string | undefined),
    getNextPageParam: (last) =>
      last.next_cursor ?? last.nextCursor ?? undefined,
    initialData: initial
      ? { pages: [initial], pageParams: [undefined] }
      : undefined,
    staleTime: 30_000,
  });
}
