import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const { refresh } = vi.hoisted(() => ({ refresh: vi.fn() }));
vi.mock("next/navigation", () => ({ useRouter: () => ({ refresh }) }));

import { FetchErrorNotice, ServerOffline } from "./server-offline";

const ROUTER_502 = 'GET /api/agents 502: {"error":"upstream unavailable"}';

beforeEach(() => {
  vi.clearAllMocks();
});

afterEach(() => {
  vi.useRealTimers();
});

describe("FetchErrorNotice", () => {
  it("keeps the destructive banner for ordinary app errors", () => {
    render(
      <FetchErrorNotice testId="jobs-error" detail="GET /api/jobs 401: unauthorized" />,
    );
    expect(screen.getByTestId("jobs-error")).toHaveTextContent(
      "GET /api/jobs 401: unauthorized",
    );
    expect(screen.queryByTestId("retry-now")).not.toBeInTheDocument();
  });

  it("renders the offline panel for router upstream-unavailable errors", () => {
    render(<FetchErrorNotice testId="agents-error" detail={ROUTER_502} />);
    expect(screen.getByTestId("agents-error")).toHaveTextContent(
      "Can't reach the engine",
    );
    expect(screen.getByTestId("retry-countdown")).toHaveTextContent(
      /Retrying automatically in \d+s/,
    );
    // the raw error survives behind the disclosure for debugging
    expect(screen.getByText(ROUTER_502)).toBeInTheDocument();
  });
});

describe("ServerOffline", () => {
  it("retries via router.refresh() when Retry now is clicked, once", () => {
    vi.useFakeTimers();
    render(<ServerOffline detail={ROUTER_502} />);
    fireEvent.click(screen.getByTestId("retry-now"));
    expect(refresh).toHaveBeenCalledTimes(1);
    act(() => {
      vi.advanceTimersByTime(70_000);
    });
    expect(refresh).toHaveBeenCalledTimes(1);
  });

  it("auto-refreshes once after the backoff elapses", () => {
    vi.useFakeTimers();
    render(<ServerOffline detail={ROUTER_502} />);
    act(() => {
      vi.advanceTimersByTime(61_000);
    });
    expect(refresh).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId("retry-countdown")).toHaveTextContent(
      "Retrying...",
    );
  });
});
