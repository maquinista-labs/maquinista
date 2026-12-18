import { afterEach, describe, expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

import { NextRequest } from "next/server";

import { middleware } from "../../src/middleware";

// vitest runs with cwd = maquinista-ui; import.meta.url is not a file: URL
// under the jsdom environment, so resolve manifest paths from cwd.
const read = (path: string) => readFileSync(resolve(process.cwd(), path), "utf8");

afterEach(() => {
  vi.unstubAllEnvs();
});

describe("stateless deployment manifests", () => {
  it("carries ROUTER_URL and no database credential or secret reference", () => {
    const deployment = read("deploy/deployment.yaml");
    expect(deployment).toMatch(
      /name: ROUTER_URL\s+value: http:\/\/maquinista-router\.default\.svc\.cluster\.local/,
    );
    expect(deployment).toMatch(/name: MAQUINISTA_DASHBOARD_AUTH\s+value: password/);
    expect(deployment).not.toMatch(
      /DATABASE_URL|PG(USER|PASSWORD|HOST|DATABASE)|postgres(ql)?:\/\//,
    );
    expect(deployment).not.toMatch(/secretKeyRef|envFrom|kind: Secret/);
  });

  it("keeps the public UI Ingress on / while the router owns /api and probes", () => {
    const ingress = read("deploy/ingress.yaml");
    expect(ingress).toMatch(/path: \/\s+pathType: Prefix/);
    expect(ingress).toMatch(/name: maquinista-ui/);
    expect(ingress).not.toMatch(/path: \/api/);

    const routerIngress = read("../maquinista-router/deploy/ingress.yaml");
    for (const path of ["/api", "/healthz", "/readyz"]) {
      expect(routerIngress).toContain(`path: ${path}`);
    }
  });

  it("gates the actual router -> gateway dashboard contract", () => {
    const gate = read("deploy/gate.sh");
    expect(gate).toContain('test "$(code "$UI_URL/agents")" = 307');
    // Every data path is exercised through the public host in the loop, and the
    // loop body always hits $UI_URL$path.
    expect(gate).toMatch(/for path in [^;]*\/api\/operator; do/);
    for (const path of [
      "/api/agents",
      "/api/kpis",
      "/api/jobs",
      "/api/inbox",
      "/api/operator",
    ]) {
      expect(gate).toContain(path);
    }
    // /api/healthz is the UI pod's own probe, checked outside the data loop.
    expect(gate).toContain('"$UI_URL/api/healthz"');
    // Pages, including /operator, are rendered from the public host. `/` is a
    // redirect (307 -> /agents), asserted separately, so the loop holds only
    // real page bodies.
    expect(gate).toContain('test "$(code -b "$jar" "$UI_URL/")" = 307');
    expect(gate).toContain("for path in /agents /inbox /jobs /operator; do");
    expect(gate).toContain("$UI_URL$path");
    expect(gate).toContain("$UI_URL/api/stream");
    expect(gate).toMatch(/DATABASE_URL\|PG\(USER\|PASSWORD\|HOST\|DATABASE\)/);
  });

  it("keeps the health card on the UI's own probe, never the router's /api/health", () => {
    const card = read("src/components/dash/system-health-card.tsx");
    expect(card).toContain('fetch("/api/healthz"');
    expect(card).not.toContain('"/api/health"');
  });

  it("loads the Operator page through the router, never Postgres", () => {
    const page = read("src/app/(dash)/operator/page.tsx");
    expect(page).toContain('serverGetJSON<{ cards?: OperatorCard[] }>');
    expect(page).toContain('"/api/operator"');
    expect(page).not.toMatch(/@\/lib\/db|getPool|listOperatorCards/);
  });
});

describe("dashboard middleware auth posture", () => {
  it("redirects unauthenticated pages with Next.js's 307 to /auth", () => {
    vi.stubEnv("MAQUINISTA_DASHBOARD_AUTH", "password");
    const res = middleware(new NextRequest("http://ui.test/agents?view=all"));
    expect(res.status).toBe(307);
    const location = new URL(res.headers.get("location") ?? "");
    expect(location.pathname).toBe("/auth");
    expect(location.searchParams.get("next")).toBe("/agents");
  });

  it("rejects unauthenticated APIs with 401", async () => {
    vi.stubEnv("MAQUINISTA_DASHBOARD_AUTH", "password");
    const res = middleware(new NextRequest("http://ui.test/api/agents"));
    expect(res.status).toBe(401);
    await expect(res.json()).resolves.toEqual({ error: "unauthenticated" });
  });

  it("passes through with a session cookie and always exempts /api/healthz", () => {
    vi.stubEnv("MAQUINISTA_DASHBOARD_AUTH", "password");
    const withCookie = new NextRequest("http://ui.test/agents", {
      headers: { cookie: "maquinista_dash_session=token" },
    });
    expect(middleware(withCookie).headers.get("x-middleware-next")).toBe("1");
    expect(
      middleware(new NextRequest("http://ui.test/api/healthz")).headers.get(
        "x-middleware-next",
      ),
    ).toBe("1");
  });
});

describe("membership identity auth mode (MAQ-383)", () => {
  it("gates identity mode exactly like password", async () => {
    vi.stubEnv("MAQUINISTA_DASHBOARD_AUTH", "identity");
    const page = middleware(new NextRequest("http://ui.test/agents"));
    expect(page.status).toBe(307);
    const location = new URL(page.headers.get("location") ?? "");
    expect(location.pathname).toBe("/auth");

    const api = middleware(new NextRequest("http://ui.test/api/agents"));
    expect(api.status).toBe(401);
    await expect(api.json()).resolves.toEqual({ error: "unauthenticated" });
  });

  it("passes identity mode with a session cookie", () => {
    vi.stubEnv("MAQUINISTA_DASHBOARD_AUTH", "identity");
    const withCookie = new NextRequest("http://ui.test/agents", {
      headers: { cookie: "maquinista_dash_session=token" },
    });
    expect(middleware(withCookie).headers.get("x-middleware-next")).toBe("1");
  });
});
