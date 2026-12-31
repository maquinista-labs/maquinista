import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import type { TaskAction } from "@/lib/types";
import { TaskActions } from "./task-actions";

const CATALOG: TaskAction[] = [
  { verb: "approve", label: "Approve" },
  { verb: "resolve", label: "Resolve" },
  { verb: "investigate", label: "Investigate" },
  { verb: "snooze", label: "Snooze 24h" },
  { verb: "repair", label: "Repair card" },
  {
    verb: "link",
    label: "Linear",
    url: "https://linear.app/brisaai/issue/MAQ-502",
  },
];

describe("TaskActions", () => {
  it("renders primary approve, grouped actions, then normalized links", () => {
    render(
      <TaskActions
        taskId="task-1"
        actions={CATALOG}
        ticketUrl="https://linear.app/brisaai/issue/MAQ-502"
        prUrl="https://github.com/maquinista-labs/maquinista/pull/301"
      />,
    );

    const primary = screen.getByTestId("task-actions-primary");
    const group = screen.getByTestId("task-actions-group");
    const links = screen.getByTestId("task-actions-links");

    expect(
      primary.compareDocumentPosition(group) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(
      group.compareDocumentPosition(links) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();

    expect(screen.getByTestId("task-action-approve")).toBeVisible();
    for (const verb of ["resolve", "investigate", "snooze", "repair"]) {
      expect(
        group.contains(screen.getByTestId(`task-action-${verb}`)),
      ).toBe(true);
    }

    const ticket = screen.getByTestId("task-action-link");
    const pr = screen.getByTestId("task-action-pr");
    expect(ticket).toHaveAttribute(
      "href",
      "https://linear.app/brisaai/issue/MAQ-502",
    );
    expect(pr).toHaveAttribute(
      "href",
      "https://github.com/maquinista-labs/maquinista/pull/301",
    );
    expect(ticket).toHaveTextContent(/linear ticket/i);
    expect(ticket.className).toBe(pr.className);
  });

  it("keeps force merge confirm-only outside the one-tap action group", () => {
    render(
      <TaskActions
        taskId="task-1"
        actions={[
          ...CATALOG,
          { verb: "force_merge", label: "Force merge…", confirm: true },
        ]}
      />,
    );

    const group = screen.getByTestId("task-actions-group");
    expect(group.contains(screen.getByTestId("task-action-force_merge"))).toBe(
      false,
    );
  });

  it("falls back to the catalog link action when the task has no URLs", () => {
    render(<TaskActions taskId="task-1" actions={CATALOG} />);

    expect(screen.getByTestId("task-action-link")).toHaveAttribute(
      "href",
      "https://linear.app/brisaai/issue/MAQ-502",
    );
  });
});
