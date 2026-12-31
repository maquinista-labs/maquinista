// Channel chat page — Server Component. Resolves a channel by slug (or id)
// through the gateway, then renders the shared chat surface + directory.

import { notFound } from "next/navigation";

import { ChannelChat } from "@/components/dash/channel-chat";
import { ChatDirectory } from "@/components/dash/chat-directory";
import { FetchErrorNotice } from "@/components/dash/server-offline";
import { serverFetch, serverGetJSON } from "@/lib/server-api";
import type { AgentListItem, Channel } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function ChannelPage(props: {
  params: Promise<{ slug: string }>;
}) {
  const { slug } = await props.params;

  let channel: Channel | null = null;
  let error: string | null = null;
  try {
    const res = await serverFetch(
      `/api/channels/${encodeURIComponent(slug)}`,
    );
    if (res.status === 404) {
      notFound();
    } else if (!res.ok) {
      const body = await res.text().catch(() => "");
      throw new Error(
        `GET /api/channels/${slug} ${res.status}${body ? `: ${body.slice(0, 200)}` : ""}`,
      );
    } else {
      const body = (await res.json()) as { channel: Channel };
      channel = body.channel ?? null;
      if (!channel) notFound();
    }
  } catch (err) {
    // Next's notFound() throws a control-flow error; let it bubble.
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
    // Sidebar failures should not hide the channel itself.
  }

  if (!channel) {
    return (
      <section className="mx-auto w-full min-w-0 max-w-screen-md overflow-x-clip px-4 py-4 sm:py-6 lg:max-w-5xl">
        <FetchErrorNotice
          testId="channel-error"
          detail={error ?? "Channel not found"}
        />
      </section>
    );
  }

  return (
    <section className="mx-auto w-full min-w-0 max-w-screen-md overflow-x-clip px-4 py-4 sm:py-6 lg:max-w-5xl">
      <div className="grid min-w-0 gap-4 md:grid-cols-[210px_minmax(0,1fr)]">
        <ChatDirectory channels={channels} agents={agents} />
        <div className="min-w-0">
          <ChannelChat initialChannel={channel} agents={agents} />
        </div>
      </div>
    </section>
  );
}
