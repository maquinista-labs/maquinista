import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import type { AgentListItem, Channel } from "@/lib/types";
import { ChatDirectory } from "./chat-directory";

vi.mock("next/navigation", () => ({
  usePathname: () => "/channels",
}));

function agent(partial: Partial<AgentListItem> = {}): AgentListItem {
  return {
    id: "agent-1",
    handle: "atlas",
    runner: "claude",
    model: null,
    role: "executor",
    status: "working",
    stop_requested: false,
    tmux_window: "0:1",
    started_at: "2026-12-18T09:00:00Z",
    last_seen: "2026-12-18T09:00:00Z",
    last_outbox_excerpt: null,
    last_outbox_at: null,
    unread_inbox_count: 0,
    persona: null,
    ...partial,
  };
}

function channel(partial: Partial<Channel> = {}): Channel {
  return {
    id: "11111111-1111-1111-1111-111111111111",
    slug: "general",
    name: "General",
    kind: "channel",
    description: "",
    created_by: "operator",
    archived_at: null,
    created_at: "2026-12-18T09:00:00Z",
    updated_at: "2026-12-18T09:00:00Z",
    members: [],
    member_count: 0,
    joined: true,
    ...partial,
  };
}

describe("ChatDirectory", () => {
  it("renders channel links and the Agents and DMs directory", () => {
    render(<ChatDirectory channels={[channel()]} agents={[agent()]} />);

    expect(screen.getByText("Agents and DMs")).toBeInTheDocument();
    expect(screen.getByTestId("directory-channel-general")).toHaveAttribute(
      "href",
      "/channels/general",
    );
    expect(screen.getByTestId("directory-agent-agent-1")).toHaveAttribute(
      "href",
      "/dms/agent-1",
    );
    expect(screen.getByTestId("directory-agent-agent-1")).toHaveTextContent(
      "atlas",
    );
    expect(screen.getByTestId("directory-agent-agent-1")).toHaveTextContent(
      "APP",
    );
  });

  it("falls back to the agent id when no handle exists", () => {
    render(
      <ChatDirectory
        channels={[]}
        agents={[agent({ id: "raw-id", handle: null })]}
      />,
    );
    expect(screen.getByTestId("directory-agent-raw-id")).toHaveTextContent(
      "raw-id",
    );
    expect(screen.getByText("No channels yet.")).toBeInTheDocument();
  });

  it("shortens uuid-shaped ids and quiets dead agents without dropping the dot", () => {
    const id = "viewer-12345678-1234-4234-8234-123456789abc-r5";
    render(
      <ChatDirectory
        channels={[channel()]}
        agents={[agent({ id, handle: null, status: "dead" })]}
      />,
    );

    const row = screen.getByTestId(`directory-agent-${id}`);
    expect(row).toHaveTextContent("viewer-12345678-r5");
    expect(row).not.toHaveTextContent("123456789abc");
    expect(row).toHaveAttribute("data-status", "dead");
    expect(row.className).toContain("text-muted-foreground");
    expect(row.className).not.toContain("opacity-60");
    expect(row.querySelector("span[aria-hidden]")).toHaveClass(
      "bg-status-danger",
    );
  });

  it("keeps directory rows shrinkable so long names cannot widen the page", () => {
    const id = "viewer-12345678-1234-4234-8234-123456789abc-r5";
    render(
      <ChatDirectory
        channels={[channel({ name: "a-very-long-channel-name-".repeat(4) })]}
        agents={[agent({ id, handle: null })]}
      />,
    );

    for (const testId of [
      "directory-channel-general",
      `directory-agent-${id}`,
    ]) {
      const row = screen.getByTestId(testId);
      expect(row.className).toContain("min-w-0");
      expect(row.querySelector(".truncate")?.className).toContain("min-w-0");
    }
  });
});
