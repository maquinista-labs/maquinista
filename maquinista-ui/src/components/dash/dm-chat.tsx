"use client";

import Link from "next/link";

import { Composer } from "@/components/dash/composer";
import { ConversationView } from "@/components/dash/conversation-view";
import { Badge } from "@/components/ui/badge";
import { useDashStream } from "@/lib/sse";
import { displayName } from "@/lib/utils";
import type { AgentListItem } from "@/lib/types";

// DM chat surface (ADR-0012 F-2): the per-agent timeline promoted into a
// chat-like view. It reads/writes the same agent_inbox / agent_outbox rows
// through the existing agent endpoints — no parallel message store.
export function DmChat({ agent }: { agent: AgentListItem }) {
  useDashStream();
  return (
    <div data-testid="dm-chat" data-agent-id={agent.id} className="flex flex-col gap-3">
      <header className="flex flex-wrap items-center gap-2 border-b border-border/60 pb-3">
        <h2 data-testid="dm-title" className="text-xl font-semibold">
          {displayName(agent)}
        </h2>
        <Badge variant="outline" className="text-[10px] uppercase">
          APP
        </Badge>
        <span className="text-xs text-muted-foreground">
          {agent.status}
          {agent.handle ? ` · @${agent.handle}` : ""}
        </span>
        <Link
          href={`/agents/${encodeURIComponent(agent.id)}`}
          className="ml-auto text-xs text-muted-foreground underline-offset-2 hover:underline"
        >
          Run details
        </Link>
      </header>
      <ConversationView agentId={agent.id} liveAgentId={agent.id} />
      <Composer agentId={agent.id} />
    </div>
  );
}
