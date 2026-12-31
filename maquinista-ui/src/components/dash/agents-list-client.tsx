"use client";

import {
  usePathname,
  useRouter,
  useSearchParams,
} from "next/navigation";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";

import {
  AgentCard,
  AgentStatusLegend,
} from "@/components/dash/agent-card";
import { Button } from "@/components/ui/button";
import {
  AGENT_RENDER_CAP,
  AGENT_ROLE_FILTERS,
  AGENT_STATE_FILTERS,
  DEFAULT_AGENT_FILTERS,
  agentFiltersKey,
  isDefaultAgentView,
  normalizeAgentFilters,
} from "@/lib/agents-query";
import { useAgentsInfinite } from "@/lib/infinite";
import { useDashStream } from "@/lib/sse";
import type {
  AgentListFilters,
  AgentListItem,
  AgentListPage,
} from "@/lib/types";

function scrollToTop() {
  if (typeof window !== "undefined") {
    window.scrollTo({ top: 0, behavior: "smooth" });
  }
}

// Client-side wrapper around the Server-Component-rendered first page.
// Filters live in the URL so Fleet Pulse tiles deep-link to a real filtered
// view; the SSR payload is page 1 only and the rest arrives through the same
// keyset endpoint as the operator scrolls. SSE invalidation refetches the
// pages currently in the cache, never the whole fleet.
export function AgentsListClient({
  initial,
  initialFilters,
}: {
  initial: AgentListPage;
  initialFilters: AgentListFilters;
}) {
  const status = useDashStream();
  const router = useRouter();
  const pathname = usePathname();
  const searchParams = useSearchParams();

  const filters = useMemo(
    () =>
      normalizeAgentFilters({
        state: searchParams.get("state") ?? "",
        role: searchParams.get("role") ?? "",
        q: searchParams.get("q") ?? "",
        task_status: searchParams.get("task_status") ?? "",
      }),
    [searchParams],
  );

  const [search, setSearch] = useState(filters.q ?? "");

  // Keep the input in step with back/forward navigation and tile deep-links.
  useEffect(() => {
    setSearch(filters.q ?? "");
  }, [filters.q]);

  const replaceFilters = useCallback(
    (next: AgentListFilters) => {
      const f = normalizeAgentFilters(next);
      const params = new URLSearchParams();
      if (f.state) params.set("state", f.state);
      if (f.role) params.set("role", f.role);
      if (f.q) params.set("q", f.q);
      if (f.task_status) params.set("task_status", f.task_status);
      const query = params.toString();
      router.replace(query ? `${pathname}?${query}` : pathname, {
        scroll: false,
      });
    },
    [pathname, router],
  );

  // Keep typing responsive while coalescing the gateway search term.
  useEffect(() => {
    const term = search.trim();
    if (term === filters.q) return;
    const timer = setTimeout(
      () => replaceFilters({ ...filters, q: term }),
      250,
    );
    return () => clearTimeout(timer);
  }, [search, filters, replaceFilters]);

  const defaultView = isDefaultAgentView(filters);
  // Only hand the SSR payload to TanStack Query when it was fetched for the
  // current URL; a tile deep-link gets a fresh query instead of stale rows.
  const initialForView =
    agentFiltersKey(filters) === agentFiltersKey(initialFilters)
      ? initial
      : undefined;
  const q = useAgentsInfinite(filters, initialForView);

  const rows = useMemo(() => {
    const seen = new Set<string>();
    const out: AgentListItem[] = [];
    for (const page of q.data?.pages ?? []) {
      for (const agent of page.agents ?? []) {
        if (seen.has(agent.id)) continue;
        seen.add(agent.id);
        out.push(agent);
      }
    }
    return out;
  }, [q.data]);

  const total = q.data?.pages[0]?.total ?? rows.length;
  const shown = rows.slice(0, AGENT_RENDER_CAP);
  const atCap = total > AGENT_RENDER_CAP && shown.length >= AGENT_RENDER_CAP;
  const hasNext = Boolean(q.hasNextPage) && shown.length < AGENT_RENDER_CAP;
  const filtering = !defaultView;

  const sentinelRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    const node = sentinelRef.current;
    if (
      !node ||
      !hasNext ||
      q.isFetchingNextPage ||
      typeof IntersectionObserver === "undefined"
    ) {
      return;
    }
    const observer = new IntersectionObserver(
      (entries) => {
        if (entries.some((entry) => entry.isIntersecting)) {
          void q.fetchNextPage();
        }
      },
      { rootMargin: "600px 0px" },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [hasNext, q.isFetchingNextPage, q.fetchNextPage]);

  function clearFilters() {
    setSearch("");
    replaceFilters(DEFAULT_AGENT_FILTERS);
  }

  function toggleState(value: string) {
    replaceFilters({
      ...filters,
      state: filters.state === value ? "" : value,
    });
  }

  function toggleRole(value: string) {
    replaceFilters({
      ...filters,
      role: filters.role === value ? "" : value,
    });
  }

  return (
    <>
      <div
        data-testid="dash-stream-status"
        data-sse-status={status}
        className="sr-only"
      >
        stream: {status}
      </div>

      <div className="mb-3 flex flex-col gap-2">
        <form
          role="search"
          className="flex items-center gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            replaceFilters({ ...filters, q: search.trim() });
          }}
        >
          <label htmlFor="agents-search" className="sr-only">
            Search agents
          </label>
          <input
            id="agents-search"
            data-testid="agents-search"
            type="search"
            inputMode="search"
            placeholder="Search name, ID, or task…"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            className="h-8 min-w-0 flex-1 rounded-lg border border-input bg-background px-2.5 text-sm outline-none focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50"
          />
          {filtering && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              data-testid="agents-reset-filters"
              onClick={clearFilters}
            >
              Reset
            </Button>
          )}
        </form>

        <div className="flex min-w-0 items-center">
          <div
            data-testid="agents-filter-rail"
            className="flex min-w-0 flex-1 items-center gap-1 overflow-x-auto pb-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
          >
            <div
              role="group"
              aria-label="Filter by state"
              data-testid="agents-state-filters"
              className="flex shrink-0 items-center gap-1"
            >
              <span className="mr-1 text-[11px] leading-none text-muted-foreground">
                State
              </span>
              {AGENT_STATE_FILTERS.map((option) => (
                <Button
                  key={option.value}
                  type="button"
                  size="xs"
                  variant={
                    filters.state === option.value ? "secondary" : "outline"
                  }
                  aria-pressed={filters.state === option.value}
                  onClick={() => toggleState(option.value)}
                >
                  {option.label}
                </Button>
              ))}
            </div>

            <span
              aria-hidden
              className="h-4 w-px shrink-0 bg-border/60"
            />

            <div
              role="group"
              aria-label="Filter by role"
              data-testid="agents-role-filters"
              className="flex shrink-0 items-center gap-1"
            >
              <span className="mr-1 text-[11px] leading-none text-muted-foreground">
                Role
              </span>
              {AGENT_ROLE_FILTERS.map((option) => (
                <Button
                  key={option.value}
                  type="button"
                  size="xs"
                  variant={
                    filters.role === option.value ? "secondary" : "outline"
                  }
                  aria-pressed={filters.role === option.value}
                  onClick={() => toggleRole(option.value)}
                >
                  {option.label}
                </Button>
              ))}
            </div>

            {filters.task_status && (
              <span
                data-testid="agents-task-status-filter"
                className="shrink-0 whitespace-nowrap rounded-md border border-border/60 bg-muted/40 px-2 py-1 text-[11px] text-muted-foreground"
              >
                Task status: {filters.task_status.split("_").join(" ")}
              </span>
            )}

            {defaultView && (
              <span
                data-testid="agents-default-view"
                title="Last 7 days · non-stopped. Search or pick a state to include terminated sessions."
                className="shrink-0 whitespace-nowrap text-[11px] text-muted-foreground"
              >
                Last 7 days · non-stopped
              </span>
            )}
          </div>
        </div>
      </div>

      <AgentStatusLegend />

      {q.isError && (
        <p
          data-testid="agents-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {q.error.message}
        </p>
      )}

      {!q.isError && q.isLoading && rows.length === 0 && (
        <p
          data-testid="agents-loading"
          className="py-6 text-center text-sm text-muted-foreground"
        >
          Loading agents…
        </p>
      )}

      {!q.isError && !q.isLoading && rows.length === 0 && (
        <p
          data-testid="agents-empty"
          className="text-sm text-muted-foreground"
        >
          {filtering
            ? "No agents match these filters."
            : "No active agents in the last 7 days. Search or pick a state to include terminated sessions."}
        </p>
      )}

      <div
        data-testid="agents-list"
        className="grid gap-2 sm:gap-3 lg:grid-cols-2 lg:items-start"
      >
        {shown.map((a) => (
          <AgentCard key={a.id} agent={a} />
        ))}
      </div>

      {atCap && (
        <p
          data-testid="agents-cap-footer"
          className="mt-3 rounded-lg border border-border/60 bg-muted/40 p-3 text-center text-sm text-muted-foreground"
        >
          showing {shown.length} of {total} — refine filters
        </p>
      )}

      {hasNext && (
        <>
          <div ref={sentinelRef} data-testid="agents-sentinel" aria-hidden />
          <div className="mt-3 flex justify-center">
            <Button
              type="button"
              variant="outline"
              size="sm"
              data-testid="agents-load-more"
              disabled={q.isFetchingNextPage}
              onClick={() => void q.fetchNextPage()}
            >
              {q.isFetchingNextPage ? "Loading…" : "Load more"}
            </Button>
          </div>
        </>
      )}

      {rows.length > 0 && (
        <div className="mt-4 flex justify-center">
          <Button
            type="button"
            variant="ghost"
            size="sm"
            data-testid="agents-back-to-top"
            onClick={scrollToTop}
          >
            ↑ Back to top
          </Button>
        </div>
      )}
    </>
  );
}
