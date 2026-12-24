"use client";

import { useSearchParams } from "next/navigation";

import { useDashStream } from "@/lib/sse";
import {
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from "@/components/ui/tabs";

import { ArtifactPanel } from "@/components/dash/artifact-panel";
import { ConversationView } from "@/components/dash/conversation-view";
import { TranscriptView } from "@/components/dash/transcript-view";
import { VmPanel } from "@/components/dash/vm-panel";
import { WorkspacesCard } from "@/components/dash/workspaces-card";

// The tabbed detail surface for a single agent. useDashStream stays
// mounted so SSE events keep the lists and timeline current.
//
// Chat is the message log (agent_inbox + agent_outbox emissions); Transcript
// is the full model-interaction log (ADR-0032). They are deliberately
// separate views and labeled as such below.
//
// Respects ?tab=... and ?conversation=... — `tab=chat` (the URL
// shape used by the top-level Chats feed) maps to the internal
// "conversation" value. When `conversation=<id>` is present, the
// chat pane shows that thread instead of the agent's cross-
// conversation timeline.
export function AgentDetailTabs({ agentId }: { agentId: string }) {
  useDashStream();

  const params = useSearchParams();
  const rawTab = params.get("tab");
  const conversationId = params.get("conversation");
  const tab = rawTab === "chat" ? "conversation" : rawTab;
  const initial =
    tab === "conversation" ||
    tab === "transcript" ||
    tab === "workspaces" ||
    tab === "vm" ||
    tab === "artifacts"
      ? tab
      : "conversation";

  return (
    <Tabs defaultValue={initial} className="w-full">
      <TabsList
        data-testid="agent-detail-tabs"
        className="grid w-full grid-cols-3 gap-1 group-data-horizontal/tabs:h-auto sm:grid-cols-5"
      >
        <TabsTrigger
          data-testid="tab-conversation"
          value="conversation"
          className="min-h-11 sm:min-h-0"
        >
          Chat
        </TabsTrigger>
        <TabsTrigger
          data-testid="tab-transcript"
          value="transcript"
          className="min-h-11 sm:min-h-0"
        >
          Transcript
        </TabsTrigger>
        <TabsTrigger
          data-testid="tab-workspaces"
          value="workspaces"
          className="min-h-11 sm:min-h-0"
        >
          Workspaces
        </TabsTrigger>
        <TabsTrigger
          data-testid="tab-vm"
          value="vm"
          className="min-h-11 sm:min-h-0"
        >
          VM
        </TabsTrigger>
        <TabsTrigger
          data-testid="tab-artifacts"
          value="artifacts"
          className="min-h-11 sm:min-h-0"
        >
          Artifacts
        </TabsTrigger>
      </TabsList>
      <TabsContent value="conversation">
        <p
          data-testid="conversation-view-label"
          className="mb-2 rounded border border-border/40 bg-muted/30 px-2 py-1 text-[11px] text-muted-foreground"
        >
          Message log — inbox and outbox emissions only. For the full model
          conversation (tool calls/results included), open Transcript.
        </p>
        {conversationId ? (
          <ConversationView conversationId={conversationId} liveAgentId={agentId} />
        ) : (
          <ConversationView agentId={agentId} />
        )}
      </TabsContent>
      <TabsContent value="transcript">
        <p
          data-testid="transcript-view-label"
          className="mb-2 rounded border border-border/40 bg-muted/30 px-2 py-1 text-[11px] text-muted-foreground"
        >
          Model transcript — the captured runner session JSONL, including
          tool calls, results, and non-assistant turns.
        </p>
        <TranscriptView agentId={agentId} />
      </TabsContent>
      <TabsContent value="workspaces">
        <WorkspacesCard agentId={agentId} />
      </TabsContent>
      <TabsContent value="vm">
        <VmPanel agentId={agentId} />
      </TabsContent>
      <TabsContent value="artifacts">
        <ArtifactPanel agentId={agentId} />
      </TabsContent>
    </Tabs>
  );
}
