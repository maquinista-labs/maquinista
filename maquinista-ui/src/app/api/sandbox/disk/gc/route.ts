import { NextResponse } from "next/server";
import { execFile } from "node:child_process";
import { promisify } from "node:util";

import { extractClientIp, rateLimit, writeAudit } from "@/lib/audit";
import { getPool } from "@/lib/db";
import { gcMinAgeRe, resolveMaquinistaBin } from "@/lib/sandbox";

const execFileP = promisify(execFile);

// POST /api/sandbox/disk/gc — surface the EXISTING GC verb
// (`maquinista sandbox disk gc --min-age <age> --yes`, MAQ-57) as a
// dashboard button (MAQ-58). No new GC logic lives here: the route
// execs the binary and reports what it printed. The binary path comes
// from MAQUINISTA_BIN (forwarded by cmd_dashboard.go); without it the
// route fails closed with a clear error rather than guessing paths.
//
// body: { min_age?: string } — default "24h", strictly validated.
export const dynamic = "force-dynamic";
export const revalidate = 0;

export async function POST(req: Request) {
  const ip = extractClientIp(req);
  // GC is a rare operator action; keep the limiter tight.
  const rl = rateLimit(`sandbox-gc:${ip ?? "local"}`, 6);
  if (!rl.allowed) {
    return NextResponse.json(
      { error: "rate_limited", retry_ms: rl.resetMs },
      { status: 429, headers: { "Retry-After": String(Math.ceil(rl.resetMs / 1000)) } },
    );
  }

  let minAge = "24h";
  try {
    const body = (await req.json().catch(() => ({}))) as { min_age?: unknown };
    if (
      body.min_age !== undefined &&
      !(typeof body.min_age === "string" && gcMinAgeRe.test(body.min_age))
    ) {
      return NextResponse.json(
        { error: "invalid_min_age", min_age: body.min_age },
        { status: 400 },
      );
    }
    if (typeof body.min_age === "string") minAge = body.min_age;
  } catch {
    return NextResponse.json({ error: "invalid_json" }, { status: 400 });
  }

  const bin = resolveMaquinistaBin();
  if (!bin) {
    return NextResponse.json(
      {
        error: "maquinista_bin_unavailable",
        hint: "MAQUINISTA_BIN not forwarded to the dashboard process",
      },
      { status: 503 },
    );
  }

  const pool = getPool();
  try {
    // Args array, no shell — min_age is regex-validated above anyway.
    const { stdout, stderr } = await execFileP(
      bin,
      ["sandbox", "disk", "gc", "--min-age", minAge, "--yes"],
      { timeout: 60_000, encoding: "utf8" },
    );
    const output = (stdout + (stderr ? `\n${stderr}` : "")).trim();
    await writeAudit(pool, {
      action: "sandbox.disk.gc",
      subject: { min_age: minAge, output: output.slice(0, 2000) },
      ok: true,
      ip,
    });
    return NextResponse.json({ ok: true, min_age: minAge, output });
  } catch (err) {
    const e = err as { code?: number; stdout?: string; stderr?: string; message?: string };
    const output = [e.stdout, e.stderr, e.message]
      .filter((s): s is string => typeof s === "string" && s.length > 0)
      .join("\n")
      .trim();
    await writeAudit(pool, {
      action: "sandbox.disk.gc",
      subject: { min_age: minAge },
      ok: false,
      error: `exit=${e.code ?? "?"} ${output.slice(0, 500)}`,
      ip,
    });
    return NextResponse.json(
      { error: "gc_failed", exit: e.code ?? null, output: output.slice(0, 2000) },
      { status: 500 },
    );
  }
}
