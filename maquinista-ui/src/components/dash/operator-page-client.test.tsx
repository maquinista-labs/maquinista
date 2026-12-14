import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it } from "vitest";

import type { OperatorCard } from "@/lib/types";
import { OperatorPageClient, operatorAge } from "./operator-page-client";

function renderWithQuery(ui: ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>{ui}</QueryClientProvider>,
  );
}

function card(partial: Partial<OperatorCard> = {}): OperatorCard {
  return {
    issue_id: "op-1",
    issue_key: "MAQ-60",
    title: "Walk the P0 premise gate",
    url: "https://linear.app/brisaai/issue/MAQ-60",
    board_state: "Todo",
    labels: ["operator"],
    queued_at: "2026-12-10T09:00:00Z",
    last_event_at: "2026-12-12T09:00:00Z",
    last_event: "aging re-ping",
    ...partial,
  };
}

describe("operatorAge", () => {
  const now = Date.parse("2026-12-14T09:00:00Z");

  it("renders compact ages for the queue and event stamps", () => {
    expect(operatorAge("2026-12-14T08:59:30Z", now)).toBe("just now");
    expect(operatorAge("2026-12-14T08:18:00Z", now)).toBe("42m");
    expect(operatorAge("2026-12-14T02:00:00Z", now)).toBe("7h");
    expect(operatorAge("2026-12-10T09:00:00Z", now)).toBe("4d");
  });

  it("degrades safely on missing/invalid stamps", () => {
    expect(operatorAge(null, now)).toBe("unknown");
    expect(operatorAge("not-a-date", now)).toBe("unknown");
  });
});

describe("OperatorPageClient", () => {
  it("shows the explicit no-human-action empty state", () => {
    renderWithQuery(<OperatorPageClient initial={[]} />);
    expect(screen.getByTestId("operator-empty")).toHaveTextContent(
      "no human action pending",
    );
    expect(screen.queryByTestId("operator-card-MAQ-60")).toBeNull();
  });

  it("renders ID, title, Linear link, age and last event", () => {
    const fourDaysAgo = new Date(Date.now() - 4 * 86_400_000).toISOString();
    const twoDaysAgo = new Date(Date.now() - 2 * 86_400_000).toISOString();
    renderWithQuery(
      <OperatorPageClient
        initial={[card({ queued_at: fourDaysAgo, last_event_at: twoDaysAgo })]}
      />,
    );

    expect(screen.getByTestId("operator-key-MAQ-60")).toHaveAttribute(
      "href",
      "https://linear.app/brisaai/issue/MAQ-60",
    );
    expect(screen.getByTestId("operator-title-MAQ-60")).toHaveTextContent(
      "Walk the P0 premise gate",
    );
    expect(screen.getByTestId("operator-age-MAQ-60")).toHaveTextContent(
      "age 4d",
    );
    expect(screen.getByTestId("operator-event-MAQ-60")).toHaveTextContent(
      "aging re-ping",
    );
    expect(
      screen.getByTestId("operator-label-MAQ-60-operator"),
    ).toHaveTextContent("operator");
  });
});
