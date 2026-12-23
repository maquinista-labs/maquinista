import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import type { AgentListItem } from "@/lib/types";
import {
  AGENT_IDLE_AFTER_MS,
  AgentCard,
  agentStatusDot,
  agentStatusState,
  parseAgentHandle,
  readableAgentIdentity,
} from "./agent-card";

function agent(partial: Partial<AgentListItem> = {}): AgentListItem {
  return {
    id: "m",
    handle: null,
    runner: "claude",
    model: null,
    role: "executor",
    status: "working",
    stop_requested: false,
    tmux_window: "0:1",
    started_at: "2026-04-17T09:00:00Z",
    last_seen: "2026-04-17T09:00:00Z",
    last_outbox_excerpt: null,
    last_outbox_at: null,
    unread_inbox_count: 0,
    persona: null,
    ...partial,
  };
}

function pipelineAgent(partial: Partial<AgentListItem> = {}): AgentListItem {
  const task = "25512c04-187e-4deb-9a56-b653d372fec6";
  return agent({
    id: `reviewer-${task}-r7`,
    handle: `reviewer-${task}-r7`,
    role: "reviewer",
    task_id: task,
    task_ref: "MAQ-455",
    spawned_round: 7,
    ...partial,
  });
}

describe("agentStatusState", () => {
  const now = Date.parse("2026-04-17T09:00:10Z"); // 10 s after last_seen

  it("is running when live and recently active", () => {
    expect(agentStatusState(agent(), now)).toBe("running");
    expect(agentStatusDot(agent(), now)).toBe("green");
  });

  it("is idle when a live pane has been quiet for 10 minutes", () => {
    expect(agentStatusState(agent(), now + AGENT_IDLE_AFTER_MS)).toBe(
      "idle",
    );
    expect(agentStatusDot(agent(), now + AGENT_IDLE_AFTER_MS)).toBe(
      "amber",
    );
  });

  it("keeps the daemon's idle status distinct from stopped", () => {
    expect(agentStatusState(agent({ status: "idle" }), now)).toBe("idle");
  });

  it("treats an idle row with no live pane as failed, not live", () => {
    expect(
      agentStatusState(agent({ status: "idle", tmux_window: null }), now),
    ).toBe("failed");
  });

  it("treats a fresh live row without last_seen as running", () => {
    expect(
      agentStatusState(agent({ status: "working", last_seen: null }), now),
    ).toBe("running");
  });

  it("is stopped for clean exits and archived rows", () => {
    expect(agentStatusState(agent({ status: "stopped" }), now)).toBe(
      "stopped",
    );
    expect(agentStatusState(agent({ status: "archived" }), now)).toBe(
      "stopped",
    );
  });

  it("is failed for error exits, kills, and missing panes", () => {
    expect(agentStatusState(agent({ status: "failed" }), now)).toBe(
      "failed",
    );
    expect(agentStatusState(agent({ status: "dead" }), now)).toBe(
      "failed",
    );
    expect(agentStatusState(agent({ status: "crashed" }), now)).toBe(
      "failed",
    );
    expect(
      agentStatusState(agent({ stop_requested: true }), now),
    ).toBe("failed");
    expect(agentStatusState(agent({ tmux_window: null }), now)).toBe(
      "failed",
    );
  });

  it("is frozen for a watchdog-retired row", () => {
    expect(agentStatusState(agent({ status: "frozen" }), now)).toBe(
      "frozen",
    );
    expect(agentStatusDot(agent({ status: "frozen" }), now)).toBe("slate");
  });

  it("recognizes the watchdog's dead row as frozen, not failed", () => {
    expect(
      agentStatusState(
        agent({ status: "dead", watchdog_retired: true }),
        now,
      ),
    ).toBe("frozen");
    expect(
      agentStatusState(
        agent({ status: "dead", freeze_cause: "true_freeze" }),
        now,
      ),
    ).toBe("frozen");
    expect(
      agentStatusDot(
        agent({ status: "dead", freeze_cause: "silent_success" }),
        now,
      ),
    ).toBe("slate");
  });
});

describe("parseAgentHandle", () => {
  it("parses role, task UUID, and round from a pipeline handle", () => {
    expect(
      parseAgentHandle("reviewer-25512c04-187e-4deb-9a56-b653d372fec6-r7"),
    ).toEqual({
      role: "reviewer",
      task: "25512c04-187e-4deb-9a56-b653d372fec6",
      round: 7,
    });
  });

  it("parses the past-the-ladder tagged round suffix", () => {
    expect(
      parseAgentHandle("implementer-t11-r1000-abcd"),
    ).toEqual({ role: "implementer", task: "t11", round: 1000 });
  });

  it("normalizes the implementor spelling and compact MAQ keys", () => {
    expect(parseAgentHandle("implementor-maq455-r3")).toEqual({
      role: "implementor",
      task: "maq455",
      round: 3,
    });
  });

  it("leaves ordinary human handles alone", () => {
    expect(parseAgentHandle("reviewer-old-handle")).toBeNull();
    expect(parseAgentHandle("coordinator")).toBeNull();
  });
});

describe("readableAgentIdentity", () => {
  it("renders role · ticket · round for pipeline legs", () => {
    expect(readableAgentIdentity(pipelineAgent()).title).toBe(
      "Reviewer · MAQ-455 · r7",
    );
  });

  it("falls back to an 8-char task chip when no ticket key is attached", () => {
    expect(
      readableAgentIdentity(pipelineAgent({ task_ref: null })).title,
    ).toBe("Reviewer · 25512c04 · r7");
  });

  it("renders round zero instead of dropping it", () => {
    const handle =
      "reviewer-25512c04-187e-4deb-9a56-b653d372fec6-r0";
    expect(
      readableAgentIdentity(
        pipelineAgent({ spawned_round: 0, handle }),
      ).title,
    ).toBe("Reviewer · MAQ-455 · r0");
  });

  it("keeps a non-pipeline agent's given handle", () => {
    expect(
      readableAgentIdentity(
        agent({ id: "seed-coder", handle: "coder" }),
      ).title,
    ).toBe("coder");
  });

  it("falls back to the id when the handle is blank", () => {
    expect(
      readableAgentIdentity(
        agent({
          id: "reviewer-25512c04-187e-4deb-9a56-b653d372fec6-r7",
          handle: "",
        }),
      ).title,
    ).toBe("Reviewer · 25512c04 · r7");
  });
});

describe("AgentCard", () => {
  it("shows the readable identity, id chip, and state color", () => {
    render(<AgentCard agent={pipelineAgent()} />);
    expect(screen.getByTestId("agent-card-title")).toHaveTextContent(
      "Reviewer · MAQ-455 · r7",
    );
    expect(screen.getByTestId("agent-id-chip")).toHaveTextContent(
      "25512c04",
    );
    expect(screen.getByTestId("agent-status")).toHaveTextContent("Running");
    expect(screen.getByTestId("agent-status-dot")).toHaveClass(
      "bg-emerald-500",
    );
  });

  it("copies the full id when the chip is tapped", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.assign(navigator, { clipboard: { writeText } });
    render(<AgentCard agent={pipelineAgent()} />);
    fireEvent.click(screen.getByTestId("agent-id-chip"));
    expect(writeText).toHaveBeenCalledWith(pipelineAgent().id);
  });

  it("binds the warning badge to failed/frozen and explains it on tap", () => {
    render(<AgentCard agent={pipelineAgent({ status: "frozen" })} />);
    const warning = screen.getByTestId("agent-warning");
    expect(warning).toHaveAttribute("data-warning-state", "frozen");
    expect(screen.queryByTestId("agent-warning-explanation")).toBeNull();
    fireEvent.click(warning);
    expect(
      screen.getByTestId("agent-warning-explanation"),
    ).toHaveTextContent("watchdog retired");
  });

  it("does not render a warning for clean terminal states", () => {
    render(<AgentCard agent={pipelineAgent({ status: "stopped" })} />);
    expect(screen.queryByTestId("agent-warning")).toBeNull();
    expect(screen.getByTestId("agent-status")).toHaveTextContent("Stopped");
  });
});
