import { describe, expect, it } from "vitest";

import { isUpstreamUnavailableMessage, UpstreamUnavailableError } from "./upstream-error";

describe("isUpstreamUnavailableMessage", () => {
  it("matches the router 502 upstream-unavailable body as thrown by serverGetJSON", () => {
    expect(
      isUpstreamUnavailableMessage(
        'GET /api/agents 502: {"error":"upstream unavailable"}',
      ),
    ).toBe(true);
  });

  it("matches 503 and 504 statuses", () => {
    expect(
      isUpstreamUnavailableMessage("GET /api/operator 503: gateway restarting"),
    ).toBe(true);
    expect(
      isUpstreamUnavailableMessage("GET /api/jobs 504: gateway timeout"),
    ).toBe(true);
  });

  it("matches connect failures wrapped by serverFetch", () => {
    expect(
      isUpstreamUnavailableMessage(
        "GET /api/agents upstream unavailable: connect ECONNREFUSED 127.0.0.1:8080",
      ),
    ).toBe(true);
  });

  it("does not match ordinary app errors", () => {
    expect(
      isUpstreamUnavailableMessage("GET /api/jobs 401: unauthorized"),
    ).toBe(false);
    expect(
      isUpstreamUnavailableMessage('GET /api/inbox 500: {"error":"internal"}'),
    ).toBe(false);
  });
});

describe("UpstreamUnavailableError", () => {
  it("is an Error with a stable name for instanceof checks across slices", () => {
    const err = new UpstreamUnavailableError("GET /api/agents 502");
    expect(err).toBeInstanceOf(Error);
    expect(err.name).toBe("UpstreamUnavailableError");
  });
});
