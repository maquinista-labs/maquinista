// Visual evidence support (MAQ-376).
//
// The e2e suite already boots the real dashboard stack. This module turns a
// passing run into a reviewable artifact:
//
//   * deterministic capture: seeded fixtures, a frozen clock and CSS that
//     disables animation/transition/caret rendering;
//   * a committed baseline store under tests/e2e/__screenshots__/<project>/;
//   * a dependency-free PNG comparator (PNG decode + RGBA pixel diff) with an
//     explicit 0.10% threshold and a diff image for every non-passing route;
//   * a per-run manifest under tests/e2e/.artifacts/<sha>/visual-manifest.json.
//
// Nothing here updates a baseline on a normal run. Only the explicit
// `make e2e-visual-update` target sets E2E_VISUAL_UPDATE=1.

import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  access,
  copyFile,
  mkdir,
  readFile,
  rm,
  writeFile,
} from "node:fs/promises";
import { constants } from "node:fs";
import path from "node:path";
import { deflateSync, inflateSync } from "node:zlib";

import { visualUITreeDigest } from "../../../scripts/visual-tree.mjs";

import type { Locator, Page, TestInfo } from "@playwright/test";

export const VISUAL_SCHEMA = "maquinista.visual/v1";
// 0.10% of pixels, expressed as a ratio. A changed route above this blocks the
// merge leg; at or below it is a pass (anti-aliasing jitter, not a regression).
export const VISUAL_THRESHOLD_RATIO = 0.001;
// pixelmatch-compatible per-channel threshold. Our comparator is deliberately
// simple: a pixel differs when any RGBA channel moves by more than this.
export const VISUAL_PIXEL_THRESHOLD = 0.1;

export type VisualStatus = "pass" | "changed" | "new";

export type VisualRoute = {
  key: string;
  label: string;
  path: string;
  testId?: string;
  // Elements whose content is genuinely runtime-dependent (uptime, pid) are
  // hidden before capture rather than compared.
  hideTestIds?: string[];
};

export const VISUAL_ROUTES: VisualRoute[] = [
  {
    key: "root",
    label: "/",
    path: "/",
    testId: "fleet-pulse",
    hideTestIds: ["system-health-card", "sandbox-card"],
  },
  { key: "jobs", label: "/jobs", path: "/jobs", testId: "jobs-page" },
  {
    key: "operator",
    label: "/operator",
    path: "/operator",
    testId: "operator-page",
  },
  {
    key: "agents",
    label: "/agents",
    path: "/agents",
    testId: "fleet-pulse",
    // Both panels report host-local runtime state (uptime/pid and the
    // overlay store's free bytes). They are masked so two runs on different
    // machines still compare the same deterministic tree.
    hideTestIds: ["system-health-card", "sandbox-card"],
  },
  {
    key: "agents-id",
    label: "/agents/[id]",
    path: "/agents/visual-agent",
    testId: "agent-detail-page",
  },
  {
    key: "agents-id-artifacts",
    label: "/agents/[id]?tab=artifacts",
    path: "/agents/visual-agent?tab=artifacts",
    testId: "artifact-panel",
  },
  {
    key: "channels",
    label: "/channels",
    path: "/channels",
    testId: "channels-page",
  },
  {
    key: "channels-slug",
    label: "/channels/[slug]",
    path: "/channels/visual-room",
    testId: "channel-title",
  },
  {
    key: "dms-id",
    label: "/dms/[id]",
    path: "/dms/visual-agent",
    testId: "dm-title",
  },
  { key: "inbox", label: "/inbox", path: "/inbox", testId: "inbox-list" },
  { key: "auth", label: "/auth", path: "/auth", testId: "auth-panel" },
  {
    key: "tasks-id",
    label: "/tasks/[id]",
    path: "/tasks/visual-task",
    testId: "task-detail-page",
  },
];

export type VisualManifestRoute = {
  project: string;
  route: string;
  path: string;
  sha: string;
  ratio: number;
  pixels: number;
  status: VisualStatus;
  baseline: string;
  screenshot: string;
  diff: string | null;
};

export type VisualManifestVideo = {
  project: string;
  name: string;
  path: string;
  sha: string;
};

export type VisualManifest = {
  schema: typeof VISUAL_SCHEMA;
  sha: string;
  // The committed maquinista-ui source tree the screenshots prove. Evidence
  // paths (.artifacts/, baseline PNGs) are excluded so publishing them after
  // capture does not move the binding. Binding to the tree (not the commit)
  // keeps evidence valid across a rebase while still rejecting captures taken
  // before the final UI change.
  ui_tree: string;
  generated_at: string;
  threshold_ratio: number;
  routes: VisualManifestRoute[];
  videos: VisualManifestVideo[];
};

// Playwright and Vitest both run with cwd = maquinista-ui via the Makefile
// targets; support a repo-root invocation too. Avoid __dirname so the pure
// PNG helpers can also be imported by the Vitest suite.
const WEB_DIR =
  path.basename(process.cwd()) === "maquinista-ui"
    ? process.cwd()
    : path.resolve(process.cwd(), "maquinista-ui");
const REPO_ROOT = path.dirname(WEB_DIR);
export const ARTIFACTS_ROOT = path.join(WEB_DIR, "tests", "e2e", ".artifacts");
export const BASELINE_ROOT = path.join(
  WEB_DIR,
  "tests",
  "e2e",
  "__screenshots__",
);

export const FROZEN_NOW = Date.parse("2026-12-16T12:00:00.000Z");

function currentSHA(): string {
  const fromEnv = process.env.E2E_VISUAL_SHA?.trim();
  if (fromEnv) return fromEnv;
  try {
    return execFileSync("git", ["rev-parse", "HEAD"], {
      cwd: REPO_ROOT,
      encoding: "utf8",
    }).trim();
  } catch {
    return "workspace";
  }
}

function currentUITree(ref = "HEAD"): string {
  try {
    // Excludes .artifacts/ and __screenshots__, so a later evidence publish
    // cannot invalidate a manifest captured from the same UI source.
    return visualUITreeDigest(REPO_ROOT, ref);
  } catch {
    return "workspace";
  }
}

export function visualSHA(): string {
  return currentSHA();
}

export function runDir(sha = visualSHA()): string {
  return path.join(ARTIFACTS_ROOT, sha);
}

export function projectSlug(project: string): string {
  return project.replace(/[^a-zA-Z0-9._-]+/g, "-");
}

export function routeSlug(route: string): string {
  const slug = route
    .replace(/^\/+/, "")
    .replace(/[^a-zA-Z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
  return slug === "" ? "root" : slug;
}

export function baselinePath(project: string, routeKey: string): string {
  return path.join(BASELINE_ROOT, projectSlug(project), `${routeKey}.png`);
}

export function screenshotPath(
  project: string,
  routeKey: string,
  sha = visualSHA(),
): string {
  return path.join(runDir(sha), "screens", projectSlug(project), `${routeKey}.png`);
}

export function diffPath(
  project: string,
  routeKey: string,
  sha = visualSHA(),
): string {
  return path.join(runDir(sha), "diff", projectSlug(project), `${routeKey}.png`);
}

async function exists(p: string): Promise<boolean> {
  try {
    await access(p, constants.F_OK);
    return true;
  } catch {
    return false;
  }
}

export function relativeToRepo(p: string): string {
  return path.relative(REPO_ROOT, p).split(path.sep).join("/");
}

/**
 * freezeBrowserClock installs a deterministic Date before any app code runs.
 * Fixtures are seeded against FROZEN_NOW, so relative timestamps ("5s ago",
 * operator age) are stable across runs and machines.
 */
export async function freezeBrowserClock(page: Page): Promise<void> {
  await page.addInitScript(({ fixed }) => {
    const OriginalDate = Date;
    class FrozenDate extends OriginalDate {
      constructor(...args: unknown[]) {
        if (args.length === 0) {
          super(fixed);
        } else {
          // @ts-expect-error spread constructor
          super(...args);
        }
      }
      static now(): number {
        return fixed;
      }
    }
    // Preserve parse/UTC/prototype so libraries keep working.
    Object.setPrototypeOf(FrozenDate, OriginalDate);
    window.Date = FrozenDate as DateConstructor;
  }, { fixed: FROZEN_NOW });
}

/**
 * stabilizePage disables every motion source: CSS animation/transition,
 * smooth scrolling and the text caret. `animations: "disabled"` on the
 * screenshot handles Web Animations; this covers CSS transitions too.
 */
export async function stabilizePage(page: Page): Promise<void> {
  await page.emulateMedia({ reducedMotion: "reduce", colorScheme: "light" });
  await page.addStyleTag({
    content: `
      *, *::before, *::after {
        animation-duration: 0s !important;
        animation-delay: 0s !important;
        animation-iteration-count: 1 !important;
        transition-duration: 0s !important;
        transition-delay: 0s !important;
        caret-color: transparent !important;
        scroll-behavior: auto !important;
      }
    `,
  });
  // A late-decoding image (or a font swap) resizes the blocks below it and
  // shifts every pixel under it by a row or two, which the comparator reads as
  // a real change. Wait for both before the capture, then for the layout to
  // hold still twice in a row.
  await page.evaluate(async () => {
    const imgs = Array.from(document.images);
    await Promise.all(
      imgs.map((img) =>
        img.complete
          ? Promise.resolve()
          : new Promise<void>((resolve) => {
              img.addEventListener("load", () => resolve(), { once: true });
              img.addEventListener("error", () => resolve(), { once: true });
            }),
      ),
    );
    await Promise.all(imgs.map((img) => img.decode?.().catch(() => {})));
    await document.fonts?.ready;
  });
  await page.evaluate(async () => {
    const height = () => document.documentElement.scrollHeight;
    let previous = height();
    for (let i = 0; i < 20; i++) {
      await new Promise((resolve) => requestAnimationFrame(() => resolve(null)));
      const current = height();
      if (current === previous) return;
      previous = current;
      await new Promise((resolve) => setTimeout(resolve, 50));
    }
  });
}

export async function prepareVisualPage(page: Page): Promise<void> {
  await freezeBrowserClock(page);
  await page.emulateMedia({ reducedMotion: "reduce", colorScheme: "light" });
}

export async function waitForRoute(page: Page, route: VisualRoute): Promise<void> {
  if (route.testId) {
    await page.getByTestId(route.testId).first().waitFor({ state: "visible" });
  }
  // Let the first client query settle and any image/font layout land.
  await page.waitForTimeout(250);
  await stabilizePage(page);
}

export async function hideRuntimeChrome(
  page: Page,
  route: VisualRoute,
): Promise<void> {
  for (const testId of route.hideTestIds ?? []) {
    const loc = page.getByTestId(testId);
    if ((await loc.count()) > 0) {
      await loc.first().evaluate((el) => {
        (el as HTMLElement).style.visibility = "hidden";
      });
    }
  }
}

// ---- PNG codec -----------------------------------------------------------

const PNG_SIGNATURE = Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]);

type DecodedPNG = {
  width: number;
  height: number;
  rgba: Buffer;
};

const CRC_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let n = 0; n < 256; n++) {
    let c = n;
    for (let k = 0; k < 8; k++) {
      c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    }
    table[n] = c >>> 0;
  }
  return table;
})();

function crc32(buf: Buffer): number {
  let c = 0xffffffff;
  for (const b of buf) {
    c = CRC_TABLE[(c ^ b) & 0xff] ^ (c >>> 8);
  }
  return (c ^ 0xffffffff) >>> 0;
}

function pngChunk(type: string, data: Buffer): Buffer {
  const typeBuf = Buffer.from(type, "ascii");
  const len = Buffer.alloc(4);
  len.writeUInt32BE(data.length, 0);
  const crc = Buffer.alloc(4);
  crc.writeUInt32BE(crc32(Buffer.concat([typeBuf, data])), 0);
  return Buffer.concat([len, typeBuf, data, crc]);
}

function paeth(a: number, b: number, c: number): number {
  const p = a + b - c;
  const pa = Math.abs(p - a);
  const pb = Math.abs(p - b);
  const pc = Math.abs(p - c);
  if (pa <= pb && pa <= pc) return a;
  if (pb <= pc) return b;
  return c;
}

/** decodePNG handles the 8-bit non-interlaced PNGs Playwright emits. */
export function decodePNG(input: Buffer): DecodedPNG {
  if (!input.subarray(0, 8).equals(PNG_SIGNATURE)) {
    throw new Error("not a PNG");
  }
  let off = 8;
  let width = 0;
  let height = 0;
  let bitDepth = 0;
  let colorType = 0;
  let interlace = 0;
  const idat: Buffer[] = [];

  while (off < input.length) {
    const len = input.readUInt32BE(off);
    const type = input.toString("ascii", off + 4, off + 8);
    const data = input.subarray(off + 8, off + 8 + len);
    off += 12 + len;
    if (type === "IHDR") {
      width = data.readUInt32BE(0);
      height = data.readUInt32BE(4);
      bitDepth = data[8];
      colorType = data[9];
      interlace = data[12];
    } else if (type === "IDAT") {
      idat.push(data);
    } else if (type === "IEND") {
      break;
    }
  }

  if (bitDepth !== 8) throw new Error(`unsupported PNG bit depth ${bitDepth}`);
  if (interlace !== 0) throw new Error("interlaced PNG is not supported");
  const channels =
    colorType === 6 ? 4 : colorType === 2 ? 3 : colorType === 4 ? 2 : colorType === 0 ? 1 : 0;
  if (channels === 0) throw new Error(`unsupported PNG color type ${colorType}`);

  const raw = inflateSync(Buffer.concat(idat));
  const stride = width * channels;
  const out = Buffer.alloc(width * height * 4);
  let prev = Buffer.alloc(stride);
  let pos = 0;

  for (let y = 0; y < height; y++) {
    const filter = raw[pos++];
    const row = Buffer.from(raw.subarray(pos, pos + stride));
    pos += stride;
    for (let i = 0; i < stride; i++) {
      const left = i >= channels ? row[i - channels] : 0;
      const up = prev[i];
      const upLeft = i >= channels ? prev[i - channels] : 0;
      switch (filter) {
        case 0:
          break;
        case 1:
          row[i] = (row[i] + left) & 0xff;
          break;
        case 2:
          row[i] = (row[i] + up) & 0xff;
          break;
        case 3:
          row[i] = (row[i] + Math.floor((left + up) / 2)) & 0xff;
          break;
        case 4:
          row[i] = (row[i] + paeth(left, up, upLeft)) & 0xff;
          break;
        default:
          throw new Error(`unsupported PNG filter ${filter}`);
      }
    }
    for (let x = 0; x < width; x++) {
      const src = x * channels;
      const dst = (y * width + x) * 4;
      if (channels === 1) {
        out[dst] = out[dst + 1] = out[dst + 2] = row[src];
        out[dst + 3] = 255;
      } else if (channels === 2) {
        out[dst] = out[dst + 1] = out[dst + 2] = row[src];
        out[dst + 3] = row[src + 1];
      } else if (channels === 3) {
        out[dst] = row[src];
        out[dst + 1] = row[src + 1];
        out[dst + 2] = row[src + 2];
        out[dst + 3] = 255;
      } else {
        out[dst] = row[src];
        out[dst + 1] = row[src + 1];
        out[dst + 2] = row[src + 2];
        out[dst + 3] = row[src + 3];
      }
    }
    prev = row;
  }
  return { width, height, rgba: out };
}

/** encodePNG writes an RGBA PNG (filter 0, deflate). */
export function encodePNG(width: number, height: number, rgba: Buffer): Buffer {
  const stride = width * 4;
  const raw = Buffer.alloc((stride + 1) * height);
  for (let y = 0; y < height; y++) {
    raw[y * (stride + 1)] = 0;
    rgba.copy(raw, y * (stride + 1) + 1, y * stride, (y + 1) * stride);
  }
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0);
  ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8; // bit depth
  ihdr[9] = 6; // RGBA
  ihdr[10] = 0;
  ihdr[11] = 0;
  ihdr[12] = 0;
  return Buffer.concat([
    PNG_SIGNATURE,
    pngChunk("IHDR", ihdr),
    pngChunk("IDAT", deflateSync(raw, { level: 9 })),
    pngChunk("IEND", Buffer.alloc(0)),
  ]);
}

export type PixelDiff = {
  width: number;
  height: number;
  pixels: number;
  total: number;
  ratio: number;
  diffRGBA: Buffer;
};

/** diffPNGs compares two images pixel-for-pixel and renders a red overlay. */
export function diffPNGs(left: DecodedPNG, right: DecodedPNG): PixelDiff {
  const width = Math.max(left.width, right.width);
  const height = Math.max(left.height, right.height);
  const total = width * height;
  const diffRGBA = Buffer.alloc(total * 4);
  let pixels = 0;
  const channelTolerance = VISUAL_PIXEL_THRESHOLD * 255;

  for (let y = 0; y < height; y++) {
    for (let x = 0; x < width; x++) {
      const i = (y * width + x) * 4;
      const inLeft = x < left.width && y < left.height;
      const inRight = x < right.width && y < right.height;
      let changed = !inLeft || !inRight;
      if (!changed) {
        const li = (y * left.width + x) * 4;
        const ri = (y * right.width + x) * 4;
        for (let c = 0; c < 4; c++) {
          if (Math.abs(left.rgba[li + c] - right.rgba[ri + c]) > channelTolerance) {
            changed = true;
            break;
          }
        }
      }
      if (changed) {
        pixels++;
        diffRGBA[i] = 255;
        diffRGBA[i + 1] = 0;
        diffRGBA[i + 2] = 0;
        diffRGBA[i + 3] = 255;
      } else {
        // Low-contrast grayscale context so the red pixels are easy to spot.
        const l = inLeft ? left.rgba[(y * left.width + x) * 4] : 255;
        diffRGBA[i] = diffRGBA[i + 1] = diffRGBA[i + 2] = Math.round(l * 0.35);
        diffRGBA[i + 3] = 255;
      }
    }
  }

  return {
    width,
    height,
    pixels,
    total,
    ratio: total === 0 ? 0 : pixels / total,
    diffRGBA,
  };
}

// ---- manifest ------------------------------------------------------------

export async function readManifest(
  sha = visualSHA(),
): Promise<VisualManifest> {
  const file = path.join(runDir(sha), "visual-manifest.json");
  try {
    const parsed = JSON.parse(await readFile(file, "utf8")) as VisualManifest;
    if (parsed.schema === VISUAL_SCHEMA) {
      if (!parsed.ui_tree) parsed.ui_tree = currentUITree();
      return parsed;
    }
  } catch {
    // first writer in this run
  }
  return {
    schema: VISUAL_SCHEMA,
    sha,
    ui_tree: currentUITree(),
    generated_at: new Date().toISOString(),
    threshold_ratio: VISUAL_THRESHOLD_RATIO,
    routes: [],
    videos: [],
  };
}

export async function writeManifest(manifest: VisualManifest): Promise<void> {
  const dir = runDir(manifest.sha);
  await mkdir(dir, { recursive: true });
  manifest.generated_at = new Date().toISOString();
  await writeFile(
    path.join(dir, "visual-manifest.json"),
    `${JSON.stringify(manifest, null, 2)}\n`,
    "utf8",
  );
}

export async function upsertManifestRoute(
  row: VisualManifestRoute,
): Promise<void> {
  const manifest = await readManifest(row.sha);
  manifest.routes = manifest.routes.filter(
    (r) => !(r.project === row.project && r.route === row.route),
  );
  manifest.routes.push(row);
  manifest.routes.sort((a, b) =>
    `${a.project}|${a.route}`.localeCompare(`${b.project}|${b.route}`),
  );
  await writeManifest(manifest);
}

export async function upsertManifestVideo(
  video: VisualManifestVideo,
): Promise<void> {
  const manifest = await readManifest(video.sha);
  manifest.videos = manifest.videos.filter(
    (v) => !(v.project === video.project && v.name === video.name),
  );
  manifest.videos.push(video);
  manifest.videos.sort((a, b) =>
    `${a.project}|${a.name}`.localeCompare(`${b.project}|${b.name}`),
  );
  await writeManifest(manifest);
}

// ---- capture -------------------------------------------------------------

export type CaptureResult = VisualManifestRoute & {
  failure?: string;
};

/**
 * captureRoute screenshots one route, compares it to the committed baseline,
 * writes the per-run/diff artifacts and records the manifest row.
 *
 * A normal run never writes the baseline. With E2E_VISUAL_UPDATE=1 the fresh
 * capture becomes the baseline (explicit `make e2e-visual-update` only).
 */
export async function captureRoute(args: {
  page: Page;
  testInfo: TestInfo;
  route: VisualRoute;
}): Promise<CaptureResult> {
  const { page, testInfo, route } = args;
  const project = testInfo.project.name;
  const sha = visualSHA();
  const baseline = baselinePath(project, route.key);
  const current = screenshotPath(project, route.key, sha);
  const diff = diffPath(project, route.key, sha);

  await mkdir(path.dirname(current), { recursive: true });
  await page.screenshot({
    path: current,
    fullPage: true,
    animations: "disabled",
    caret: "hide",
  });

  const updating = process.env.E2E_VISUAL_UPDATE === "1";
  if (updating) {
    await mkdir(path.dirname(baseline), { recursive: true });
    await copyFile(current, baseline);
  }

  const hasBaseline = await exists(baseline);
  let status: VisualStatus = "new";
  let pixels = 0;
  let ratio = 0;
  let failure: string | undefined;

  if (hasBaseline) {
    const [basePNG, nowPNG] = await Promise.all([
      readFile(baseline),
      readFile(current),
    ]);
    const base = decodePNG(basePNG);
    const now = decodePNG(nowPNG);
    const result = diffPNGs(base, now);
    pixels = result.pixels;
    ratio = result.ratio;
    if (ratio > VISUAL_THRESHOLD_RATIO) {
      status = "changed";
      await mkdir(path.dirname(diff), { recursive: true });
      await writeFile(diff, encodePNG(result.width, result.height, result.diffRGBA));
      failure =
        `${project} | ${route.label} | ${pixels} px changed | ` +
        `${(ratio * 100).toFixed(2)}% > ${(VISUAL_THRESHOLD_RATIO * 100).toFixed(2)}% | ` +
        `diff: ${relativeToRepo(diff)}`;
    } else {
      status = "pass";
      // A stale diff from an earlier run must not masquerade as this run's.
      await rm(diff, { force: true });
    }
  } else {
    ratio = 1;
    failure =
      `${project} | ${route.label} | baseline missing | ` +
      `expected ${relativeToRepo(baseline)} — run \`make e2e-visual-update\` explicitly`;
  }

  if (updating) {
    status = "pass";
    ratio = 0;
    pixels = 0;
    failure = undefined;
  }

  const row: VisualManifestRoute = {
    project,
    route: route.label,
    path: route.path,
    sha,
    ratio,
    pixels,
    status,
    baseline: relativeToRepo(baseline),
    screenshot: relativeToRepo(current),
    diff: status === "changed" ? relativeToRepo(diff) : null,
  };
  await upsertManifestRoute(row);
  return { ...row, failure };
}

/**
 * saveFlowVideo copies the Playwright-recorded webm for a flow into the run
 * workspace and records it in the manifest. Call after closing the page — the
 * video file is finalized when the page context closes.
 */
export async function saveFlowVideo(args: {
  page: Page;
  testInfo: TestInfo;
  name: string;
}): Promise<string | undefined> {
  const { page, testInfo, name } = args;
  const video = page.video();
  if (!video) return undefined;
  const sha = visualSHA();
  const project = testInfo.project.name;
  const rel = path.join(
    "videos",
    projectSlug(project),
    `${name}.webm`,
  );
  const dest = path.join(runDir(sha), rel);
  await mkdir(path.dirname(dest), { recursive: true });
  await video.saveAs(dest);
  await upsertManifestVideo({
    project,
    name,
    path: relativeToRepo(dest),
    sha,
  });
  return dest;
}

/** imageHash is useful in failure output for byte-identical determinism proof. */
export async function imageHash(p: string): Promise<string> {
  return createHash("sha256").update(await readFile(p)).digest("hex");
}

/** A locator helper kept here so specs do not duplicate the hidden-chrome list. */
export async function hiddenChromeCount(page: Page, testId: string): Promise<number> {
  const loc: Locator = page.getByTestId(testId);
  return loc.count();
}
