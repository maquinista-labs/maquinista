// Agents page — Server Component. Reads the list through the router at
// first paint (zero database credentials in this slice). Hands the SSR
// payload off to AgentsListClient which attaches TanStack Query + SSE for
// live updates.

import { AgentsListClient } from "@/components/dash/agents-list-client";
import { KpiStrip } from "@/components/dash/kpi-strip";
import { SandboxCard } from "@/components/dash/sandbox-card";
import { SpawnAgent } from "@/components/dash/spawn-agent";
import { SystemHealthCard } from "@/components/dash/system-health-card";
import { serverGetJSON } from "@/lib/server-api";
import type { AgentListItem, KPIs } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function AgentsPage() {
  let agents: AgentListItem[] = [];
  let kpis: KPIs | undefined;
  let error: string | null = null;
  try {
    const [agentsBody, kpiBody] = await Promise.all([
      serverGetJSON<{ agents: AgentListItem[] }>("/api/agents"),
      serverGetJSON<KPIs>("/api/kpis"),
    ]);
    agents = agentsBody.agents ?? [];
    kpis = kpiBody;
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  return (
    <section className="mx-auto max-w-screen-sm px-4 py-6">
      <header className="mb-3 flex items-center gap-2">
        <h2 className="text-xl font-semibold">Agents</h2>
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
          <KpiStrip initial={kpis} />
          <AgentsListClient initial={agents} />
          <SandboxCard />
          <SystemHealthCard />
        </>
      )}
    </section>
  );
}
