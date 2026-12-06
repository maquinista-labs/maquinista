import { expect, test } from "@playwright/test";

import {
  cleanTables,
  insertAgent,
  insertEgressAudit,
  insertEgressRule,
  pgUrlFromState,
  withDb,
} from "./support/db";

// MAQ-58 — microVM agents are first-class dashboard citizens:
// backend badge (vm | tmux) on list + detail, the VM panel (instance
// state, boot age, overlay disk, egress allowlist + audit trail with
// fail-closed 403 rows visible), and the fleet sandbox card (disk
// budget + GC button + global egress audit).
//
// The fixture DB has the full migration set (043 included) but no
// firecracker store and no live VM processes, so a seeded
// runner_type='vm' agent must render with the honest "no instance"
// state — exactly what the derivation table produces when the sandbox
// store knows nothing. That is the contract under test: the dashboard
// never guesses.

const dbRequired = () =>
  test.skip(!pgUrlFromState(), "Postgres fixture unavailable; skipping");

async function seedVmAgentWithEgress() {
  await insertAgent({
    id: "seed-vm-agent",
    runnerType: "vm",
    handle: "vmworker",
    role: "executor",
    status: "working",
    tmuxWindow: "seed-vm-agent", // VM rows: provider instance id
  });
  await insertAgent({
    id: "seed-tmux-agent",
    runnerType: "pi",
    handle: "hostworker",
    role: "executor",
    status: "working",
    tmuxWindow: "0:1",
  });
  await insertEgressRule({
    agentId: "seed-vm-agent",
    host: "openrouter.ai",
    scheme: "https",
    credentialRef: "OPENROUTER",
  });
  await insertEgressRule({
    agentId: "seed-vm-agent",
    host: "z.ai",
    scheme: "https",
    credentialRef: "ZAI",
  });
  await insertEgressAudit({
    agentId: "seed-vm-agent",
    host: "openrouter.ai",
    method: "POST",
    path: "/api/v1/chat/completions",
    allowed: true,
    reason: "ok",
    status: 200,
    bytes: 512,
  });
  await insertEgressAudit({
    agentId: "seed-vm-agent",
    host: "evil.example.com",
    method: "CONNECT",
    path: "evil.example.com:443",
    allowed: false,
    reason: "not_allowlisted",
    status: 403,
    bytes: null,
  });
  await insertEgressAudit({
    agentId: "seed-gone-agent",
    host: "openrouter.ai",
    allowed: true,
    reason: "ok",
    status: 200,
    bytes: 128,
  });
}

test.describe("sandbox: backend badge + VM panel + disk card", () => {
  test.beforeEach(async () => {
    dbRequired();
    await cleanTables();
  });

  test("agents list shows vm/tmux backend badges with instance state", async ({
    page,
  }) => {
    await seedVmAgentWithEgress();
    await page.goto("/agents");

    const vmBadge = page
      .locator('[data-testid="agent-card-seed-vm-agent"]')
      .getByTestId("agent-backend-badge");
    await expect(vmBadge).toBeVisible();
    await expect(vmBadge).toHaveAttribute("data-backend", "vm");
    // No firecracker store in the fixture: state is honestly "absent".
    const vmState = page
      .locator('[data-testid="agent-card-seed-vm-agent"]')
      .getByTestId("agent-vm-state");
    await expect(vmState).toBeVisible();
    await expect(vmState).toHaveAttribute("data-vm-state", "absent");

    const tmuxBadge = page
      .locator('[data-testid="agent-card-seed-tmux-agent"]')
      .getByTestId("agent-backend-badge");
    await expect(tmuxBadge).toBeVisible();
    await expect(tmuxBadge).toHaveAttribute("data-backend", "tmux");
    // tmux rows carry no instance-state chip.
    await expect(
      page
        .locator('[data-testid="agent-card-seed-tmux-agent"]')
        .getByTestId("agent-vm-state"),
    ).toHaveCount(0);
  });

  test("detail page: VM tab shows instance, overlay, egress rules + audit with the 403 block visible", async ({
    page,
  }) => {
    await seedVmAgentWithEgress();
    await page.goto("/agents/seed-vm-agent");

    // Header badge is VM.
    const headerBadge = page
      .getByTestId("agent-detail-page")
      .getByTestId("agent-backend-badge");
    await expect(headerBadge).toBeVisible();
    await expect(headerBadge).toHaveAttribute("data-backend", "vm");

    await page.getByTestId("tab-vm").click();

    const panel = page.getByTestId("vm-panel");
    await expect(panel).toBeVisible();
    await expect(panel.getByTestId("vm-instance-id")).toHaveText(
      "seed-vm-agent",
    );
    await expect(panel.getByTestId("vm-instance-state")).toHaveAttribute(
      "data-vm-state",
      "absent",
    );
    // Overlay store empty in the fixture → honest "no overlay" line.
    await expect(panel.getByTestId("vm-overlay")).toContainText(
      "no overlay image",
    );

    // Allowlist rules render with host-side credential refs.
    const rules = panel.getByTestId("vm-egress-rules");
    await expect(rules).toContainText("openrouter.ai");
    await expect(rules).toContainText("OPENROUTER");
    await expect(rules).toContainText("z.ai");

    // Audit trail: the fail-closed 403 row MUST be visible (that is
    // the isolation proof) and flagged as blocked.
    const audit = panel.getByTestId("vm-egress-audit");
    await expect(audit).toContainText("evil.example.com");
    await expect(audit).toContainText("BLOCKED");
    await expect(audit).toContainText("not_allowlisted");
    await expect(audit).toContainText("403");
    await expect(audit).toContainText("openrouter.ai");
    await expect(panel.getByTestId("vm-egress-blocked-count")).toContainText(
      "1 blocked",
    );
  });

  test("detail page: tmux agent VM tab says so, no VM data", async ({ page }) => {
    await seedVmAgentWithEgress();
    await page.goto("/agents/seed-tmux-agent");

    const headerBadge = page
      .getByTestId("agent-detail-page")
      .getByTestId("agent-backend-badge");
    await expect(headerBadge).toHaveAttribute("data-backend", "tmux");

    await page.getByTestId("tab-vm").click();
    await expect(page.getByTestId("vm-panel-tmux")).toBeVisible();
    await expect(page.getByTestId("vm-panel")).toHaveCount(0);
  });

  test("fleet sandbox card: disk summary, GC button, global audit incl. rows of deleted agents", async ({
    page,
  }) => {
    await seedVmAgentWithEgress();
    await page.goto("/agents");

    const card = page.getByTestId("sandbox-card");
    await expect(card).toBeVisible();

    // Disk summary: empty store in the fixture, budget from defaults.
    const summary = card.getByTestId("sandbox-disk-summary");
    await expect(summary).toContainText("0 overlays");
    await expect(card.getByTestId("sandbox-disk-budget")).toContainText("×");
    await expect(card.getByTestId("sandbox-gc-button")).toBeVisible();

    // Global audit: the blocked row is visible; the audit row of the
    // deleted agent (seed-gone-agent has no agents row) still shows —
    // the security log outlives agent rows.
    const rows = card.getByTestId("sandbox-egress-global");
    await expect(rows).toContainText("evil.example.com");
    await expect(rows).toContainText("BLOCKED");
    await expect(rows).toContainText("seed-gone-agent");
  });

  test("GC route runs the existing verb via MAQUINISTA_BIN (empty store, harmless)", async ({
    request,
  }) => {
    await seedVmAgentWithEgress();
    const res = await request.post("/api/sandbox/disk/gc", {
      data: { min_age: "24h" },
    });
    // The fixture forwards MAQUINISTA_BIN, so the route must actually
    // reach `maquinista sandbox disk gc` and succeed on the empty
    // store (removed 0). A 503 here would mean the env forwarding
    // broke.
    expect(res.status()).toBe(200);
    const body = (await res.json()) as { ok: boolean; output: string };
    expect(body.ok).toBe(true);
    expect(body.output).toContain("removed 0 overlay(s)");
  });

  test("GC route rejects malformed min_age without invoking the verb", async ({
    request,
  }) => {
    const res = await request.post("/api/sandbox/disk/gc", {
      data: { min_age: "24h; rm -rf /" },
    });
    expect(res.status()).toBe(400);
    const body = (await res.json()) as { error: string };
    expect(body.error).toBe("invalid_min_age");
  });

  test("disk + egress APIs answer with the documented shapes", async ({
    request,
  }) => {
    await seedVmAgentWithEgress();

    const disk = await request.get("/api/sandbox/disk");
    expect(disk.status()).toBe(200);
    const diskBody = (await disk.json()) as {
      dir: string;
      stats: { files: number; apparent_bytes: number; allocated_bytes: number };
      budget: { max_vms: number; per_vm_bytes: number; total_bytes: number };
      files: unknown[];
      gc_candidates: unknown[];
    };
    expect(diskBody.stats.files).toBe(0);
    expect(diskBody.budget.total_bytes).toBe(
      diskBody.budget.max_vms * diskBody.budget.per_vm_bytes,
    );
    expect(diskBody.gc_candidates).toEqual([]);

    const egressAll = await request.get("/api/sandbox/egress?limit=10");
    expect(egressAll.status()).toBe(200);
    const egressBody = (await egressAll.json()) as {
      rows: {
        host: string;
        allowed: boolean;
        agent_handle: string | null;
      }[];
    };
    // Newest first; includes the orphaned audit row with a null handle.
    expect(egressBody.rows.length).toBe(3);
    expect(
      egressBody.rows.filter((r) => !r.allowed).map((r) => r.host),
    ).toEqual(["evil.example.com"]);
    expect(
      egressBody.rows.find((r) => r.agent_handle === null)?.host,
    ).toBe("openrouter.ai");

    const egressOne = await request.get(
      "/api/sandbox/egress?agent_id=seed-vm-agent",
    );
    const oneBody = (await egressOne.json()) as { rows: unknown[] };
    expect(oneBody.rows.length).toBe(2);
  });

  test("detail API for a vm agent carries state + egress; tmux agent answers tmux", async ({
    request,
  }) => {
    await seedVmAgentWithEgress();

    const vm = await request.get("/api/agents/seed-vm-agent/sandbox");
    expect(vm.status()).toBe(200);
    const vmBody = (await vm.json()) as {
      backend: string;
      vm: { instance_id: string; state: string; overlay: unknown };
      egress: { rules: unknown[]; recent: unknown[] };
    };
    expect(vmBody.backend).toBe("vm");
    expect(vmBody.vm.instance_id).toBe("seed-vm-agent");
    expect(vmBody.vm.state).toBe("absent");
    expect(vmBody.vm.overlay).toBeNull();
    expect(vmBody.egress.rules).toHaveLength(2);
    expect(vmBody.egress.recent).toHaveLength(2);

    const tmux = await request.get("/api/agents/seed-tmux-agent/sandbox");
    expect(tmux.status()).toBe(200);
    const tmuxBody = (await tmux.json()) as {
      backend: string;
      vm: unknown;
      egress: unknown;
    };
    expect(tmuxBody).toEqual({ backend: "tmux", vm: null, egress: null });

    const missing = await request.get("/api/agents/nope/sandbox");
    expect(missing.status()).toBe(404);
  });
});

// Housekeeping guard: cleanTables must wipe the audit table too —
// it has no FK on agents, a plain agents CASCADE would leave rows
// behind and pollute the next spec.
test("cleanTables truncates sandbox_egress_audit", async () => {
  dbRequired();
  test.skip(!pgUrlFromState(), "Postgres fixture unavailable; skipping");
  await insertAgent({ id: "seed-audit-hold", runnerType: "vm" });
  await insertEgressAudit({ agentId: "seed-audit-hold", host: "x.test" });
  await cleanTables();
  await withDb(async (c) => {
    const r = await c.query("SELECT COUNT(*)::int AS n FROM sandbox_egress_audit");
    expect(r.rows[0].n).toBe(0);
  });
});
