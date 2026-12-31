"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";

import { Badge } from "@/components/ui/badge";
import { cn, displayName } from "@/lib/utils";
import type { AgentListItem, Channel } from "@/lib/types";

function statusClass(status: string | undefined): string {
  switch (status) {
    case "working":
      return "bg-status-success";
    case "idle":
      return "bg-status-neutral";
    case "dead":
    case "archived":
      return "bg-status-danger";
    default:
      return "bg-status-warning";
  }
}

function isInactive(status: string | undefined): boolean {
  return status === "dead" || status === "archived";
}

// Pipeline agents without a handle carry an id shaped like
// `viewer-<uuid>-r5`. Keeping the whole uuid makes the row wider than the
// phone viewport, so only the hash prefix survives in the directory label.
const UUID_RE =
  /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/i;

function directoryAgentName(agent: AgentListItem): string {
  const name = displayName(agent);
  if (agent.handle) return name;
  return name.replace(UUID_RE, (uuid) => uuid.slice(0, 8));
}

// Sidebar directory shared by the channels and DM surfaces: the channel
// list plus the "Agents and DMs" section (ADR-0012 F-2). Rows are deliberately
// tight (mIRC-style): one line, `#` prefix, a status dot, and truncation that
// cannot widen the phone layout.
export function ChatDirectory({
  channels,
  agents,
}: {
  channels: Channel[];
  agents: AgentListItem[];
}) {
  const pathname = usePathname();
  const rooms = channels.filter((ch) => ch.kind === "channel");
  // Dead/archived legs stay visible but recede below the live fleet.
  const orderedAgents = [...agents].sort(
    (a, b) => Number(isInactive(a.status)) - Number(isInactive(b.status)),
  );

  return (
    <aside
      data-testid="chat-directory"
      className="flex min-w-0 flex-col gap-4 overflow-hidden rounded-xl border border-border/60 bg-card/50 p-2.5"
    >
      <nav
        aria-label="Channels"
        data-testid="channels-directory"
        className="min-w-0"
      >
        <div className="mb-1.5 flex items-center justify-between gap-2 px-1">
          <h2 className="min-w-0 truncate text-xs font-semibold uppercase tracking-wide text-muted-foreground">
            Channels
          </h2>
          <Link
            href="/channels"
            data-testid="directory-new-channel"
            className="shrink-0 text-xs text-muted-foreground hover:text-foreground"
          >
            + New
          </Link>
        </div>
        {rooms.length === 0 ? (
          <p className="px-1 text-xs text-muted-foreground">No channels yet.</p>
        ) : (
          <ul className="flex min-w-0 flex-col gap-px">
            {rooms.map((ch) => {
              const href = `/channels/${encodeURIComponent(ch.slug)}`;
              const active = pathname === href;
              return (
                <li key={ch.id} className="min-w-0">
                  <Link
                    href={href}
                    data-testid={`directory-channel-${ch.slug}`}
                    aria-current={active ? "page" : undefined}
                    title={ch.name}
                    className={cn(
                      "flex min-w-0 items-center gap-1.5 rounded px-1.5 py-1 text-[13px] leading-5 hover:bg-accent/60",
                      active && "bg-accent text-foreground",
                    )}
                  >
                    <span className="shrink-0 text-muted-foreground">#</span>
                    <span className="min-w-0 flex-1 truncate">{ch.name}</span>
                    {ch.member_count > 0 && (
                      <span className="shrink-0 text-[10px] tabular-nums text-muted-foreground">
                        {ch.member_count}
                      </span>
                    )}
                  </Link>
                </li>
              );
            })}
          </ul>
        )}
      </nav>

      <nav
        aria-label="Agents and DMs"
        data-testid="agents-directory"
        className="min-w-0"
      >
        <h2 className="mb-1.5 truncate px-1 text-xs font-semibold uppercase tracking-wide text-muted-foreground">
          Agents and DMs
        </h2>
        {orderedAgents.length === 0 ? (
          <p className="px-1 text-xs text-muted-foreground">No agents yet.</p>
        ) : (
          <ul className="flex min-w-0 flex-col gap-px">
            {orderedAgents.map((agent) => {
              const href = `/dms/${encodeURIComponent(agent.id)}`;
              const active = pathname === href;
              const inactive = isInactive(agent.status);
              const label = directoryAgentName(agent);
              return (
                <li key={agent.id} className="min-w-0">
                  <Link
                    href={href}
                    data-testid={`directory-agent-${agent.id}`}
                    data-status={agent.status}
                    aria-current={active ? "page" : undefined}
                    title={`${displayName(agent)} (${agent.status})`}
                    className={cn(
                      "flex min-w-0 items-center gap-1.5 rounded px-1.5 py-1 text-[13px] leading-5 hover:bg-accent/60",
                      active && "bg-accent text-foreground",
                      inactive && "text-muted-foreground",
                    )}
                  >
                    <span
                      aria-hidden
                      className={cn(
                        "inline-block h-1.5 w-1.5 shrink-0 rounded-full",
                        statusClass(agent.status),
                      )}
                    />
                    <span className="min-w-0 flex-1 truncate">{label}</span>
                    <span className="sr-only">{agent.status}</span>
                    <Badge
                      variant="outline"
                      className="ml-auto h-4 shrink-0 px-1 text-[9px] uppercase"
                    >
                      APP
                    </Badge>
                  </Link>
                </li>
              );
            })}
          </ul>
        )}
      </nav>
    </aside>
  );
}
