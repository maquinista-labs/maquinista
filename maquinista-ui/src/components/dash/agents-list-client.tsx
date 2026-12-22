"use client";

import { useEffect, useMemo, useRef, useState } from "react";

import { AgentCard } from "@/components/dash/agent-card";
import { Button } from "@/components/ui/button";
import {
  AGENT_RENDER_CAP,
  AGENT_ROLE_FILTERS,
  AGENT_STATE_FILTERS,
  DEFAULT_AGENT_FILTERS,
  isDefaultAgentView,
} from "@/lib/agents-query";
import { useAgentsInfinite } from "@/lib/infinite";
import { useDashStream } from "@/lib/sse";
import type { AgentListItem, AgentListPage } from "@/lib/types";

function scrollToTop() {
  if (typeof window !== "undefined") {
    window.scrollTo({ top: 0, behavior: "smooth" });
  }
}

// Client-side wrapper around the Server-Component-rendered first page.
// The SSR payload is page 1 only; the rest arrives through the same keyset
// endpoint as the operator scrolls. SSE invalidation refetches the pages
// currently in the cache, never the whole fleet.
export function AgentsListClient({ initial }: { initial: AgentListPage }) {
  const status = useDashStream();

  const [stateFilter, setStateFilter] = useState(DEFAULT_AGENT_FILTERS.state ?? "");
  const [roleFilter, setRoleFilter] = useState(DEFAULT_AGENT_FILTERS.role ?? "");
  const [search, setSearch] = useState("");
  const [debouncedSearch, setDebouncedSearch] = useState("");

  // Keep typing responsive while coalescing the gateway search term.
  useEffect(() => {
    const timer = setTimeout(() => setDebouncedSearch(search.trim()), 250);
    return () => clearTimeout(timer);
  }, [search]);

  const filters = useMemo(
    () => ({
      state: stateFilter,
      role: roleFilter,
      q: debouncedSearch,
    }),
    [stateFilter, roleFilter, debouncedSearch],
  );
  const defaultView = isDefaultAgentView(filters);
  const q = useAgentsInfinite(filters, defaultView ? initial : undefined);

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
    setStateFilter("");
    setRoleFilter("");
    setSearch("");
    setDebouncedSearch("");
  }

  function toggleState(value: string) {
    setStateFilter((current) => (current === value ? "" : value));
  }

  function toggleRole(value: string) {
    setRoleFilter((current) => (current === value ? "" : value));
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
            setDebouncedSearch(search.trim());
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
            placeholder="Search handles…"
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

        <div
          role="group"
          aria-label="Filter by state"
          data-testid="agents-state-filters"
          className="flex flex-wrap items-center gap-1"
        >
          <span className="mr-1 text-xs text-muted-foreground">State</span>
          {AGENT_STATE_FILTERS.map((option) => (
            <Button
              key={option.value}
              type="button"
              size="xs"
              variant={stateFilter === option.value ? "secondary" : "outline"}
              aria-pressed={stateFilter === option.value}
              onClick={() => toggleState(option.value)}
            >
              {option.label}
            </Button>
          ))}
        </div>

        <div
          role="group"
          aria-label="Filter by role"
          data-testid="agents-role-filters"
          className="flex flex-wrap items-center gap-1"
        >
          <span className="mr-1 text-xs text-muted-foreground">Role</span>
          {AGENT_ROLE_FILTERS.map((option) => (
            <Button
              key={option.value}
              type="button"
              size="xs"
              variant={roleFilter === option.value ? "secondary" : "outline"}
              aria-pressed={roleFilter === option.value}
              onClick={() => toggleRole(option.value)}
            >
              {option.label}
            </Button>
          ))}
        </div>

        {defaultView && (
          <p
            data-testid="agents-default-view"
            className="text-xs text-muted-foreground"
          >
            Last 7 days · non-stopped. Search or pick a state to include
            terminated sessions.
          </p>
        )}
      </div>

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

      <div data-testid="agents-list" className="flex flex-col gap-3">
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
