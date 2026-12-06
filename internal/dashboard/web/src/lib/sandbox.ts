// Read-only access to the sandbox substrate for the dashboard (task
// MAQ-58, ADR-0010/0012: microVM agents are first-class dashboard
// citizens).
//
// The VM registry in Postgres is P5+ (internal/sandbox/firecracker
// package doc); today the authority for VM instance state is the
// sandbox store on the host filesystem:
//
//   <runDir>/<instanceId>/            per-VM run dir (launcher)
//     config.json                     written at launch → boot age
//     api.sock / vmux.sock            FC api + vsock muxer sockets
//     snapshot-*                      FC snapshot artifacts (hibernation)
//   <sandboxDir>/overlay/<agentID>.img  per-agent writable overlay (P2)
//
// This module mirrors the Go paths (internal/config defaults,
// internal/sandbox/disk store layout, firecracker launcher layout)
// and derives everything read-only. It writes nothing to the store
// and never talks to the VMs; the only write path in the whole
// surface is the GC route, which shells out to the EXISTING
// `maquinista sandbox disk gc` verb (no new GC logic).
//
// Instance-state derivation (displayed when the store knows it):
//   running    — a live firecracker process references this run dir
//   adopted    — VM alive but agents.status='stopped': the daemon has
//                not yet promoted the row (reconcile adoptLiveAgent /
//                promoteAdoptedAgent does that); this is the window
//                operators need to see ("VM up, agent parked")
//   hibernated — no live process, FC snapshot artifacts present
//   stopped    — run dir exists, no live process, no snapshot
//   absent     — nothing on disk for this instance
// Anything the store cannot answer renders as absent/null in the UI
// — the dashboard never guesses.

import { promises as fs } from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";

import type { Pool } from "pg";

import type {
  EgressAuditRow,
  EgressRule,
  OverlayFile,
  SandboxDiskSummary,
  VmInfo,
  VmInstanceState,
} from "@/lib/types";

// --- path resolution (mirrors internal/config defaults) --------------------

function expandHome(p: string): string {
  if (p === "~") return os.homedir();
  if (p.startsWith("~/")) return path.join(os.homedir(), p.slice(2));
  return p;
}

// resolveSandboxDir mirrors config.Load: MAQUINISTA_SANDBOX_DIR env,
// default <MAQUINISTA_DIR>/sandbox, itself defaulting to ~/.maquinista.
export function resolveSandboxDir(): string {
  const env = process.env.MAQUINISTA_SANDBOX_DIR?.trim();
  if (env) return expandHome(env);
  const dir = process.env.MAQUINISTA_DIR?.trim() || "~/.maquinista";
  return path.join(expandHome(dir), "sandbox");
}

// resolveRunDir mirrors config.Load: MAQUINISTA_SANDBOX_RUN_DIR env,
// default ~/sandbox-run (P4 layout — the firecracker provider's RunDir).
export function resolveRunDir(): string {
  const env = process.env.MAQUINISTA_SANDBOX_RUN_DIR?.trim();
  if (env) return expandHome(env);
  return path.join(os.homedir(), "sandbox-run");
}

// resolveMaquinistaBin: the GC route shells out to the maquinista
// binary. cmd_dashboard.go forwards MAQUINISTA_BIN (config.Load's
// resolution: env or os.Executable) to the Node child; without it the
// dashboard cannot run the verb and says so instead of guessing.
export function resolveMaquinistaBin(): string | null {
  const bin = process.env.MAQUINISTA_BIN?.trim();
  return bin ? bin : null;
}

// --- VM instance state -----------------------------------------------------

// VmProcScanner maps instanceId → pid for every live firecracker
// process under runDir. The production implementation scans /proc
// (Linux only — barceloneta is); tests inject a fake. On platforms
// without /proc the scanner answers empty and states degrade to
// stopped/absent, never to a wrong "running".
export type VmProcScanner = (runDir: string) => Promise<Map<string, number>>;

// scanProcForVm: one /proc pass. The launcher boots FC with
// `--api-sock <runDir>/<id>/api.sock --config-file <runDir>/<id>/config.json`,
// so the `--config-file` argument names the per-instance run dir.
async function scanProcForVm(runDir: string): Promise<Map<string, number>> {
  const out = new Map<string, number>();
  let entries: string[];
  try {
    entries = await fs.readdir("/proc");
  } catch {
    return out; // not Linux (or /proc unavailable)
  }
  await Promise.all(
    entries.map(async (e) => {
      const pid = Number(e);
      if (!Number.isInteger(pid) || pid <= 0) return;
      let cmdline: string;
      try {
        cmdline = await fs.readFile(path.join("/proc", e, "cmdline"), "utf8");
      } catch {
        return; // vanished or not readable
      }
      const args = cmdline.split("\0");
      const cfgIdx = args.indexOf("--config-file");
      if (cfgIdx < 0 || cfgIdx + 1 >= args.length) return;
      const cfgPath = args[cfgIdx + 1];
      if (!cfgPath.startsWith(runDir + path.sep)) return;
      const instanceId = path.basename(path.dirname(cfgPath));
      if (instanceId) out.set(instanceId, pid);
    }),
  );
  return out;
}

// prodScanner is exported so callers get the default lazily and tests
// can swap it. Overridable for unit tests only.
let procScanner: VmProcScanner = scanProcForVm;

/** @internal test seam — swap the /proc scanner. */
export function setProcScanner(s: VmProcScanner | null): void {
  procScanner = s ?? scanProcForVm;
}

// scanVmProcesses: production scanner entry point (one /proc pass).
// Both the list enrichment and the single-agent route use it.
export function scanVmProcesses(): Promise<Map<string, number>> {
  return procScanner(resolveRunDir());
}

async function fileExists(p: string): Promise<boolean> {
  try {
    await fs.stat(p);
    return true;
  } catch {
    return false;
  }
}

async function fileMtime(p: string): Promise<Date | null> {
  try {
    return (await fs.stat(p)).mtime;
  } catch {
    return null;
  }
}

async function hasSnapshotArtifacts(dir: string): Promise<boolean> {
  let entries: string[];
  try {
    entries = await fs.readdir(dir);
  } catch {
    return false;
  }
  return entries.some((e) => e.startsWith("snapshot"));
}

// deriveVmState: the pure decision table (unit-tested directly).
// agentStatus is agents.status for the owning row.
export function deriveVmState(
  opts: {
    alive: boolean;
    agentStatus: string;
    runDirExists: boolean;
    snapshot: boolean;
  },
): VmInstanceState {
  if (opts.alive) {
    // VM up; a parked row means the daemon hasn't promoted it yet —
    // the "adopted" window (see module doc).
    return opts.agentStatus === "stopped" ? "adopted" : "running";
  }
  if (opts.snapshot) return "hibernated";
  if (opts.runDirExists) return "stopped";
  return "absent";
}

// vmInfoFor derives the full VM panel payload for one agent. instanceId
// is the provider instance id (agents.tmux_window carries it for VM
// rows — reconcile_agents.go). overlayKey is the disk-store key; VM
// spawns use the agent id for both, but they are separate concepts so
// both are passed.
export async function vmInfoFor(opts: {
  runDir: string;
  sandboxDir: string;
  instanceId: string;
  agentId: string;
  agentStatus: string;
  procs: Map<string, number>;
}): Promise<VmInfo> {
  const instDir = path.join(opts.runDir, opts.instanceId);
  // The launcher creates the run dir before the FC process starts, so
  // dir presence alone means "launched at least once on this store".
  const runDirExists = await fileExists(instDir);
  const snapshot = runDirExists
    ? await hasSnapshotArtifacts(instDir)
    : false;
  const state = deriveVmState({
    alive: opts.procs.has(opts.instanceId),
    agentStatus: opts.agentStatus,
    runDirExists,
    snapshot,
  });
  const bootedAt =
    state === "absent"
      ? null
      : ((await fileMtime(path.join(instDir, "config.json")))?.toISOString() ??
        null);
  return {
    instance_id: opts.instanceId,
    state,
    booted_at: bootedAt,
    overlay: await readOverlay(opts.sandboxDir, opts.agentId),
  };
}

// --- overlay disk store (read-only mirror of internal/sandbox/disk) --------

async function readOverlay(
  sandboxDir: string,
  agentId: string,
): Promise<OverlayFile | null> {
  const p = path.join(sandboxDir, "overlay", `${agentId}.img`);
  let st;
  try {
    st = await fs.stat(p);
  } catch {
    return null;
  }
  return {
    agent_id: agentId,
    path: p,
    apparent_bytes: Number(st.size),
    allocated_bytes: await allocatedBytes(st),
    mod_time: st.mtime.toISOString(),
  };
}

// allocatedBytes mirrors disk.AllocatedOf: st_blocks * 512 on sparse-
// friendly filesystems (holes are free). Node exposes blocks only via
// the Linux/BSD statx fields on st (numbers or bigint depending on
// build); tolerate both, fall back to apparent size.
async function allocatedBytes(st: import("node:fs").Stats): Promise<number> {
  const blocks = (st as unknown as { blocks?: number | bigint }).blocks;
  if (typeof blocks === "number" && Number.isFinite(blocks)) {
    return blocks * 512;
  }
  if (typeof blocks === "bigint") {
    return Number(blocks) * 512;
  }
  return Number(st.size);
}

// Budget knobs. SANDBOX_MAX_VMS is the plan-level fleet cap
// (plans/draft/sandbox-deployment.md §6, run-log P0: 8 × 512 MiB on
// barceloneta); SANDBOX_VM_DISK_MB is the per-agent overlay budget.
// Both are display-only here — admission control (P6) is the enforcer.
export function diskBudget(): { max_vms: number; per_vm_bytes: number } {
  const maxVms = Number(process.env.SANDBOX_MAX_VMS) || 8;
  const perVmMb = Number(process.env.SANDBOX_VM_DISK_MB) || 512;
  return {
    max_vms: maxVms > 0 ? Math.floor(maxVms) : 8,
    per_vm_bytes: perVmMb > 0 ? Math.floor(perVmMb) * 1024 * 1024 : 512 * 1024 * 1024,
  };
}

// readDiskSummary mirrors `maquinista sandbox disk ls --json`
// ({dir, stats, files}) plus the display budget. Read-only: it stats
// the overlay dir and never mutates it.
export async function readDiskSummary(
  sandboxDir = resolveSandboxDir(),
): Promise<SandboxDiskSummary> {
  const overlayDir = path.join(sandboxDir, "overlay");
  const files: OverlayFile[] = [];
  let entries: string[];
  try {
    entries = await fs.readdir(overlayDir);
  } catch {
    entries = []; // no store yet — zero everything, keep the shape
  }
  for (const e of entries) {
    if (!e.endsWith(".img")) continue;
    const agentId = e.slice(0, -".img".length);
    const f = await readOverlay(sandboxDir, agentId);
    if (f) files.push(f);
  }
  files.sort((a, b) => a.agent_id.localeCompare(b.agent_id));

  const stats = {
    files: files.length,
    apparent_bytes: files.reduce((n, f) => n + f.apparent_bytes, 0),
    allocated_bytes: files.reduce((n, f) => n + f.allocated_bytes, 0),
    free_bytes: await freeBytes(overlayDir),
  };
  const budget = diskBudget();
  return {
    dir: overlayDir,
    stats,
    budget: { ...budget, total_bytes: budget.max_vms * budget.per_vm_bytes },
    files,
  };
}

async function freeBytes(dir: string): Promise<number | null> {
  // fs.statfs landed in Node 18.15/19.6; optional so older builds
  // simply omit the number.
  const fsMod = fs as typeof fs & {
    statfs?: (p: string) => Promise<{ bavail: number; bsize: number }>;
  };
  if (typeof fsMod.statfs !== "function") return null;
  try {
    const s = await fsMod.statfs(dir);
    return s.bavail * s.bsize;
  } catch {
    return null;
  }
}

// --- enrichment for agent lists ---------------------------------------------

type AgentLike = {
  id: string;
  runner: string;
  status: string;
  tmux_window: string | null;
};

// withVmState attaches the `vm` field to every VM-backed agent row
// (runner_type='vm' — the monitor's window-ownership marker,
// reconcile adoptLiveAgent). tmux rows keep vm: null. One /proc pass
// per call; the store is stat-ed per VM agent only.
export async function withVmState<T extends AgentLike>(
  agents: T[],
  opts: { runDir?: string; sandboxDir?: string; scanner?: VmProcScanner } = {},
): Promise<(T & { vm: VmInfo | null })[]> {
  const runDir = opts.runDir ?? resolveRunDir();
  const sandboxDir = opts.sandboxDir ?? resolveSandboxDir();
  const scan = opts.scanner ?? procScanner;
  const vmRows = agents.filter((a) => a.runner === "vm");
  if (vmRows.length === 0) {
    return agents.map((a) => ({ ...a, vm: null }));
  }
  const procs = await scan(runDir);
  return Promise.all(
    agents.map(async (a) => {
      if (a.runner !== "vm") return { ...a, vm: null };
      const instanceId = a.tmux_window || a.id;
      return {
        ...a,
        vm: await vmInfoFor({
          runDir,
          sandboxDir,
          instanceId,
          agentId: a.id,
          agentStatus: a.status,
          procs,
        }),
      };
    }),
  );
}

// --- egress audit (DB: migration 043) ----------------------------------------

// listEgressRules reads the agent's allowlist. Read-only.
export async function listEgressRules(
  pool: Pool,
  agentId: string,
): Promise<EgressRule[]> {
  const { rows } = await pool.query(
    `
    SELECT agent_id, host, scheme, COALESCE(credential_ref, '') AS credential_ref
    FROM sandbox_egress_rules
    WHERE agent_id = $1
    ORDER BY host, scheme
    `,
    [agentId],
  );
  return rows.map((r) => ({
    agent_id: r.agent_id,
    host: r.host,
    scheme: r.scheme,
    credential_ref: r.credential_ref || null,
  }));
}

export type EgressAuditOpts = {
  agentId?: string;
  limit?: number;
};

// listEgressAudit reads the proxy's audit trail — newest first. The
// LEFT JOIN keeps rows whose agent has since been deleted: this is a
// security log and must outlive agent rows (migration 043). Fail-
// closed rows (allowed=false — the isolation proof) ride along with
// everything else; the UI highlights them.
export async function listEgressAudit(
  pool: Pool,
  opts: EgressAuditOpts = {},
): Promise<EgressAuditRow[]> {
  const limit = Math.min(opts.limit ?? 50, 200);
  const params: unknown[] = [];
  let where = "";
  if (opts.agentId) {
    params.push(opts.agentId);
    where = `WHERE e.agent_id = $${params.length}`;
  }
  const { rows } = await pool.query(
    `
    SELECT e.id, e.agent_id, a.handle AS agent_handle, e.ts,
           e.host, e.method, e.path, e.allowed, e.reason, e.status, e.bytes
    FROM sandbox_egress_audit e
    LEFT JOIN agents a ON a.id = e.agent_id
    ${where}
    ORDER BY e.ts DESC
    LIMIT ${limit}
    `.trim(),
    params,
  );
  return rows.map((r) => ({
    id: Number(r.id),
    agent_id: r.agent_id,
    agent_handle: r.agent_handle ?? null,
    ts: r.ts.toISOString ? r.ts.toISOString() : String(r.ts),
    host: r.host,
    method: r.method,
    path: r.path,
    allowed: Boolean(r.allowed),
    reason: r.reason,
    status: r.status === null ? null : Number(r.status),
    bytes: r.bytes === null ? null : Number(r.bytes),
  }));
}

// --- GC (surfaces the existing verb; no new GC logic) ------------------------

// gcDryRun computes what `maquinista sandbox disk gc --min-age` would
// remove: overlay files whose agent row is gone AND whose mtime is
// older than minAgeMs — the same filter as disk.Store.GC, evaluated
// read-only for display next to the button.
export async function gcDryRun(
  pool: Pool,
  opts: { minAgeMs: number; sandboxDir?: string } = {
    minAgeMs: 24 * 3600 * 1000,
  },
): Promise<{ candidates: OverlayFile[] }> {
  const { rows } = await pool.query(`SELECT id FROM agents`);
  const active = new Set(rows.map((r) => String(r.id).trim()));
  const summary = await readDiskSummary(opts.sandboxDir);
  const cutoff = Date.now() - opts.minAgeMs;
  const candidates = summary.files.filter(
    (f) =>
      !active.has(f.agent_id) &&
      new Date(f.mod_time).getTime() < cutoff,
  );
  return { candidates };
}

// gcMinAgeRe: what the route accepts for --min-age. Strict on purpose:
// this string is passed to the maquinista binary as an argument.
export const gcMinAgeRe = /^[1-9][0-9]*(s|m|h|d)$/;

// The socket probe is only needed if liveness ever has to fall back to
// the muxer socket (kept for parity with the provider's Attach probe;
// currently unused by the derivation above, which trusts the process
// table). Keep the helper tested + documented so the fallback stays
// one import away.
export function probeMuxerSocket(sockPath: string, timeoutMs = 500): Promise<boolean> {
  return new Promise((resolve) => {
    const conn = net.connect({ path: sockPath });
    const done = (ok: boolean) => {
      conn.destroy();
      resolve(ok);
    };
    conn.setTimeout(timeoutMs);
    conn.once("connect", () => done(true));
    conn.once("timeout", () => done(false));
    conn.once("error", () => done(false));
  });
}
