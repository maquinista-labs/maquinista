// Auth primitives for the dashboard. Phase 6 of
// plans/active/dashboard.md.
//
// Four modes controlled by env MAQUINISTA_DASHBOARD_AUTH:
//   "none"     — bind to loopback, no auth (default)
//   "password" — username + PBKDF2-SHA256; cookie session
//   "identity" — membership identity session (MAQ-383); the router forwards
//                 the verified username as X-Maquinista-Identity. Password
//                 remains the credential fallback until the Telegram/widget
//                 mint is wired.
//   "telegram" — magic-link via the bot (stub; returns 501 until
//                 the bot→dashboard wiring lands).
//
// Deliberately small: pbkdf2 from node:crypto, cookie-signed token,
// tables defined in migration 026.

import { pbkdf2Sync, randomBytes, timingSafeEqual, createHash } from "node:crypto";

const DEFAULT_ITER = 600_000;

export type AuthMode = "none" | "password" | "identity" | "telegram";

export function authMode(): AuthMode {
  const raw = (process.env.MAQUINISTA_DASHBOARD_AUTH ?? "none").toLowerCase();
  if (raw === "password" || raw === "identity" || raw === "telegram") return raw;
  return "none";
}

// --- password hashing ------------------------------------------------------

export function hashPassword(password: string, salt?: string, iter = DEFAULT_ITER) {
  const s = salt ?? randomBytes(16).toString("hex");
  const derived = pbkdf2Sync(password, s, iter, 32, "sha256").toString("hex");
  return { hash: derived, salt: s, iter };
}

export function verifyPassword(
  password: string,
  hash: string,
  salt: string,
  iter = DEFAULT_ITER,
): boolean {
  const derived = pbkdf2Sync(password, salt, iter, 32, "sha256");
  const expected = Buffer.from(hash, "hex");
  if (derived.length !== expected.length) return false;
  return timingSafeEqual(derived, expected);
}

// --- session tokens --------------------------------------------------------

// Token: a random opaque string; we store sha256(token) in the DB
// so a DB leak doesn't expose session tokens.
export function newSessionToken(): { token: string; hash: string } {
  const token = randomBytes(32).toString("hex");
  const hash = createHash("sha256").update(token).digest("hex");
  return { token, hash };
}

export function hashToken(token: string): string {
  return createHash("sha256").update(token).digest("hex");
}

export const SESSION_COOKIE = "maquinista_dash_session";
export const SESSION_TTL_MS = 12 * 60 * 60 * 1000; // 12 h

// Password hashing and session-cookie token helpers are pure crypto. The
// UI slice has no database credential; session verification lives in the
// router (stateless HMAC cookie) and operator credentials arrive as a
// mounted secret there.
export function isLocked(locked_until: Date | null): boolean {
  return locked_until !== null && locked_until.getTime() > Date.now();
}
