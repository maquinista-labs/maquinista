// Channels index — Server Component. Loads channels + agents through the
// router at first paint; the client component handles creation and live SSE.

import { ChannelsClient } from "@/components/dash/channels-client";
import { ChatDirectory } from "@/components/dash/chat-directory";
import { FetchErrorNotice } from "@/components/dash/server-offline";
import { serverGetJSON } from "@/lib/server-api";
import type { AgentListItem, Channel } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function ChannelsPage() {
  let channels: Channel[] = [];
  let agents: AgentListItem[] = [];
  let error: string | null = null;
  try {
    const [channelBody, agentBody] = await Promise.all([
      serverGetJSON<{ channels: Channel[] }>("/api/channels"),
      serverGetJSON<{ agents: AgentListItem[] }>("/api/agents"),
    ]);
    channels = channelBody.channels ?? [];
    agents = agentBody.agents ?? [];
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  return (
    <section className="mx-auto w-full min-w-0 max-w-screen-md overflow-x-clip px-4 py-4 sm:py-6 lg:max-w-5xl">
      {error ? (
        <FetchErrorNotice testId="channels-error" detail={error} />
      ) : (
        <div className="grid min-w-0 gap-4 md:grid-cols-[210px_minmax(0,1fr)]">
          <ChatDirectory channels={channels} agents={agents} />
          <div className="min-w-0">
            <ChannelsClient initialChannels={channels} agents={agents} />
          </div>
        </div>
      )}
    </section>
  );
}
