import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("next/headers", () => ({
  cookies: vi.fn(async () => ({ getAll: () => [] })),
}));

import { serverGetJSON, UpstreamUnavailableError } from "./server-api";

function fetchWith(status: number, body: string) {
  return vi.fn(async () => new Response(body, { status }));
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("serverGetJSON", () => {
  it("throws UpstreamUnavailableError when the router answers 502 upstream-unavailable", async () => {
    vi.stubGlobal("fetch", fetchWith(502, '{"error":"upstream unavailable"}'));
    await expect(serverGetJSON("/api/agents")).rejects.toBeInstanceOf(
      UpstreamUnavailableError,
    );
  });

  it("keeps 503/504 as upstream-unavailable too", async () => {
    vi.stubGlobal("fetch", fetchWith(503, "gateway restarting"));
    await expect(serverGetJSON("/api/operator")).rejects.toBeInstanceOf(
      UpstreamUnavailableError,
    );
  });

  it("throws a plain Error for ordinary app failures", async () => {
    vi.stubGlobal("fetch", fetchWith(401, "unauthorized"));
    const err = await serverGetJSON("/api/jobs").catch((e) => e);
    expect(err).toBeInstanceOf(Error);
    expect(err).not.toBeInstanceOf(UpstreamUnavailableError);
    expect(err.message).toContain("401");
  });
});
