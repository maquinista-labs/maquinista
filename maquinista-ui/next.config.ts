import type { NextConfig } from "next";

/**
 * Next.js configuration for the maquinista dashboard.
 *
 * `output: 'standalone'` emits a self-contained server bundle at
 * `.next/standalone/` for the `maquinista-ui` container image. The agent
 * binary no longer embeds or serves this bundle (MAQ-89). Launch with
 * `node .next/standalone/server.js`.
 *
 * Per Next 16 docs, the standalone output does not copy `public/` or
 * `.next/static/`; the Dockerfile (and the e2e fixture) copies them next to
 * `server.js`.
 */
const nextConfig: NextConfig = {
  output: "standalone",
};

export default nextConfig;
