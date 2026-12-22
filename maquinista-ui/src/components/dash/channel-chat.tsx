"use client";

import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { ConversationView } from "@/components/dash/conversation-view";
import { useDashStream } from "@/lib/sse";
import { displayName } from "@/lib/utils";
import type { AgentListItem, Channel } from "@/lib/types";

export function ChannelChat({
  initialChannel,
  agents,
}: {
  initialChannel: Channel;
  agents: AgentListItem[];
}) {
  useDashStream();
  const queryClient = useQueryClient();
  const slug = initialChannel.slug;
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const [selectedAgent, setSelectedAgent] = useState("");

  const q = useQuery<{ channel: Channel }, Error>({
    queryKey: ["channel", slug],
    initialData: { channel: initialChannel },
    queryFn: async () => {
      const res = await fetch(`/api/channels/${encodeURIComponent(slug)}`, {
        cache: "no-store",
      });
      if (!res.ok) throw new Error(`GET /api/channels/${slug} ${res.status}`);
      return res.json() as Promise<{ channel: Channel }>;
    },
    refetchInterval: 5000,
  });
  const channel = q.data?.channel ?? initialChannel;
  const agentMembers = channel.members.filter((m) => m.member_kind === "agent");
  const memberIds = new Set(agentMembers.map((m) => m.member_id));
  const addableAgents = agents.filter((a) => !memberIds.has(a.id));

  async function mutateChannel(path: string, init: RequestInit, okMsg?: string) {
    try {
      const res = await fetch(
        `/api/channels/${encodeURIComponent(slug)}${path}`,
        init,
      );
      const body = (await res.json().catch(() => ({}))) as {
        channel?: Channel;
        error?: string;
      };
      if (!res.ok) throw new Error(body.error ?? `HTTP ${res.status}`);
      if (body.channel) queryClient.setQueryData(["channel", slug], body);
      queryClient.invalidateQueries({ queryKey: ["channels"] });
      if (okMsg) toast.success(okMsg);
      return body;
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err));
      return null;
    }
  }

  async function send() {
    if (!text.trim() || busy) return;
    setBusy(true);
    try {
      const res = await fetch(
        `/api/channels/${encodeURIComponent(slug)}/messages`,
        {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ text: text.trim() }),
        },
      );
      const body = (await res.json().catch(() => ({}))) as { error?: string };
      if (!res.ok) throw new Error(body.error ?? `HTTP ${res.status}`);
      setText("");
      queryClient.invalidateQueries({
        queryKey: ["conversation", "channel", slug],
      });
      queryClient.invalidateQueries({ queryKey: ["channels"] });
    } catch (err) {
      toast.error(
        `send failed: ${err instanceof Error ? err.message : String(err)}`,
      );
    } finally {
      setBusy(false);
    }
  }

  async function addMember() {
    if (!selectedAgent) return;
    const body = await mutateChannel(
      "/members",
      {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ agent_id: selectedAgent }),
      },
      "agent added",
    );
    if (body) setSelectedAgent("");
  }

  async function removeMember(memberId: string) {
    await mutateChannel(`/members/agent/${encodeURIComponent(memberId)}`, {
      method: "DELETE",
    });
  }

  return (
    <div data-testid="channel-chat" data-channel-slug={slug} className="flex flex-col gap-3">
      <header className="flex flex-col gap-2 border-b border-border/60 pb-3">
        <div className="flex flex-wrap items-center gap-2">
          <h2 data-testid="channel-title" className="text-xl font-semibold">
            <span className="text-muted-foreground">#</span> {channel.name}
          </h2>
          <span className="text-xs text-muted-foreground">@{channel.slug}</span>
          {channel.joined ? (
            <Badge variant="secondary" data-testid="channel-joined-badge">
              Joined
            </Badge>
          ) : (
            <Button
              data-testid="channel-join"
              size="sm"
              variant="outline"
              onClick={() =>
                mutateChannel("/join", { method: "POST" }, "joined channel")
              }
            >
              Join channel
            </Button>
          )}
          {channel.joined && (
            <Button
              data-testid="channel-leave"
              size="sm"
              variant="ghost"
              onClick={() =>
                mutateChannel("/leave", { method: "POST" }, "left channel")
              }
            >
              Leave
            </Button>
          )}
          <div className="ml-auto flex items-center gap-1">
            {addableAgents.length > 0 && (
              <>
                <select
                  data-testid="channel-add-member-select"
                  aria-label="Add agent to channel"
                  className="h-7 rounded-md border border-input bg-background px-2 text-xs"
                  value={selectedAgent}
                  onChange={(e) => setSelectedAgent(e.target.value)}
                >
                  <option value="">Add agent…</option>
                  {addableAgents.map((a) => (
                    <option key={a.id} value={a.id}>
                      {displayName(a)}
                    </option>
                  ))}
                </select>
                <Button
                  data-testid="channel-add-member"
                  size="sm"
                  variant="outline"
                  disabled={!selectedAgent}
                  onClick={() => void addMember()}
                >
                  Add
                </Button>
              </>
            )}
          </div>
        </div>
        {channel.description && (
          <p className="text-sm text-muted-foreground">
            {channel.description}
          </p>
        )}
        <div
          data-testid="channel-members"
          className="flex flex-wrap items-center gap-1.5 text-xs"
        >
          <span className="text-muted-foreground">Members:</span>
          {channel.members.map((m) => (
            <span
              key={`${m.member_kind}-${m.member_id}`}
              className="inline-flex items-center gap-1 rounded-full border border-border/60 px-2 py-0.5"
            >
              {m.member_kind === "agent" && (
                <span className="text-[9px] font-semibold uppercase text-muted-foreground">
                  APP
                </span>
              )}
              {m.display_name}
              {m.member_kind === "agent" && (
                <button
                  type="button"
                  aria-label={`Remove ${m.display_name}`}
                  className="ml-0.5 text-muted-foreground hover:text-destructive"
                  onClick={() => void removeMember(m.member_id)}
                >
                  ×
                </button>
              )}
            </span>
          ))}
        </div>
      </header>

      <ConversationView
        channelId={slug}
        liveAgentId={agentMembers[0]?.member_id}
      />

      <div
        data-testid="channel-composer"
        className="sticky bottom-0 border-t border-border/60 bg-background/95 p-2 backdrop-blur"
        style={{ paddingBottom: "calc(env(safe-area-inset-bottom) + 0.5rem)" }}
      >
        <form
          className="flex items-end gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            void send();
          }}
        >
          <textarea
            data-testid="channel-composer-input"
            className="flex-1 resize-none rounded-md border border-input bg-background px-3 py-2 text-sm outline-none focus:ring-2 focus:ring-ring"
            placeholder={`Message #${channel.name}`}
            rows={1}
            value={text}
            onChange={(e) => setText(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey) {
                e.preventDefault();
                void send();
              }
            }}
            disabled={busy}
          />
          <Button
            type="submit"
            data-testid="channel-composer-send"
            size="sm"
            disabled={busy || !text.trim()}
          >
            Send
          </Button>
        </form>
      </div>
    </div>
  );
}
