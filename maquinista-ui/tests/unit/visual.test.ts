import { describe, expect, it } from "vitest";

import {
  VISUAL_ROUTES,
  VISUAL_THRESHOLD_RATIO,
  decodePNG,
  diffPNGs,
  encodePNG,
  routeSlug,
} from "../e2e/support/visual";
import {
  VISUAL_TREE_EXCLUDES,
  visualTreeDigest,
} from "../../scripts/visual-tree.mjs";

function solid(width: number, height: number, rgba: [number, number, number, number]) {
  const buf = Buffer.alloc(width * height * 4);
  for (let i = 0; i < width * height; i++) {
    buf[i * 4] = rgba[0];
    buf[i * 4 + 1] = rgba[1];
    buf[i * 4 + 2] = rgba[2];
    buf[i * 4 + 3] = rgba[3];
  }
  return { width, height, rgba: buf };
}

function withBlock(
  width: number,
  height: number,
  x0: number,
  y0: number,
  size: number,
) {
  const img = solid(width, height, [255, 255, 255, 255]);
  for (let y = y0; y < y0 + size; y++) {
    for (let x = x0; x < x0 + size; x++) {
      const i = (y * width + x) * 4;
      img.rgba[i] = 0;
      img.rgba[i + 1] = 0;
      img.rgba[i + 2] = 0;
    }
  }
  return img;
}

describe("visual regression comparator", () => {
  it("round-trips PNG bytes and finds zero pixels on an unchanged tree", () => {
    const img = withBlock(40, 30, 5, 5, 4);
    const decoded = decodePNG(encodePNG(img.width, img.height, img.rgba));
    const diff = diffPNGs(decoded, decoded);
    expect(diff.pixels).toBe(0);
    expect(diff.ratio).toBe(0);
  });

  it("catches a deliberate 2 px layout shift", () => {
    const before = withBlock(40, 30, 5, 5, 4);
    const after = withBlock(40, 30, 7, 5, 4);
    const diff = diffPNGs(before, after);
    expect(diff.pixels).toBeGreaterThan(0);
    expect(diff.ratio).toBeGreaterThan(VISUAL_THRESHOLD_RATIO);
  });

  it("pins the documented threshold and the twelve-route matrix", () => {
    expect(VISUAL_THRESHOLD_RATIO).toBe(0.001);
    expect(VISUAL_ROUTES.map((r) => r.label)).toEqual([
      "/",
      "/jobs",
      "/operator",
      "/agents",
      "/agents/[id]",
      "/agents/[id]?tab=artifacts",
      "/channels",
      "/channels/[slug]",
      "/dms/[id]",
      "/inbox",
      "/auth",
      "/tasks/[id]",
    ]);
  });

  it("maps route labels to stable baseline filenames", () => {
    expect(routeSlug("/")).toBe("root");
    expect(routeSlug("/agents/[id]")).toBe("agents-id");
    expect(routeSlug("/jobs")).toBe("jobs");
    expect(routeSlug("/tasks/[id]")).toBe("tasks-id");
  });

  it("binds evidence to the UI source tree, not published artifacts", () => {
    const listing =
      "100644 blob aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\tmaquinista-ui/src/app.ts\n" +
      "100644 blob bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\tmaquinista-ui/tests/e2e/__screenshots__/chromium/root.png\n" +
      "100644 blob cccccccccccccccccccccccccccccccccccccccc\tmaquinista-ui/tests/e2e/.artifacts/abc/screens/root.png\n";
    // Must equal treeListingDigest in internal/git (the merge gate).
    expect(visualTreeDigest(listing)).toBe(
      "458235abf71e52af34c3c4d9c0197bf4ed9834d3f0639911827313d27b73b48b",
    );
    expect(VISUAL_TREE_EXCLUDES).toEqual([
      "maquinista-ui/tests/e2e/.artifacts",
      "maquinista-ui/tests/e2e/__screenshots__",
    ]);
  });
});
