import { describe, expect, it } from "vitest";

import { parseGoDurationMs, watchdogBoundsFromEnv } from "./watchdog";

describe("parseGoDurationMs", () => {
  it("parses the durations operators actually set", () => {
    expect(parseGoDurationMs("30m")).toBe(30 * 60_000);
    expect(parseGoDurationMs("1h30m")).toBe(90 * 60_000);
    expect(parseGoDurationMs("45s")).toBe(45_000);
  });

  it("rejects malformed and non-positive values", () => {
    expect(parseGoDurationMs("")).toBeNull();
    expect(parseGoDurationMs("30")).toBeNull();
    expect(parseGoDurationMs("0s")).toBeNull();
    expect(parseGoDurationMs("-5m")).toBeNull();
    expect(parseGoDurationMs("30 minutes")).toBeNull();
  });
});

describe("watchdogBoundsFromEnv", () => {
  it("falls back to the documented defaults", () => {
    expect(watchdogBoundsFromEnv({})).toEqual({
      idle_ms: 30 * 60_000,
      spawn_ms: 10 * 60_000,
      respawn_cap: 3,
    });
  });

  it("shows the overrides in force", () => {
    expect(
      watchdogBoundsFromEnv({
        MAQUINISTA_WATCHDOG_IDLE: "45m",
        MAQUINISTA_WATCHDOG_SPAWN: "15m",
        MAQUINISTA_WATCHDOG_RESPAWN_CAP: "5",
      }),
    ).toEqual({
      idle_ms: 45 * 60_000,
      spawn_ms: 15 * 60_000,
      respawn_cap: 5,
    });
  });

  it("keeps the default for each malformed override", () => {
    expect(
      watchdogBoundsFromEnv({
        MAQUINISTA_WATCHDOG_IDLE: "soon",
        MAQUINISTA_WATCHDOG_SPAWN: "-1m",
        MAQUINISTA_WATCHDOG_RESPAWN_CAP: "0",
      }),
    ).toEqual({
      idle_ms: 30 * 60_000,
      spawn_ms: 10 * 60_000,
      respawn_cap: 3,
    });
  });
});
