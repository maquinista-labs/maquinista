import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

import manifest from "../../src/app/manifest";
import {
  DEFAULT_THEME,
  THEME_COLORS,
} from "../../src/lib/design-tokens";

// Vitest runs with cwd = maquinista-ui (same convention as pwa.test.ts).
const read = (path: string) => readFileSync(resolve(process.cwd(), path), "utf8");

describe("design tokens (MAQ-453, ADR-0028 UI-3)", () => {
  const tokens = read("src/app/tokens.css");
  const globals = read("src/app/globals.css");
  const design = read("DESIGN.md");
  const layout = read("src/app/layout.tsx");

  it("wires an owned Tailwind 4 token file into the app stylesheet", () => {
    expect(globals).toContain('@import "./tokens.css";');
    expect(tokens).toContain("@theme");
    expect(tokens).toContain("@theme inline");
    // The semantic aliases component classes rely on.
    for (const token of [
      "--color-status-success",
      "--color-status-warning",
      "--color-status-danger",
      "--color-status-info",
      "--color-status-neutral",
      "--color-backend-vm",
      "--color-overlay",
    ]) {
      expect(tokens).toContain(token);
    }
  });

  it("is dark-first with system/light still available", () => {
    expect(DEFAULT_THEME).toBe("dark");
    expect(layout).toContain("defaultTheme={DEFAULT_THEME}");
    expect(layout).toContain("enableSystem");
    // The default canvas is dark even before next-themes hydrates.
    expect(tokens).toMatch(/:root,\s*\.dark\s*\{[\s\S]*?color-scheme: dark/);
    expect(tokens).toMatch(/\.light\s*\{[\s\S]*?color-scheme: light/);
  });

  it("keeps PWA and document theme colours on the shared token source", () => {
    const m = manifest();
    expect(m.background_color).toBe(THEME_COLORS.dark.background);
    expect(m.theme_color).toBe(THEME_COLORS.dark.theme);
    expect(tokens).toContain(`--background: ${THEME_COLORS.dark.background};`);
    expect(tokens).toContain(`--background: ${THEME_COLORS.light.background};`);
    // Viewport metadata is server-rendered before the active theme is known;
    // it must match the dark-first default rather than the OS preference.
    expect(layout).toContain("THEME_COLORS.dark.theme");
    expect(layout).not.toContain("THEME_COLORS.light.theme");
  });

  it("keeps input/border boundaries at WCAG 3:1 against background and card", () => {
    const block = (selector: RegExp) => {
      const match = tokens.match(selector);
      if (!match) throw new Error(`missing theme block ${selector}`);
      return match[1];
    };
    const value = (theme: string, token: string) => {
      const match = theme.match(new RegExp(`${token}:\\s*(#[0-9a-fA-F]{6});`));
      if (!match) throw new Error(`missing ${token}`);
      return match[1];
    };
    const channel = (c: number) => {
      const s = c / 255;
      return s <= 0.04045 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
    };
    const luminance = (hex: string) => {
      const rgb = [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16));
      return (
        0.2126 * channel(rgb[0]) +
        0.7152 * channel(rgb[1]) +
        0.0722 * channel(rgb[2])
      );
    };
    const contrast = (a: string, b: string) => {
      const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
      return (hi + 0.05) / (lo + 0.05);
    };

    const themes = [
      block(/:root,\s*\.dark\s*\{([\s\S]*?)\n\}/),
      block(/\.light\s*\{([\s\S]*?)\n\}/),
    ];

    for (const theme of themes) {
      const background = value(theme, "--background");
      const card = value(theme, "--card");
      for (const token of ["--border", "--input"]) {
        const colour = value(theme, token);
        expect(contrast(colour, background)).toBeGreaterThanOrEqual(3);
        expect(contrast(colour, card)).toBeGreaterThanOrEqual(3);
      }
    }
  });

  it("ships DESIGN.md with the brisar pattern sections and receipts", () => {
    for (const section of [
      "## Colors",
      "## Typography",
      "## Layout",
      "## Elevation",
      "## Shapes",
      "## Components",
    ]) {
      expect(design).toContain(section);
    }
    expect(design).toContain("f81ff17d");
    expect(design).toContain("ADR-0013");
    expect(design).toContain("ADR-0028");
  });
});
