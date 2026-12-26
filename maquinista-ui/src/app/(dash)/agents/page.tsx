// Agents page — Server Component. Reads the list through the router at
// first paint (zero database credentials in this slice). Hands the SSR
// payload off to AgentsListClient which attaches TanStack Query + SSE for
// live updates.

import { AgentsListClient } from "@/components/dash/agents-list-client";
import { FleetPulse } from "@/components/dash/fleet-pulse";
import { SandboxCard } from "@/components/dash/sandbox-card";
import { SpawnAgent } from "@/components/dash/spawn-agent";
import { SystemHealthCard } from "@/components/dash/system-health-card";
import {
  buildAgentsPath,
  normalizeAgentFilters,
} from "@/lib/agents-query";
import { serverGetJSON } from "@/lib/server-api";
import type {
  AgentListFilters,
  AgentListPage,
  FleetPulse as FleetPulseCounts,
} from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

type SearchParams = Record<string, string | string[] | undefined>;

function first(value: string | string[] | undefined): string {
  return Array.isArray(value) ? (value[0] ?? "") : (value ?? "");
}

// Filters live in the URL so a Fleet Pulse tile is a real deep-link: the
// Server Component fetches page 1 for the same query the client shows.
function filtersFromSearchParams(params: SearchParams): AgentListFilters {
  return normalizeAgentFilters({
    state: first(params.state),
    role: first(params.role),
    q: first(params.q),
    task_status: first(params.task_status),
  });
}

export default async function AgentsPage({
  searchParams,
}: {
  searchParams: Promise<SearchParams>;
}) {
  const filters = filtersFromSearchParams(await searchParams);
  let agents: AgentListPage = { agents: [], total: 0, next_cursor: null };
  let fleet: FleetPulseCounts | undefined;
  let error: string | null = null;
  try {
    const [agentsBody, fleetBody] = await Promise.all([
      serverGetJSON<AgentListPage>(buildAgentsPath(filters)),
      serverGetJSON<FleetPulseCounts>("/api/fleet"),
    ]);
    agents = {
      agents: agentsBody.agents ?? [],
      total: agentsBody.total ?? agentsBody.agents?.length ?? 0,
      next_cursor: agentsBody.next_cursor ?? agentsBody.nextCursor ?? null,
    };
    fleet = fleetBody;
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  return (
    <section className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-6xl">
      <header className="mb-2 flex items-center gap-2 sm:mb-3">
        <h2 className="text-title font-semibold">Agents</h2>
        <div className="ml-auto">
          <SpawnAgent />
        </div>
      </header>

      {error && (
        <p
          data-testid="agents-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {error}
        </p>
      )}

      {!error && (
        <>
          <FleetPulse initial={fleet} />
          <AgentsListClient initial={agents} initialFilters={filters} />
          <SandboxCard />
          <SystemHealthCard />
        </>
      )}
    </section>
  );
}
