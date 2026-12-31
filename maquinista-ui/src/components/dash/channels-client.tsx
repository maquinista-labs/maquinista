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

// A failed create is the operator's only signal when the deployed slices
// drift (an older gateway without POST /channels, or a read-only router
// token). Name those cases instead of leaving a bare HTTP code.
function createFailureHint(status: number): string {
  if (status === 404 || status === 405) {
    return " (gateway does not expose POST /channels; redeploy the gateway)";
  }
  if (status === 401 || status === 403) {
    return " (session expired or router token lacks dashboard:act)";
  }
  return "";
}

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
  const [createError, setCreateError] = useState<string | null>(null);

  function toggleAgent(id: string) {
    setSelected((prev) =>
      prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id],
    );
  }

  async function createChannel(e: React.FormEvent) {
    e.preventDefault();
    if (!name.trim() || busy) return;
    setBusy(true);
    setCreateError(null);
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
      const raw = await res.text();
      let body: { channel?: Channel; error?: string } = {};
      if (raw.trim()) {
        try {
          body = JSON.parse(raw) as { channel?: Channel; error?: string };
        } catch {
          body = {};
        }
      }
      if (!res.ok || !body.channel) {
        const detail =
          body.error ??
          (raw.trim() ? raw.trim().slice(0, 200) : "empty response body");
        throw new Error(
          `HTTP ${res.status}: ${detail}${createFailureHint(res.status)}`,
        );
      }
      const created = body.channel;
      queryClient.setQueryData<{ channels: Channel[] }>(
        ["channels"],
        { channels: [created, ...channels] },
      );
      queryClient.invalidateQueries({ queryKey: ["channels"] });
      setCreating(false);
      setName("");
      setDescription("");
      router.push(`/channels/${encodeURIComponent(created.slug)}`);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      setCreateError(message);
      toast.error(`create channel failed: ${message}`);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div data-testid="channels-page" className="flex min-w-0 flex-col gap-4">
      <div className="flex min-w-0 items-start gap-2">
        <div className="min-w-0">
          <h2 className="truncate text-xl font-semibold">Channels</h2>
          <p className="text-sm text-muted-foreground">
            Shared rooms where people and agents read the same inbox/outbox.
          </p>
        </div>
        <Button
          data-testid="channel-create-trigger"
          className="ml-auto shrink-0"
          size="sm"
          onClick={() => {
            setCreating((v) => !v);
            setCreateError(null);
          }}
        >
          {creating ? "Cancel" : "New channel"}
        </Button>
      </div>

      {creating && (
        <Card className="min-w-0 p-4" data-testid="channel-create-form">
          <form className="flex min-w-0 flex-col gap-3" onSubmit={createChannel}>
            {createError && (
              <p
                role="alert"
                data-testid="channel-create-error"
                className="min-w-0 break-words rounded-md border border-status-danger/40 bg-status-danger/10 px-3 py-2 text-sm text-status-danger"
              >
                Create failed: {createError}
              </p>
            )}
            <label className="flex flex-col gap-1 text-sm">
              <span className="font-medium">Name</span>
              <input
                data-testid="channel-name-input"
                className="w-full min-w-0 rounded-md border border-input bg-background px-3 py-2 outline-none focus:ring-2 focus:ring-ring"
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
                className="w-full min-w-0 rounded-md border border-input bg-background px-3 py-2 outline-none focus:ring-2 focus:ring-ring"
                value={description}
                onChange={(e) => setDescription(e.target.value)}
                placeholder="What this channel is for"
              />
            </label>
            <fieldset className="flex min-w-0 flex-col gap-1 text-sm">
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
                    className="flex min-w-0 max-w-full items-center gap-1.5 rounded-md border border-border/60 px-2 py-1 text-xs"
                  >
                    <input
                      type="checkbox"
                      data-testid={`channel-agent-${a.id}`}
                      checked={selected.includes(a.id)}
                      onChange={() => toggleAgent(a.id)}
                    />
                    <span className="min-w-0 truncate">{displayName(a)}</span>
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
          className="min-w-0 p-4 text-sm text-muted-foreground"
        >
          No channels yet. Create one to start a shared conversation with
          agents.
        </Card>
      ) : (
        <ul data-testid="channels-list" className="flex min-w-0 flex-col gap-2">
          {channels.map((ch) => (
            <li key={ch.id} className="min-w-0">
              <Link
                href={`/channels/${encodeURIComponent(ch.slug)}`}
                data-testid={`channel-card-${ch.slug}`}
                className="block min-w-0"
              >
                <Card className="min-w-0 p-3 transition-colors hover:bg-accent/40">
                  <div className="flex min-w-0 items-center gap-2">
                    <span className="shrink-0 text-muted-foreground">#</span>
                    <span className="min-w-0 truncate font-medium">{ch.name}</span>
                    <Badge variant="outline" className="shrink-0 text-[10px]">
                      {ch.member_count} member
                      {ch.member_count === 1 ? "" : "s"}
                    </Badge>
                    <span className="ml-auto hidden min-w-0 truncate text-xs text-muted-foreground sm:inline">
                      @{ch.slug}
                    </span>
                  </div>
                  {ch.description && (
                    <p className="mt-1 line-clamp-2 break-words text-sm text-muted-foreground">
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
