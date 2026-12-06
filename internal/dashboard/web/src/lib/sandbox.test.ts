import { afterEach, describe, expect, it, vi } from "vitest";
import { promises as fs } from "node:fs";
import os from "node:os";
import path from "node:path";

import {
  deriveVmState,
  diskBudget,
  gcMinAgeRe,
  gcDryRun,
  readDiskSummary,
  vmInfoFor,
  withVmState,
} from "./sandbox";

// tmpStore builds a fake sandbox store: run dir with config.json (and
// optional snapshot artifacts) + optional overlay image, and returns
// the runDir/sandboxDir pair. Each test gets a fresh tmpdir.
async function tmpStore(opts: {
  instanceId?: string;
  withRunDir?: boolean;
  withConfig?: boolean;
  withSnapshot?: boolean;
  overlayAgent?: string;
} = {}): Promise<{ runDir: string; sandboxDir: string; restore: () => Promise<void> }> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), "maq-sandbox-test-"));
  const runDir = path.join(dir, "run");
  const sandboxDir = path.join(dir, "sandbox");
  const id = opts.instanceId ?? "agent-1";
  if (opts.withRunDir) {
    await fs.mkdir(path.join(runDir, id), { recursive: true });
    if (opts.withConfig !== false) {
      await fs.writeFile(
        path.join(runDir, id, "config.json"),
        "{}",
        "utf8",
      );
    }
    if (opts.withSnapshot) {
      await fs.writeFile(
        path.join(runDir, id, "snapshot-vm"),
        "",
        "utf8",
      );
    }
  }
  if (opts.overlayAgent) {
    await fs.mkdir(path.join(sandboxDir, "overlay"), { recursive: true });
    // sparse-ish: truncate to 512 KiB, write one block
    const fh = await fs.open(
      path.join(sandboxDir, "overlay", `${opts.overlayAgent}.img`),
      "w",
    );
    await fh.truncate(512 * 1024);
    await fh.write(Buffer.alloc(4096, 7), 0, 4096, 0);
    await fh.close();
  }
  return {
    runDir,
    sandboxDir,
    restore: async () => {
      await fs.rm(dir, { recursive: true, force: true });
    },
  };
}

afterEach(() => {
  vi.unstubAllEnvs();
  vi.restoreAllMocks();
});

describe("deriveVmState", () => {
  it("running: live process, agent row live", () => {
    expect(
      deriveVmState({
        alive: true,
        agentStatus: "running",
        runDirExists: true,
        snapshot: false,
      }),
    ).toBe("running");
  });

  it("adopted: VM alive but the agent row is still parked (stopped)", () => {
    expect(
      deriveVmState({
        alive: true,
        agentStatus: "stopped",
        runDirExists: true,
        snapshot: false,
      }),
    ).toBe("adopted");
  });

  it("hibernated: no process, snapshot artifacts present", () => {
    expect(
      deriveVmState({
        alive: false,
        agentStatus: "running",
        runDirExists: true,
        snapshot: true,
      }),
    ).toBe("hibernated");
  });

  it("stopped: run dir present, no process, no snapshot", () => {
    expect(
      deriveVmState({
        alive: false,
        agentStatus: "running",
        runDirExists: true,
        snapshot: false,
      }),
    ).toBe("stopped");
  });

  it("absent: nothing on disk", () => {
    expect(
      deriveVmState({
        alive: false,
        agentStatus: "running",
        runDirExists: false,
        snapshot: false,
      }),
    ).toBe("absent");
  });
});

describe("vmInfoFor", () => {
  it("reports stopped with boot age + overlay when the store has a cold run dir", async () => {
    const s = await tmpStore({
      withRunDir: true,
      overlayAgent: "agent-1",
    });
    try {
      const vm = await vmInfoFor({
        runDir: s.runDir,
        sandboxDir: s.sandboxDir,
        instanceId: "agent-1",
        agentId: "agent-1",
        agentStatus: "running",
        procs: new Map(),
      });
      expect(vm.instance_id).toBe("agent-1");
      expect(vm.state).toBe("stopped");
      expect(vm.booted_at).not.toBeNull();
      expect(vm.overlay).not.toBeNull();
      // Same shape as `maquinista sandbox disk ls --json` files[]:
      // agent_id, path, apparent_bytes, allocated_bytes, mod_time.
      expect(vm.overlay!.agent_id).toBe("agent-1");
      expect(vm.overlay!.path).toContain(
        path.join("overlay", "agent-1.img"),
      );
      expect(vm.overlay!.apparent_bytes).toBe(512 * 1024);
      expect(vm.overlay!.allocated_bytes).toBeGreaterThan(0);
      expect(vm.overlay!.allocated_bytes).toBeLessThan(512 * 1024);
      expect(typeof vm.overlay!.mod_time).toBe("string");
    } finally {
      await s.restore();
    }
  });

  it("reports running/adopted from the injected process map", async () => {
    const s = await tmpStore({ withRunDir: true });
    try {
      const base = {
        runDir: s.runDir,
        sandboxDir: s.sandboxDir,
        instanceId: "agent-1",
        agentId: "agent-1",
      };
      const running = await vmInfoFor({
        ...base,
        agentStatus: "running",
        procs: new Map([["agent-1", 4242]]),
      });
      expect(running.state).toBe("running");
      const adopted = await vmInfoFor({
        ...base,
        agentStatus: "stopped",
        procs: new Map([["agent-1", 4242]]),
      });
      expect(adopted.state).toBe("adopted");
    } finally {
      await s.restore();
    }
  });

  it("reports hibernated when snapshot artifacts exist without a process", async () => {
    const s = await tmpStore({
      withRunDir: true,
      withSnapshot: true,
    });
    try {
      const vm = await vmInfoFor({
        runDir: s.runDir,
        sandboxDir: s.sandboxDir,
        instanceId: "agent-1",
        agentId: "agent-1",
        agentStatus: "running",
        procs: new Map(),
      });
      expect(vm.state).toBe("hibernated");
    } finally {
      await s.restore();
    }
  });

  it("reports absent with null overlay when the store knows nothing", async () => {
    const s = await tmpStore({});
    try {
      const vm = await vmInfoFor({
        runDir: s.runDir,
        sandboxDir: s.sandboxDir,
        instanceId: "ghost",
        agentId: "ghost",
        agentStatus: "running",
        procs: new Map(),
      });
      expect(vm.state).toBe("absent");
      expect(vm.booted_at).toBeNull();
      expect(vm.overlay).toBeNull();
    } finally {
      await s.restore();
    }
  });
});

describe("readDiskSummary", () => {
  it("mirrors `sandbox disk ls --json` shape over a fake store", async () => {
    const s = await tmpStore({ overlayAgent: "b-agent" });
    try {
      await fs.mkdir(path.join(s.sandboxDir, "overlay"), { recursive: true });
      await fs.writeFile(
        path.join(s.sandboxDir, "overlay", "a-agent.img"),
        "x".repeat(2048),
        "utf8",
      );
      const summary = await readDiskSummary(s.sandboxDir);
      expect(summary.dir).toBe(path.join(s.sandboxDir, "overlay"));
      expect(summary.stats.files).toBe(2);
      // sorted by agent id like disk.Store.List
      expect(summary.files.map((f) => f.agent_id)).toEqual([
        "a-agent",
        "b-agent",
      ]);
      expect(summary.stats.apparent_bytes).toBeGreaterThanOrEqual(
        2048 + 512 * 1024,
      );
      expect(summary.budget.max_vms).toBeGreaterThan(0);
      expect(summary.budget.total_bytes).toBe(
        summary.budget.max_vms * summary.budget.per_vm_bytes,
      );
    } finally {
      await s.restore();
    }
  });

  it("answers a zero summary for a missing store without throwing", async () => {
    const dir = await fs.mkdtemp(path.join(os.tmpdir(), "maq-sandbox-none-"));
    const summary = await readDiskSummary(path.join(dir, "nope"));
    await fs.rm(dir, { recursive: true, force: true });
    expect(summary.stats.files).toBe(0);
    expect(summary.stats.apparent_bytes).toBe(0);
    expect(summary.files).toEqual([]);
  });

  it("budget knobs read SANDBOX_MAX_VMS / SANDBOX_VM_DISK_MB", () => {
    vi.stubEnv("SANDBOX_MAX_VMS", "3");
    vi.stubEnv("SANDBOX_VM_DISK_MB", "256");
    const b = diskBudget();
    expect(b.max_vms).toBe(3);
    expect(b.per_vm_bytes).toBe(256 * 1024 * 1024);
  });
});

describe("gcDryRun", () => {
  it("flags overlays whose agent row is gone and mtime is old", async () => {
    const s = await tmpStore({ overlayAgent: "departed" });
    try {
      // age the overlay beyond the cutoff
      const old = new Date(Date.now() - 48 * 3600 * 1000);
      await fs.utimes(
        path.join(s.sandboxDir, "overlay", "departed.img"),
        old,
        old,
      );
      const pool = {
        query: vi.fn(async () => ({
          rows: [{ id: "live-agent" }],
        })),
      } as unknown as import("pg").Pool;
      const { candidates } = await gcDryRun(pool, {
        minAgeMs: 24 * 3600 * 1000,
        sandboxDir: s.sandboxDir,
      });
      expect(candidates.map((c) => c.agent_id)).toEqual(["departed"]);
    } finally {
      await s.restore();
    }
  });

  it("never flags active agents regardless of age", async () => {
    const s = await tmpStore({ overlayAgent: "live-agent" });
    try {
      const old = new Date(Date.now() - 48 * 3600 * 1000);
      await fs.utimes(
        path.join(s.sandboxDir, "overlay", "live-agent.img"),
        old,
        old,
      );
      const pool = {
        query: vi.fn(async () => ({
          rows: [{ id: "live-agent" }],
        })),
      } as unknown as import("pg").Pool;
      const { candidates } = await gcDryRun(pool, {
        minAgeMs: 24 * 3600 * 1000,
        sandboxDir: s.sandboxDir,
      });
      expect(candidates).toEqual([]);
    } finally {
      await s.restore();
    }
  });
});

describe("withVmState", () => {
  it("attaches vm info for runner_type='vm' rows and null for others", async () => {
    const s = await tmpStore({ withRunDir: true, instanceId: "vm-agent" });
    try {
      const agents = [
        {
          id: "vm-agent",
          runner: "vm",
          status: "running",
          tmux_window: "vm-agent",
        },
        {
          id: "tmux-agent",
          runner: "pi",
          status: "working",
          tmux_window: "0:1",
        },
      ];
      const enriched = await withVmState(agents, {
        runDir: s.runDir,
        sandboxDir: s.sandboxDir,
        scanner: async () => new Map(),
      });
      expect(enriched[0].vm?.state).toBe("stopped");
      expect(enriched[0].vm?.instance_id).toBe("vm-agent");
      expect(enriched[1].vm).toBeNull();
    } finally {
      await s.restore();
    }
  });

  it("falls back to the agent id as instance id when tmux_window is empty", async () => {
    const s = await tmpStore({ withRunDir: true, instanceId: "by-id" });
    try {
      const enriched = await withVmState(
        [
          {
            id: "by-id",
            runner: "vm",
            status: "running",
            tmux_window: "",
          },
        ],
        {
          runDir: s.runDir,
          sandboxDir: s.sandboxDir,
          scanner: async () => new Map(),
        },
      );
      expect(enriched[0].vm?.instance_id).toBe("by-id");
      expect(enriched[0].vm?.state).toBe("stopped");
    } finally {
      await s.restore();
    }
  });
});

describe("gcMinAgeRe", () => {
  it("accepts plain durations and rejects anything else", () => {
    expect(gcMinAgeRe.test("24h")).toBe(true);
    expect(gcMinAgeRe.test("30m")).toBe(true);
    expect(gcMinAgeRe.test("7d")).toBe(true);
    expect(gcMinAgeRe.test("0h")).toBe(false);
    expect(gcMinAgeRe.test("-1h")).toBe(false);
    expect(gcMinAgeRe.test("foo")).toBe(false);
    expect(gcMinAgeRe.test("24h; rm -rf /")).toBe(false);
  });
});
