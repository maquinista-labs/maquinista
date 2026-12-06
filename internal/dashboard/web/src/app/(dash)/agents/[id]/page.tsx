// Agent detail page — Server Component. Loads the agent row at
// first paint, renders the three-tab shell below.

import { notFound } from "next/navigation";

import { AgentActions } from "@/components/dash/agent-actions";
import { AgentDetailTabs } from "@/components/dash/agent-detail-tabs";
import { BackendBadge } from "@/components/dash/backend-badge";
import { Composer } from "@/components/dash/composer";
import { RenameAgent } from "@/components/dash/rename-agent";
import { getPool } from "@/lib/db";
import { getAgent } from "@/lib/queries";
import { withVmState } from "@/lib/sandbox";
import { displayName } from "@/lib/utils";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function AgentDetailPage(props: {
  params: Promise<{ id: string }>;
}) {
  const { id } = await props.params;

  let notFoundFlag = false;
  let error: string | null = null;
  let agent: Awaited<ReturnType<typeof getAgent>> = null;
  try {
    const found = await getAgent(getPool(), id);
    agent = found ? (await withVmState([found]))[0] : null;
    if (!agent) notFoundFlag = true;
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  if (notFoundFlag) notFound();

  return (
    <section
      data-testid="agent-detail-page"
      data-agent-id={id}
      className="mx-auto max-w-screen-sm px-4 py-4"
    >
      <header className="mb-3 flex flex-wrap items-center gap-2">
        <h2 data-testid="agent-detail-title" className="text-xl font-semibold">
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
