// Agent detail page — Server Component. Loads the agent through the router
// at first paint, renders the three-tab shell below.

import { notFound } from "next/navigation";

import { AgentActions } from "@/components/dash/agent-actions";
import { AgentDetailTabs } from "@/components/dash/agent-detail-tabs";
import { BackendBadge } from "@/components/dash/backend-badge";
import { Composer } from "@/components/dash/composer";
import { RenameAgent } from "@/components/dash/rename-agent";
import { serverFetch } from "@/lib/server-api";
import type { AgentListItem } from "@/lib/types";
import { displayName } from "@/lib/utils";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function AgentDetailPage(props: {
  params: Promise<{ id: string }>;
}) {
  const { id } = await props.params;

  let notFoundFlag = false;
  let error: string | null = null;
  let agent: AgentListItem | null = null;
  try {
    const res = await serverFetch(
      `/api/agents/${encodeURIComponent(id)}`,
    );
    if (res.status === 404) {
      notFoundFlag = true;
    } else if (!res.ok) {
      const body = await res.text().catch(() => "");
      throw new Error(
        `GET /api/agents/${id} ${res.status}${body ? `: ${body.slice(0, 200)}` : ""}`,
      );
    } else {
      const body = (await res.json()) as { agent: AgentListItem };
      agent = body.agent ?? null;
      if (!agent) notFoundFlag = true;
    }
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  if (notFoundFlag) notFound();

  return (
    <section
      data-testid="agent-detail-page"
      data-agent-id={id}
      className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-4xl"
    >
      <header className="mb-3 flex flex-wrap items-center gap-2">
        <h2 data-testid="agent-detail-title" className="text-title font-semibold sm:text-display">
          {agent ? displayName(agent) : id}
        </h2>
        {agent && (
          <RenameAgent agentId={id} currentHandle={agent.handle} />
        )}
        {agent && (
          <span
            data-testid="agent-detail-runner"
            className="text-xs text-muted-foreground"
          >
            {agent.runner !== "vm" && agent.runner}
            {agent.runner !== "vm" && agent.model ? ` · ${agent.model}` : ""}
          </span>
        )}
        {agent && (
          <BackendBadge
            runner={agent.runner}
            vm={agent.vm}
            size="lg"
          />
        )}
        <div className="ml-auto">
          <AgentActions agentId={id} />
        </div>
      </header>

      {error && (
        <p
          data-testid="agent-detail-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {error}
        </p>
      )}

      {!error && (
        <>
          <AgentDetailTabs agentId={id} />
          <Composer agentId={id} />
        </>
      )}
    </section>
  );
}
