// Freeze-watchdog bounds in force for this dashboard process (MAQ-343).
//
// The daemon resolves the same env trio in Go (pipeline.FreezeBoundsFromEnv
// + FreezeRespawnCapFromEnv). The dashboard is spawned by the maquinista
// supervisor, so it inherits the same environment; mirroring the defaults
// and the positive-duration validation here makes "why was my leg killed"
// answerable from the health card without journal archaeology.

export type WatchdogBounds = {
  /** Silence bound in milliseconds (MAQUINISTA_WATCHDOG_IDLE, default 30m). */
  idle_ms: number;
  /** Newborn grace in milliseconds (MAQUINISTA_WATCHDOG_SPAWN, default 10m). */
  spawn_ms: number;
  /** True-freeze retires per episode before a needs-human park
   * (MAQUINISTA_WATCHDOG_RESPAWN_CAP, default 3). */
  respawn_cap: number;
};

const DEFAULT_IDLE_MS = 30 * 60 * 1000;
const DEFAULT_SPAWN_MS = 10 * 60 * 1000;
const DEFAULT_RESPAWN_CAP = 3;

const UNIT_MS: Record<string, number> = {
  ns: 1 / 1_000_000,
  us: 1 / 1_000,
  "µs": 1 / 1_000,
  "μs": 1 / 1_000,
  ms: 1,
  s: 1_000,
  m: 60_000,
  h: 3_600_000,
};

/** parseGoDurationMs mirrors time.ParseDuration for the subset operators use
 * (e.g. "30m", "1h30m"). Returns null for malformed or non-positive values so
 * the caller keeps the Go daemon's fallback behavior. */
export function parseGoDurationMs(raw: string | undefined): number | null {
  const s = (raw ?? "").trim();
  if (s === "") return null;
  if (s === "0") return 0;

  let pos = 0;
  let total = 0;
  while (pos < s.length) {
    const m = /^(\d+(?:\.\d+)?)(ns|us|µs|μs|ms|s|m|h)/.exec(s.slice(pos));
    if (!m) return null;
    total += Number(m[1]) * UNIT_MS[m[2]];
    pos += m[0].length;
  }
  return total > 0 ? total : null;
}

function positiveInt(raw: string | undefined): number | null {
  if (raw === undefined || raw.trim() === "") return null;
  const n = Number(raw.trim());
  return Number.isInteger(n) && n > 0 ? n : null;
}

export function watchdogBoundsFromEnv(
  env: NodeJS.ProcessEnv = process.env,
): WatchdogBounds {
  return {
    idle_ms:
      parseGoDurationMs(env.MAQUINISTA_WATCHDOG_IDLE) ?? DEFAULT_IDLE_MS,
    spawn_ms:
      parseGoDurationMs(env.MAQUINISTA_WATCHDOG_SPAWN) ?? DEFAULT_SPAWN_MS,
    respawn_cap:
      positiveInt(env.MAQUINISTA_WATCHDOG_RESPAWN_CAP) ?? DEFAULT_RESPAWN_CAP,
  };
}
