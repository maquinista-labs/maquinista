import { afterEach, describe, expect, it, vi } from "vitest";

import {
  fetchDashboardSession,
  logoutDashboardSession,
} from "./account";

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("fetchDashboardSession", () => {
  it("returns the router identity and expiry", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        json({ username: "operator", expires_at: "2026-12-26T12:00:00Z" }),
      ),
    );
    expect(await fetchDashboardSession()).toEqual({
      username: "operator",
      expires_at: "2026-12-26T12:00:00Z",
    });
  });

  it("returns null without a live session", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => json({ error: "unauthenticated" }, 401)),
    );
    expect(await fetchDashboardSession()).toBeNull();
  });
});

describe("logoutDashboardSession", () => {
  it("posts to the router logout route", async () => {
    const fetchMock = vi.fn(async () => json({ ok: true }));
    vi.stubGlobal("fetch", fetchMock);
    await logoutDashboardSession();
    expect(fetchMock).toHaveBeenCalledWith("/api/auth/logout", {
      method: "POST",
      cache: "no-store",
    });
  });

  it("surfaces a failed logout", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => json({ error: "upstream unavailable" }, 502)),
    );
    await expect(logoutDashboardSession()).rejects.toThrow(
      "upstream unavailable",
    );
  });
});
