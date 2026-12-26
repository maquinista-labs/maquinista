// Agent DM page — Server Component. Promotes the per-agent timeline into the
// chat surface, reusing the existing agent inbox/outbox endpoints.

import { notFound } from "next/navigation";

import { ChatDirectory } from "@/components/dash/chat-directory";
import { DmChat } from "@/components/dash/dm-chat";
import { serverFetch, serverGetJSON } from "@/lib/server-api";
import type { AgentListItem, Channel } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function DmPage(props: {
  params: Promise<{ id: string }>;
}) {
  const { id } = await props.params;

  let agent: AgentListItem | null = null;
  let error: string | null = null;
  try {
    const res = await serverFetch(`/api/agents/${encodeURIComponent(id)}`);
    if (res.status === 404) {
      notFound();
    } else if (!res.ok) {
      const body = await res.text().catch(() => "");
      throw new Error(
        `GET /api/agents/${id} ${res.status}${body ? `: ${body.slice(0, 200)}` : ""}`,
      );
    } else {
      const body = (await res.json()) as { agent: AgentListItem };
      agent = body.agent ?? null;
      if (!agent) notFound();
    }
  } catch (err) {
    if (err && typeof err === "object" && "digest" in err) throw err;
    error = err instanceof Error ? err.message : String(err);
  }

  let channels: Channel[] = [];
  let agents: AgentListItem[] = [];
  try {
    const [channelBody, agentBody] = await Promise.all([
      serverGetJSON<{ channels: Channel[] }>("/api/channels"),
      serverGetJSON<{ agents: AgentListItem[] }>("/api/agents"),
    ]);
    channels = channelBody.channels ?? [];
    agents = agentBody.agents ?? [];
  } catch {
    // Sidebar is best-effort; the DM itself still renders.
  }

  if (!agent) {
    return (
      <section className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-5xl">
        <p
          data-testid="dm-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {error ?? "Agent not found"}
        </p>
      </section>
    );
  }

  return (
    <section className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-5xl">
      <div className="grid gap-4 md:grid-cols-[210px_1fr]">
        <ChatDirectory channels={channels} agents={agents} />
        <DmChat agent={agent} />
      </div>
    </section>
  );
}
