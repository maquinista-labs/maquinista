import { execFile } from "node:child_process";
import { rm, readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { promisify } from "node:util";

const execFileP = promisify(execFile);
const STATE_FILE = path.join(tmpdir(), "maquinista-e2e-state.json");

async function globalTeardown() {
  let state:
    | {
        pid: number;
        homeDir: string;
        pgContainer?: string;
        gatewayPid?: number;
        routerPid?: number;
      }
    | undefined;
  try {
    state = JSON.parse(await readFile(STATE_FILE, "utf8"));
  } catch {
    return; // setup never completed
  }
  if (!state) return;

  const pids = [state.pid, state.routerPid, state.gatewayPid].filter(
    (pid): pid is number => typeof pid === "number" && pid > 0,
  );
  for (const pid of pids) {
    try {
      process.kill(pid, "SIGTERM");
    } catch {
      // already dead
    }
  }

  const deadline = Date.now() + 10_000;
  while (Date.now() < deadline) {
    const alive = pids.filter((pid) => {
      try {
        process.kill(pid, 0);
        return true;
      } catch {
        return false;
      }
    });
    if (alive.length === 0) break;
    await new Promise((r) => setTimeout(r, 100));
  }
  for (const pid of pids) {
    try {
      process.kill(pid, "SIGKILL");
    } catch {
      /* already gone */
    }
  }

  if (state.pgContainer) {
    try {
      await execFileP("docker", ["rm", "-f", state.pgContainer]);
    } catch {
      /* best-effort */
    }
  }

  try {
    await rm(state.homeDir, { recursive: true, force: true });
  } catch {
    /* best-effort */
  }
  try {
    await rm(STATE_FILE);
  } catch {
    /* ditto */
  }
}

export default globalTeardown;
