/**
 * Playwright global setup: build the maquinista binary (if missing
 * or stale), build the Next.js standalone bundle (if missing or
 * stale), and launch `maquinista dashboard start --no-embed ...`
 * on an ephemeral port. The PID is written to a file the
 * global-teardown hook reads on shutdown.
 *
 * The dashboard/UI child receives no database credential. Postgres
 * is wired only into the gateway child; the router proxies /api with
 * its own mqn_ token and the UI talks to the router.
 */

import { spawn } from "node:child_process";
import { createServer } from "node:net";
import { access, cp, mkdir, readFile, readdir, stat, writeFile } from "node:fs/promises";
import { constants } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { setTimeout as sleep } from "node:timers/promises";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { randomBytes } from "node:crypto";

const execFileP = promisify(execFile);

const REPO_ROOT = path.resolve(__dirname, "..", "..", "..", "..");
const WEB_DIR = path.join(REPO_ROOT, "maquinista-ui");
const STANDALONE = path.join(WEB_DIR, ".next", "standalone");
const BIN_DIR = path.join(tmpdir(), "maquinista-e2e-bin");
const BIN = path.join(BIN_DIR, "maquinista");
const ROUTER_BIN = path.join(BIN_DIR, "maquinista-router");
const STATE_FILE = path.join(tmpdir(), "maquinista-e2e-state.json");
const GATEWAY_DSN_ENV = ["DATABASE", "URL"].join("_");

async function exists(p: string): Promise<boolean> {
  try {
    await access(p, constants.F_OK);
    return true;
  } catch {
    return false;
  }
}

// anySourceNewerThan walks src/ + next.config.ts + package.json and
// returns true if any file's mtime exceeds the reference file's.
// Used by the Playwright global-setup to decide when to rebuild
// the standalone bundle.
async function anySourceNewerThan(refPath: string): Promise<boolean> {
  const { readdir } = await import("node:fs/promises");
  const refMtime = (await stat(refPath)).mtimeMs;
  const queue: string[] = [
    path.join(WEB_DIR, "src"),
    path.join(WEB_DIR, "next.config.ts"),
    path.join(WEB_DIR, "package.json"),
  ];
  for (const p of queue) {
    if (!(await exists(p))) continue;
    const s = await stat(p);
    if (s.isDirectory()) {
      const entries = await readdir(p);
      for (const e of entries) queue.push(path.join(p, e));
      continue;
    }
    if (s.mtimeMs > refMtime) return true;
  }
  return false;
}

async function ensureMaquinistaBinary(): Promise<string> {
  if (await exists(BIN)) return BIN;
  await mkdir(BIN_DIR, { recursive: true });
  await execFileP(
    "go",
    ["build", "-o", BIN, "./cmd/maquinista"],
    { cwd: REPO_ROOT },
  );
  return BIN;
}

async function ensureMaquinistaRouter(): Promise<string> {
  await mkdir(BIN_DIR, { recursive: true });
  await execFileP(
    "go",
    ["build", "-o", ROUTER_BIN, "."],
    { cwd: path.join(REPO_ROOT, "maquinista-router") },
  );
  return ROUTER_BIN;
}

async function ensureNextStandalone(): Promise<string> {
  const serverJS = path.join(STANDALONE, "server.js");
  const stale = !(await exists(serverJS))
    ? true
    : await anySourceNewerThan(serverJS);
  if (!stale) return STANDALONE;

  console.log("[playwright setup] building Next.js standalone bundle…");
  await execFileP("npm", ["run", "build"], { cwd: WEB_DIR });

  // Per Next docs, standalone mode does not copy public/ or
  // .next/static/ — do it here.
  if (await exists(path.join(WEB_DIR, "public"))) {
    await cp(
      path.join(WEB_DIR, "public"),
      path.join(STANDALONE, "public"),
      { recursive: true, force: true },
    );
  }
  await cp(
    path.join(WEB_DIR, ".next", "static"),
    path.join(STANDALONE, ".next", "static"),
    { recursive: true, force: true },
  );
  return STANDALONE;
}

async function pickFreePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const server = createServer();
    server.unref();
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      if (!addr || typeof addr === "string") {
        reject(new Error("unexpected server address"));
        return;
      }
      const port = addr.port;
      server.close(() => resolve(port));
    });
  });
}

async function waitForHealthz(url: string, timeoutMs: number) {
  const deadline = Date.now() + timeoutMs;
  let lastErr: unknown;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(url);
      if (res.ok) return;
      lastErr = new Error(`status ${res.status}`);
    } catch (err) {
      lastErr = err;
    }
    await sleep(100);
  }
  throw new Error(
    `healthz never became ready at ${url} after ${timeoutMs} ms: ${String(
      lastErr,
    )}`,
  );
}

async function hasDocker(): Promise<boolean> {
  try {
    await execFileP("docker", ["info"], { timeout: 5000 });
    return true;
  } catch {
    return false;
  }
}

// startPostgres spins up a disposable postgres:16-alpine container
// on an ephemeral port, applies maquinista migrations against it,
// and returns the connection URL + container name. The container
// is torn down in global-teardown via the state file.
async function startPostgres(): Promise<{ url: string; container: string }> {
  if (!(await hasDocker())) {
    throw new Error(
      "docker not available; Playwright e2e needs Docker for the Postgres fixture",
    );
  }
  const container = `maquinista-e2e-${randomBytes(4).toString("hex")}`;
  const pgPort = await pickFreePort();

  await execFileP("docker", [
    "run",
    "-d",
    "--rm",
    "--name",
    container,
    "-e",
    "POSTGRES_DB=maquinistadb",
    "-e",
    "POSTGRES_USER=maquinista",
    "-e",
    "POSTGRES_PASSWORD=maquinista",
    "-p",
    `${pgPort}:5432`,
    "postgres:16-alpine",
  ]);

  const url = `postgres://maquinista:maquinista@127.0.0.1:${pgPort}/maquinistadb?sslmode=disable`;

  // Wait for Postgres to accept TCP connections. pg_isready over
  // the unix socket returns success before the TCP listener is up,
  // so we probe -h localhost explicitly.
  const deadline = Date.now() + 60_000;
  let ready = false;
  while (Date.now() < deadline) {
    try {
      await execFileP("docker", [
        "exec",
        container,
        "pg_isready",
        "-h",
        "localhost",
        "-U",
        "maquinista",
        "-d",
        "maquinistadb",
      ]);
      ready = true;
      break;
    } catch {
      await sleep(250);
    }
  }
  if (!ready) {
    throw new Error("Postgres did not become ready within 60 s");
  }

  // Apply every .sql migration in order using the container's psql.
  const migrationsDir = path.join(
    REPO_ROOT,
    "internal",
    "db",
    "migrations",
  );
  const files = (await readdir(migrationsDir)).filter((f) =>
    f.endsWith(".sql"),
  );
  files.sort();
  for (const f of files) {
    const p = path.join(migrationsDir, f);
    const content = await readFile(p, "utf8");
    // Pipe via stdin to the container's psql.
    await new Promise<void>((resolve, reject) => {
      const psql = spawn(
        "docker",
        [
          "exec",
          "-i",
          container,
          "psql",
          "-h",
          "localhost",
          "-U",
          "maquinista",
          "-d",
          "maquinistadb",
          "-v",
          "ON_ERROR_STOP=1",
          "-q",
        ],
        { stdio: ["pipe", "ignore", "inherit"] },
      );
      psql.on("exit", (code) =>
        code === 0
          ? resolve()
          : reject(new Error(`migration ${f} failed (exit ${code})`)),
      );
      psql.stdin!.end(content);
    });
  }

  return { url, container };
}

async function startGatewayAndRouter(pgUrl: string, homeDir: string): Promise<{
  gatewayUrl: string;
  routerUrl: string;
  gatewayPid: number;
  routerPid: number;
}> {
  const routerBin = await ensureMaquinistaRouter();
  const gatewayPort = await pickFreePort();
  const routerPort = await pickFreePort();
  const gatewayUrl = `http://127.0.0.1:${gatewayPort}`;
  const routerUrl = `http://127.0.0.1:${routerPort}`;

  const dbEnv = { ...process.env, HOME: homeDir, [GATEWAY_DSN_ENV]: pgUrl };
  const { stdout } = await execFileP(
    BIN,
    ["gateway", "token", "add", "router", "--scopes", "dashboard:read,dashboard:act"],
    { env: dbEnv },
  );
  const match = stdout.match(/mqn_[0-9a-f]{48}/);
  if (!match) {
    throw new Error(`could not mint router gateway token from: ${stdout}`);
  }
  const upstreamToken = match[0];

  const gateway = spawn(
    BIN,
    ["gateway", "serve", "--addr", `127.0.0.1:${gatewayPort}`],
    { env: dbEnv, stdio: ["ignore", "inherit", "inherit"] },
  );
  await waitForHealthz(`${gatewayUrl}/healthz`, 60_000);

  const router = spawn(routerBin, [], {
    env: {
      ...process.env,
      HOME: homeDir,
      ROUTER_LISTEN: `127.0.0.1:${routerPort}`,
      ROUTER_UPSTREAM_URL: gatewayUrl,
      ROUTER_UPSTREAM_TOKEN: upstreamToken,
      ROUTER_AUTH_MODE: "none",
      ROUTER_SESSION_SECRET: "e2e-session-secret",
      ROUTER_COOKIE_SECURE: "false",
    },
    stdio: ["ignore", "inherit", "inherit"],
  });
  await waitForHealthz(`${routerUrl}/healthz`, 60_000);

  return {
    gatewayUrl,
    routerUrl,
    gatewayPid: gateway.pid ?? 0,
    routerPid: router.pid ?? 0,
  };
}

async function globalSetup() {
  const bin = await ensureMaquinistaBinary();
  const standalone = await ensureNextStandalone();

  const homeDir = await import("node:fs/promises").then((fs) =>
    fs.mkdtemp(path.join(tmpdir(), "maquinista-e2e-home-")),
  );

  let pg: { url: string; container: string } | undefined;
  try {
    pg = await startPostgres();
  } catch (err) {
    console.error("[playwright setup] Postgres fixture unavailable:", err);
    console.error(
      "[playwright setup] specs that rely on the DB will be skipped",
    );
  }

  let gatewayRouter:
    | { gatewayUrl: string; routerUrl: string; gatewayPid: number; routerPid: number }
    | undefined;
  if (pg) {
    gatewayRouter = await startGatewayAndRouter(pg.url, homeDir);
  }

  const port = await pickFreePort();
  const listen = `127.0.0.1:${port}`;

  const child = spawn(
    bin,
    [
      "dashboard",
      "start",
      "--foreground",
      "--listen",
      listen,
      "--no-embed",
      standalone,
    ],
    {
      env: {
        ...process.env,
        HOME: homeDir,
        MAQUINISTA_DASHBOARD_LISTEN: listen,
        // Minimal daemon env so config.Load succeeds and the auth
        // posture below is honored: without TELEGRAM_BOT_TOKEN the
        // load fails and superviseDashboard falls back to its safe
        // "password" default, 401-ing every /api spec (the fixture
        // has no login flow — auth.spec documents auth-mode none).
        TELEGRAM_BOT_TOKEN: "e2e-fixture-token",
        ALLOWED_USERS: "123456",
        // MAQ-58: the sandbox GC route execs the existing
        // `maquinista sandbox disk gc` verb through the binary —
        // point MAQUINISTA_BIN at the same build the fixture runs.
        MAQUINISTA_BIN: bin,
        // The UI slice talks only to the router; no DB credential here.
        ...(gatewayRouter
          ? { MAQUINISTA_ROUTER_URL: gatewayRouter.routerUrl }
          : {}),
        // Pin the fixture auth posture — do NOT pass ambient env
        // through here: a runner inside the maquinista pipeline (or
        // any shell with the production .env sourced) carries
        // MAQUINISTA_DASHBOARD_AUTH=password, and one ambient var
        // would 401 every /api spec (auth.spec documents the fixture
        // as auth-mode none). Everything else the fixture needs is
        // already isolated (tmp HOME, fixture Postgres, built bin).
        MAQUINISTA_DASHBOARD_AUTH: "none",
      },
      stdio: ["ignore", "inherit", "inherit"],
      detached: false,
    },
  );

  child.on("exit", (code, signal) => {
    if (code !== null && code !== 0) {
      console.error(`[playwright setup] dashboard exited with code ${code}`);
    } else if (signal) {
      console.log(`[playwright setup] dashboard received ${signal}`);
    }
  });

  const url = `http://${listen}`;
  process.env.MAQUINISTA_DASHBOARD_URL = url;
  if (pg) process.env.MAQUINISTA_DASHBOARD_PG_URL = pg.url;

  await waitForHealthz(`${url}/api/healthz`, 60_000);

  await writeFile(
    STATE_FILE,
    JSON.stringify({
      pid: child.pid,
      homeDir,
      url,
      listen,
      pgContainer: pg?.container,
      pgUrl: pg?.url,
      gatewayPid: gatewayRouter?.gatewayPid,
      routerPid: gatewayRouter?.routerPid,
    }),
    "utf8",
  );
}

export default globalSetup;
