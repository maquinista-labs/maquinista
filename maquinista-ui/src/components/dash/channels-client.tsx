"use client";

import { useState } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { useDashStream } from "@/lib/sse";
import { displayName } from "@/lib/utils";
import type { AgentListItem, Channel } from "@/lib/types";

export function ChannelsClient({
  initialChannels,
  agents,
}: {
  initialChannels: Channel[];
  agents: AgentListItem[];
}) {
  useDashStream();
  const router = useRouter();
  const queryClient = useQueryClient();
  const q = useQuery<{ channels: Channel[] }, Error>({
    queryKey: ["channels"],
    initialData: { channels: initialChannels },
    queryFn: async () => {
      const res = await fetch("/api/channels", { cache: "no-store" });
      if (!res.ok) throw new Error(`GET /api/channels ${res.status}`);
      return res.json() as Promise<{ channels: Channel[] }>;
    },
    refetchInterval: 5000,
  });
  const channels = q.data?.channels ?? initialChannels;
  const [creating, setCreating] = useState(false);
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [selected, setSelected] = useState<string[]>(
    agents.map((a) => a.id),
  );
  const [busy, setBusy] = useState(false);

  function toggleAgent(id: string) {
    setSelected((prev) =>
      prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id],
    );
  }

  async function createChannel(e: React.FormEvent) {
    e.preventDefault();
    if (!name.trim() || busy) return;
    setBusy(true);
    try {
      const res = await fetch("/api/channels", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          name: name.trim(),
          description: description.trim(),
          agent_ids: selected,
        }),
      });
      const body = (await res.json().catch(() => ({}))) as {
        channel?: Channel;
        error?: string;
      };
      if (!res.ok || !body.channel) {
        throw new Error(body.error ?? `HTTP ${res.status}`);
      }
      queryClient.setQueryData<{ channels: Channel[] }>(
        ["channels"],
        { channels: [body.channel, ...channels] },
      );
      queryClient.invalidateQueries({ queryKey: ["channels"] });
      setCreating(false);
      setName("");
      setDescription("");
      router.push(`/channels/${encodeURIComponent(body.channel.slug)}`);
    } catch (err) {
      toast.error(
        `create channel failed: ${err instanceof Error ? err.message : String(err)}`,
      );
    } finally {
      setBusy(false);
    }
  }

  return (
    <div data-testid="channels-page" className="flex flex-col gap-4">
      <div className="flex items-center gap-2">
        <div>
          <h2 className="text-xl font-semibold">Channels</h2>
          <p className="text-sm text-muted-foreground">
            Shared rooms where people and agents read the same inbox/outbox.
          </p>
        </div>
        <Button
          data-testid="channel-create-trigger"
          className="ml-auto"
          size="sm"
          onClick={() => setCreating((v) => !v)}
        >
          {creating ? "Cancel" : "New channel"}
        </Button>
      </div>

      {creating && (
        <Card className="p-4" data-testid="channel-create-form">
          <form className="flex flex-col gap-3" onSubmit={createChannel}>
            <label className="flex flex-col gap-1 text-sm">
              <span className="font-medium">Name</span>
              <input
                data-testid="channel-name-input"
                className="rounded-md border border-input bg-background px-3 py-2 outline-none focus:ring-2 focus:ring-ring"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="e.g. general"
                autoFocus
              />
            </label>
            <label className="flex flex-col gap-1 text-sm">
              <span className="font-medium">Description</span>
              <input
                data-testid="channel-description-input"
                className="rounded-md border border-input bg-background px-3 py-2 outline-none focus:ring-2 focus:ring-ring"
                value={description}
                onChange={(e) => setDescription(e.target.value)}
                placeholder="What this channel is for"
              />
            </label>
            <fieldset className="flex flex-col gap-1 text-sm">
              <legend className="mb-1 font-medium">Agent members</legend>
              {agents.length === 0 && (
                <p className="text-xs text-muted-foreground">
                  No agents yet — create the channel and add agents later.
                </p>
              )}
              <div className="flex flex-wrap gap-2">
                {agents.map((a) => (
                  <label
                    key={a.id}
                    className="flex items-center gap-1.5 rounded-md border border-border/60 px-2 py-1 text-xs"
                  >
                    <input
                      type="checkbox"
                      data-testid={`channel-agent-${a.id}`}
                      checked={selected.includes(a.id)}
                      onChange={() => toggleAgent(a.id)}
                    />
                    {displayName(a)}
                  </label>
                ))}
              </div>
            </fieldset>
            <div className="flex justify-end">
              <Button
                type="submit"
                data-testid="channel-create-submit"
                disabled={busy || !name.trim()}
                size="sm"
              >
                {busy ? "Creating…" : "Create channel"}
              </Button>
            </div>
          </form>
        </Card>
      )}

      {channels.length === 0 ? (
        <Card
          data-testid="channels-empty"
          className="p-4 text-sm text-muted-foreground"
        >
          No channels yet. Create one to start a shared conversation with
          agents.
        </Card>
      ) : (
        <ul data-testid="channels-list" className="flex flex-col gap-2">
          {channels.map((ch) => (
            <li key={ch.id}>
              <Link
                href={`/channels/${encodeURIComponent(ch.slug)}`}
                data-testid={`channel-card-${ch.slug}`}
                className="block"
              >
                <Card className="p-3 transition-colors hover:bg-accent/40">
                  <div className="flex items-center gap-2">
                    <span className="text-muted-foreground">#</span>
                    <span className="font-medium">{ch.name}</span>
                    <Badge variant="outline" className="text-[10px]">
                      {ch.member_count} member
                      {ch.member_count === 1 ? "" : "s"}
                    </Badge>
                    <span className="ml-auto text-xs text-muted-foreground">
                      @{ch.slug}
                    </span>
                  </div>
                  {ch.description && (
                    <p className="mt-1 text-sm text-muted-foreground">
                      {ch.description}
                    </p>
                  )}
                </Card>
              </Link>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}
