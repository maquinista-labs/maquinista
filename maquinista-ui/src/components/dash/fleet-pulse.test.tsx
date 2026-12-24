import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { FleetPulse as FleetPulseCounts } from "@/lib/types";
import { FleetPulse } from "./fleet-pulse";

const { push } = vi.hoisted(() => ({ push: vi.fn() }));

vi.mock("next/navigation", () => ({
  useRouter: () => ({ push }),
}));

function renderWithQuery(ui: ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>{ui}</QueryClientProvider>,
  );
}

const counts: FleetPulseCounts = {
  running: 3,
  needs_human: 0,
  in_review: 2,
  merge_queue: 1,
  failed_24h: 4,
  agent_mail_count: 6,
};

beforeEach(() => {
  push.mockReset();
});

describe("FleetPulse", () => {
  it("renders the five work-state counts and no cost fields", () => {
    renderWithQuery(<FleetPulse initial={counts} />);
    expect(screen.getByTestId("fleet-pulse")).toBeInTheDocument();
    expect(screen.getByTestId("fleet-running")).toHaveTextContent("Running");
    expect(screen.getByTestId("fleet-agent-mail")).toHaveTextContent("Agent mail");
    expect(screen.getByTestId("fleet-agent-mail")).toHaveTextContent("6");
    expect(screen.getByTestId("fleet-running")).toHaveTextContent("3");
    expect(screen.getByTestId("fleet-needs-human")).toHaveTextContent("Needs human");
    expect(screen.getByTestId("fleet-in-review")).toHaveTextContent("In review");
    expect(screen.getByTestId("fleet-merge-queue")).toHaveTextContent("Merge queue");
    expect(screen.getByTestId("fleet-failed-24h")).toHaveTextContent("Failed 24h");
    expect(screen.queryByText(/Tokens|Today \$|Month proj|cost/i)).toBeNull();
  });

  it("keeps zero-count tiles rendered but muted", () => {
    renderWithQuery(<FleetPulse initial={counts} />);
    const zero = screen.getByTestId("fleet-needs-human");
    expect(zero).toBeInTheDocument();
    expect(zero).toHaveAttribute("data-zero", "true");
    expect(zero).toHaveTextContent("0");
    expect(zero.className).toContain("opacity-60");
    expect(screen.getByTestId("fleet-running")).toHaveAttribute("data-zero", "false");
  });

  it("navigates from every tile, deep-linking Needs human to /operator", () => {
    renderWithQuery(<FleetPulse initial={counts} />);
    const expected: Array<[string, string]> = [
      ["fleet-running", "/agents?state=running,idle"],
      ["fleet-agent-mail", "/agents"],
      ["fleet-needs-human", "/operator"],
      ["fleet-in-review", "/agents?task_status=review"],
      ["fleet-merge-queue", "/agents?task_status=ready_to_merge"],
      ["fleet-failed-24h", "/agents?state=failed,frozen"],
    ];
    for (const [testId, href] of expected) {
      push.mockReset();
      const tile = screen.getByTestId(testId);
      expect(tile.tagName).toBe("BUTTON");
      fireEvent.click(tile);
      expect(push).toHaveBeenCalledWith(href);
    }
  });
});
