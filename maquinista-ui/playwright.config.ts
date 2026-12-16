import { defineConfig, devices } from "@playwright/test";

/**
 * Playwright config for the maquinista dashboard.
 *
 * Tests boot the real maquinista binary via the global-setup hook
 * in tests/e2e/support/global-setup.ts. The process is started once
 * per test run (the supervisor + Next cold-start is ~500 ms warm),
 * and each spec gets a fresh Postgres fixture via the dbtest
 * container in later phases.
 */
export default defineConfig({
  testDir: "tests/e2e",
  timeout: 60_000,
  expect: { timeout: 10_000 },
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 2 : 0,
  workers: 1, // the Go binary is a shared listener; serialise for now
  reporter: process.env.CI
    ? [["line"], ["html", { open: "never" }]]
    : [["list"]],
  use: {
    baseURL: process.env.MAQUINISTA_DASHBOARD_URL ?? "http://127.0.0.1:3100",
    trace: "retain-on-failure",
    // The visual gate must produce evidence on a PASSING run. The default
    // e2e suite keeps the cheap failure-only posture; `make e2e-visual`
    // flips screenshots on (its specs also write the committed-baseline
    // comparison artifacts explicitly).
    video:
      process.env.E2E_VISUAL === "1" && process.env.E2E_VIDEO === "1"
        ? "on"
        : "retain-on-failure",
    screenshot: process.env.E2E_VISUAL === "1" ? "on" : "only-on-failure",
    // Visual baselines must render identically on every machine. Pin the
    // inputs Playwright controls: light scheme, UTC clock and en-US copy —
    // the capture helper freezes Date itself before app code runs.
    colorScheme: "light",
    locale: "en-US",
    timezoneId: "UTC",
  },
  globalSetup: "./tests/e2e/support/global-setup.ts",
  globalTeardown: "./tests/e2e/support/global-teardown.ts",
  projects: [
    {
      name: "chromium-desktop",
      use: { ...devices["Desktop Chrome"] },
    },
    {
      name: "mobile-safari",
      // iPhone 14 Pro Max viewport — catches most mobile Safari
      // quirks that hit operators on phone hardware.
      use: { ...devices["iPhone 14 Pro Max"] },
    },
  ],
});
