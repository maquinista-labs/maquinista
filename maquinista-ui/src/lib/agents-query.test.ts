import { describe, expect, it } from "vitest";

import {
  AGENT_RENDER_CAP,
  buildAgentsPath,
  DEFAULT_AGENT_SINCE,
  DEFAULT_AGENT_STATE,
  isDefaultAgentView,
} from "@/lib/agents-query";

describe("buildAgentsPath", () => {
  it("opens on the last 7 days of non-stopped sessions", () => {
    const path = buildAgentsPath({});
    const url = new URL(path, "http://ui.test");
    expect(url.pathname).toBe("/api/agents");
    expect(url.searchParams.get("limit")).toBe("50");
    expect(url.searchParams.get("state")).toBe(DEFAULT_AGENT_STATE);
    expect(url.searchParams.get("seen_since")).toBe(DEFAULT_AGENT_SINCE);
    expect(url.searchParams.get("q")).toBeNull();
    expect(url.searchParams.get("role")).toBeNull();
  });

  it("drops the default window for an explicit state filter", () => {
    const url = new URL(
      buildAgentsPath({ state: "stopped" }),
      "http://ui.test",
    );
    expect(url.searchParams.get("state")).toBe("stopped");
    expect(url.searchParams.get("seen_since")).toBeNull();
    expect(isDefaultAgentView({ state: "stopped" })).toBe(false);
  });

  it("drops the default window for search and carries the cursor", () => {
    const url = new URL(
      buildAgentsPath({ q: "reviewer-maq-459" }, "cur|id"),
      "http://ui.test",
    );
    expect(url.searchParams.get("q")).toBe("reviewer-maq-459");
    expect(url.searchParams.get("seen_since")).toBeNull();
    expect(url.searchParams.get("cursor")).toBe("cur|id");
    // Search spans the whole fleet, archived rows included.
    expect(url.searchParams.get("state")).toBe(
      "running,idle,failed,frozen,stopped,archived",
    );
  });

  it("carries task-centric Fleet Pulse filters without the default window", () => {
    const url = new URL(
      buildAgentsPath({ task_status: "review" }),
      "http://ui.test",
    );
    expect(url.searchParams.get("task_status")).toBe("review");
    expect(url.searchParams.get("seen_since")).toBeNull();
    // Task-centric deep-links span the fleet, like search does.
    expect(url.searchParams.get("state")).toBe(
      "running,idle,failed,frozen,stopped,archived",
    );
    expect(isDefaultAgentView({ task_status: "ready_to_merge" })).toBe(false);
  });

  it("keeps the render cap below the full historical fleet", () => {
    expect(AGENT_RENDER_CAP).toBeGreaterThanOrEqual(500);
    expect(AGENT_RENDER_CAP).toBeLessThanOrEqual(750);
  });
});
