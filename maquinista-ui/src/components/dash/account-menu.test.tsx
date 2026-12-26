import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { AccountMenu } from "./account-menu";

const router = vi.hoisted(() => ({
  push: vi.fn(),
  replace: vi.fn(),
  refresh: vi.fn(),
}));

vi.mock("next/navigation", () => ({ useRouter: () => router }));

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });
}

let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  router.push.mockReset();
  router.replace.mockReset();
  router.refresh.mockReset();
  fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes("/api/auth/session")) {
      return json({
        username: "operator",
        expires_at: "2026-12-26T12:00:00Z",
      });
    }
    if (url.includes("/api/auth/logout")) return json({ ok: true });
    return json({}, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("AccountMenu", () => {
  it("renders nothing when auth mode is none", () => {
    render(<AccountMenu mode="none" />);
    expect(screen.queryByTestId("account-menu-trigger")).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("shows the signed-in identity and opens the account menu", async () => {
    const user = userEvent.setup();
    render(<AccountMenu mode="password" />);
    const trigger = await screen.findByTestId("account-menu-trigger");
    await waitFor(() =>
      expect(trigger).toHaveAccessibleName("Account menu for operator"),
    );

    await user.click(trigger);
    expect(await screen.findByTestId("account-settings")).toBeInTheDocument();
    expect(await screen.findByTestId("account-identity")).toHaveTextContent(
      "Signed in as operator",
    );
  });

  it("logs out, clears the session, and lands on /auth", async () => {
    const user = userEvent.setup();
    render(<AccountMenu mode="password" />);
    const trigger = await screen.findByTestId("account-menu-trigger");
    await waitFor(() =>
      expect(trigger).toHaveAccessibleName("Account menu for operator"),
    );

    await user.click(trigger);
    await user.click(await screen.findByTestId("account-logout"));

    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith("/api/auth/logout", {
        method: "POST",
        cache: "no-store",
      });
      expect(router.replace).toHaveBeenCalledWith("/auth");
      expect(router.refresh).toHaveBeenCalled();
    });
  });

  it("shows an error in place when logout fails", async () => {
    fetchMock.mockImplementation(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/api/auth/session")) {
        return json({
          username: "operator",
          expires_at: "2026-12-26T12:00:00Z",
        });
      }
      if (url.includes("/api/auth/logout")) {
        return json({ error: "upstream unavailable" }, 502);
      }
      return json({}, 404);
    });

    const user = userEvent.setup();
    render(<AccountMenu mode="password" />);
    const trigger = await screen.findByTestId("account-menu-trigger");
    await waitFor(() =>
      expect(trigger).toHaveAccessibleName("Account menu for operator"),
    );

    await user.click(trigger);
    await user.click(await screen.findByTestId("account-logout"));

    expect(await screen.findByTestId("account-logout-error")).toHaveTextContent(
      "upstream unavailable",
    );
    expect(router.replace).not.toHaveBeenCalled();
  });

  it("opens settings from the menu", async () => {
    const user = userEvent.setup();
    render(<AccountMenu mode="telegram" />);
    const trigger = await screen.findByTestId("account-menu-trigger");
    await waitFor(() =>
      expect(trigger).toHaveAccessibleName("Account menu for operator"),
    );

    await user.click(trigger);
    await user.click(await screen.findByTestId("account-settings"));
    expect(router.push).toHaveBeenCalledWith("/settings");
  });
});
