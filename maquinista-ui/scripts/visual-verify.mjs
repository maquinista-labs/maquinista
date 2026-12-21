#!/usr/bin/env node
// MAQ-376 — verify that a visual run produced complete, mergeable evidence.
//
// Playwright can exit 0 with a subset of tests (a skip, a shard, an aborted
// route) while still leaving an old/partial manifest behind. The merge gate
// requires the full 12-route × 2-project matrix and binds it to the gated UI
// tree, so the producer target fails here before reporting success.
//
// Run from maquinista-ui (the make targets do this).

import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import path from "node:path";

import { visualUITreeDigest } from "./visual-tree.mjs";

const WEB_DIR = path.resolve(import.meta.dirname, "..");
const REPO_ROOT = path.resolve(WEB_DIR, "..");
const ARTIFACTS = path.join(WEB_DIR, "tests", "e2e", ".artifacts");

const SCHEMA = "maquinista.visual/v1";
const PROJECTS = ["chromium-desktop", "mobile-safari"];
const ROUTES = [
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
];
const THRESHOLD_RATIO = 0.001;

function git(args) {
  return execFileSync("git", args, {
    cwd: REPO_ROOT,
    encoding: "utf8",
  }).trim();
}

function fail(message) {
  console.error(`[e2e-visual] ${message}`);
  process.exit(1);
}

function main() {
  const ref = process.env.E2E_VISUAL_SHA?.trim() || "HEAD";
  const sha = ref === "HEAD" ? git(["rev-parse", "HEAD"]) : ref;
  const file = path.join(ARTIFACTS, sha, "visual-manifest.json");

  let manifest;
  try {
    manifest = JSON.parse(readFileSync(file, "utf8"));
  } catch (err) {
    fail(
      `no readable manifest for ${sha} at ${path.relative(REPO_ROOT, file)} — ` +
        `the visual run aborted or skipped every route (${String(err)})`,
    );
  }

  if (manifest.schema !== SCHEMA) {
    fail(`manifest schema ${manifest.schema}, want ${SCHEMA}`);
  }
  if (!manifest.sha || !manifest.ui_tree) {
    fail("manifest is missing its source SHA or maquinista-ui tree hash");
  }
  const headTree = visualUITreeDigest(REPO_ROOT, ref);
  if (manifest.ui_tree !== headTree) {
    fail(
      `manifest ui_tree ${manifest.ui_tree} does not match the committed maquinista-ui source tree ${headTree} — rerun after the final UI commit`,
    );
  }

  const expected = new Set(
    PROJECTS.flatMap((project) => ROUTES.map((route) => `${project}|${route}`)),
  );
  if (!Array.isArray(manifest.routes) || manifest.routes.length !== expected.size) {
    fail(
      `manifest has ${manifest.routes?.length ?? 0} route rows, want ${expected.size}`,
    );
  }

  for (const row of manifest.routes) {
    const key = `${row.project}|${row.route}`;
    if (!expected.delete(key)) {
      fail(`unexpected or duplicate route row ${key}`);
    }
    if (String(row.status).toLowerCase() !== "pass") {
      fail(
        `${key} status ${row.status} (${Number(row.ratio ?? 0) * 100}% changed) — ` +
          `fix the regression or commit a reviewed baseline refresh`,
      );
    }
    if (!(Number(row.ratio) <= THRESHOLD_RATIO)) {
      fail(`${key} ratio ${row.ratio} exceeds ${THRESHOLD_RATIO}`);
    }
  }
  if (expected.size !== 0) {
    fail(`manifest is missing route rows: ${[...expected].join(", ")}`);
  }

  console.log(
    `[e2e-visual] verified ${manifest.routes.length} route rows for ${sha} (ui_tree ${manifest.ui_tree})`,
  );
}

main();
