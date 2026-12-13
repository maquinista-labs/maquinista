import type { NextConfig } from "next";

/**
 * Next.js configuration for the maquinista dashboard.
 *
 * `output: 'standalone'` is the load-bearing setting for this
 * project: Next emits a self-contained server bundle at
 * `.next/standalone/` that the agent binary embeds via `//go:embed`
 * during migration and extracts at `maquinista dashboard start`.
 * Launch with `node .next/standalone/server.js`.
 *
 * Per Next 16 docs, the standalone output does not copy `public/`
 * or `.next/static/`; the root Makefile's tarball rule runs the copy
 * before packaging `internal/dashboard/standalone.tgz`.
 */
const nextConfig: NextConfig = {
  output: "standalone",
};

export default nextConfig;
