import { describe, expect, it } from "vitest";
import { existsSync, readFileSync, statSync } from "node:fs";
import { resolve } from "node:path";

import manifest from "../../src/app/manifest";
import { THEME_COLORS } from "../../src/lib/design-tokens";
import { config } from "../../src/middleware";

// vitest runs with cwd = maquinista-ui (same convention as deploy.test.ts).
const read = (path: string) => readFileSync(resolve(process.cwd(), path), "utf8");

describe("PWA installability (MAQ-446, brisar recipe)", () => {
  it("manifest: standalone, same-origin start, dark splash colors", () => {
    const m = manifest();
    expect(m.name).toBe("maquinista");
    expect(m.short_name).toBe("maquinista");
    expect(m.display).toBe("standalone");
    expect(m.start_url).toBe("/");
    expect(m.scope).toBe("/");
    expect(m.background_color).toBe(THEME_COLORS.dark.background);
    expect(m.theme_color).toBe(THEME_COLORS.dark.theme);
  });

  it("manifest: carries 192+512 icons in any and maskable purposes", () => {
    const m = manifest();
    const icons = m.icons ?? [];
    const byPurpose = new Set(icons.map((i) => i.purpose));
    expect(byPurpose.has("any")).toBe(true);
    expect(byPurpose.has("maskable")).toBe(true);
    for (const purpose of ["any", "maskable"] as const) {
      for (const size of ["192x192", "512x512"]) {
        const hit = icons.find((i) => i.purpose === purpose && i.sizes === size);
        expect(hit, `${purpose} ${size}`).toBeDefined();
      }
    }
  });

  it("icon files referenced by the manifest exist in public/", () => {
    const m = manifest();
    for (const icon of m.icons ?? []) {
      const path = resolve(process.cwd(), "public", String(icon.src).replace(/^\//, ""));
      expect(existsSync(path), icon.src).toBe(true);
      expect(statSync(path).size).toBeGreaterThan(1000);
    }
  });

  it("layout wires the manifest link, iOS web-app meta and apple icon", () => {
    const layout = read("src/app/layout.tsx");
    expect(layout).toContain('manifest: "/manifest.webmanifest"');
    expect(layout).toContain("appleWebApp");
    expect(layout).toContain('"/apple-touch-icon.png"');
    // the client component that registers the worker is mounted in the shell
    expect(layout).toContain("<PwaRegister />");
  });

  it("middleware regex serves sw.js/icon assets outside the auth gate", () => {
    const re = new RegExp(config.matcher[0]);
    // Next matcher: a MATCH means middleware runs. Exclusions are negative
    // lookaheads, so PWA shell assets must NOT match => auth gate skipped.
    expect(re.test("/sw.js")).toBe(false);
    expect(re.test("/icon-192.png")).toBe(false);
    expect(re.test("/apple-touch-icon.png")).toBe(false);
    expect(re.test("/manifest.webmanifest")).toBe(false);
    // dashboard pages still gated
    expect(re.test("/")).toBe(true);
    expect(re.test("/api/agents")).toBe(true);
  });

  it("Dockerfile ships public/ in the standalone image", () => {
    const dockerfile = read("Dockerfile");
    expect(dockerfile).toContain("/app/public ./public");
  });

  it("sw.js has NO fetch handler (SSE streams must bypass the worker)", () => {
    const sw = read("public/sw.js");
    expect(sw).not.toMatch(/addEventListener\(\s*["']fetch["']/);
    expect(sw).not.toContain("respondWith");
  });
});

describe("branding surfaces (MAQ-497)", () => {
  it("ships a multi-size favicon.ico derived from the mark", () => {
    const ico = readFileSync(resolve(process.cwd(), "src/app/favicon.ico"));
    // ICONDIR: reserved=0, type=1 (icon), count=N; then one 16-byte entry each.
    expect(ico.readUInt16LE(0)).toBe(0);
    expect(ico.readUInt16LE(2)).toBe(1);
    const count = ico.readUInt16LE(4);
    expect(count).toBeGreaterThanOrEqual(3);
    const sizes = new Set<number>();
    for (let i = 0; i < count; i++) {
      const entry = 6 + i * 16;
      sizes.add(ico[entry] === 0 ? 256 : ico[entry]);
      expect(ico.readUInt16LE(entry + 4)).toBe(1); // planes
      expect(ico.readUInt16LE(entry + 6)).toBe(32); // bits per pixel
      expect(ico.readUInt32LE(entry + 8)).toBeGreaterThan(100); // bytes
    }
    for (const size of [16, 32, 48]) {
      expect(sizes.has(size), `${size}px`).toBe(true);
    }
  });

  it("auth page renders the mark above the title", () => {
    const auth = read("src/app/auth/page.tsx");
    expect(auth).toContain('src="/icon-192.png"');
    expect(auth).toContain('alt="maquinista"');
    expect(auth).toContain("width={48}");
    // The logo must come before the heading in document order.
    expect(auth.indexOf('alt="maquinista"')).toBeLessThan(
      auth.indexOf("<h1"),
    );
  });
});
