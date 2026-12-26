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

// Sidebar directory shared by the channels and DM surfaces: the channel
// list plus the "Agents and DMs" section (ADR-0012 F-2).
export function ChatDirectory({
  channels,
  agents,
}: {
  channels: Channel[];
  agents: AgentListItem[];
}) {
  const pathname = usePathname();
  return (
    <aside
      data-testid="chat-directory"
      className="flex flex-col gap-5 rounded-xl border border-border/60 bg-card/50 p-3"
    >
      <nav aria-label="Channels" data-testid="channels-directory">
        <div className="mb-2 flex items-center justify-between">
          <h2 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
            Channels
          </h2>
          <Link
            href="/channels"
            data-testid="directory-new-channel"
            className="text-xs text-muted-foreground hover:text-foreground"
          >
            + New
          </Link>
        </div>
        {channels.length === 0 ? (
          <p className="text-xs text-muted-foreground">No channels yet.</p>
        ) : (
          <ul className="flex flex-col gap-0.5">
            {channels.map((ch) => {
              const href = `/channels/${encodeURIComponent(ch.slug)}`;
              const active = pathname === href;
              return (
                <li key={ch.id}>
                  <Link
                    href={href}
                    data-testid={`directory-channel-${ch.slug}`}
                    aria-current={active ? "page" : undefined}
                    className={cn(
                      "flex items-center gap-2 rounded-md px-2 py-1.5 text-sm hover:bg-accent/60",
                      active && "bg-accent text-foreground",
                    )}
                  >
                    <span className="text-muted-foreground">#</span>
                    <span className="truncate">{ch.name}</span>
                    {ch.member_count > 0 && (
                      <span className="ml-auto text-[10px] text-muted-foreground">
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

      <nav aria-label="Agents and DMs" data-testid="agents-directory">
        <h2 className="mb-2 text-xs font-semibold uppercase tracking-wide text-muted-foreground">
          Agents and DMs
        </h2>
        {agents.length === 0 ? (
          <p className="text-xs text-muted-foreground">No agents yet.</p>
        ) : (
          <ul className="flex flex-col gap-0.5">
            {agents.map((agent) => {
              const href = `/dms/${encodeURIComponent(agent.id)}`;
              const active = pathname === href;
              return (
                <li key={agent.id}>
                  <Link
                    href={href}
                    data-testid={`directory-agent-${agent.id}`}
                    aria-current={active ? "page" : undefined}
                    className={cn(
                      "flex items-center gap-2 rounded-md px-2 py-1.5 text-sm hover:bg-accent/60",
                      active && "bg-accent text-foreground",
                    )}
                  >
                    <span
                      aria-hidden
                      className={cn(
                        "inline-block h-2 w-2 shrink-0 rounded-full",
                        statusClass(agent.status),
                      )}
                    />
                    <span className="truncate">{displayName(agent)}</span>
                    <Badge
                      variant="outline"
                      className="ml-auto h-4 px-1 text-[9px] uppercase"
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
