#!/usr/bin/env node
// MAQ-376 — publish the visual manifest into the PR body.
//
// Reads maquinista-ui/tests/e2e/.artifacts/<sha>/visual-manifest.json and
// appends/replaces the `## Evidence` section on the PR. Changed/new routes are
// rendered as before/after images via raw.githubusercontent links, and the full
// manifest is embedded as a base64 marker for the pipeline merge gate.
//
// Usage:
//   node scripts/visual-report.mjs [--sha <sha>] [--pr <number>] [--dry-run]
//                                  [--no-publish]
//
// Env: PR_NUMBER, E2E_VISUAL_SHA, GITHUB_REPOSITORY, E2E_VISUAL_BRANCH.
// Run from maquinista-ui (the make target does this for you).

import { execFileSync } from "node:child_process";
import { readFileSync, statSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";

import { visualUITreeDigest } from "./visual-tree.mjs";

const WEB_DIR = path.resolve(import.meta.dirname, "..");
const REPO_ROOT = path.resolve(WEB_DIR, "..");
const ARTIFACTS = path.join(WEB_DIR, "tests", "e2e", ".artifacts");

function arg(name, fallback = "") {
  const i = process.argv.indexOf(`--${name}`);
  if (i >= 0 && i + 1 < process.argv.length) return process.argv[i + 1];
  return fallback;
}

function hasFlag(name) {
  return process.argv.includes(`--${name}`);
}

function run(cmd, args, opts = {}) {
  return execFileSync(cmd, args, {
    cwd: opts.cwd ?? REPO_ROOT,
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
  });
}

function sh(cmd, args, opts = {}) {
  return execFileSync(cmd, args, {
    cwd: opts.cwd ?? REPO_ROOT,
    encoding: "utf8",
    input: opts.input,
    stdio: opts.input ? ["pipe", "pipe", "pipe"] : ["ignore", "pipe", "pipe"],
  }).trim();
}

function manifestExists(sha) {
  try {
    return statSync(path.join(ARTIFACTS, sha, "visual-manifest.json")).isFile();
  } catch {
    return false;
  }
}

function latestSHA() {
  const fromEnv = process.env.E2E_VISUAL_SHA;
  if (fromEnv) return fromEnv;
  // Evidence is for the final committed tree. Never fall back to an older
  // artifact directory: that is exactly how a pre-commit run could otherwise
  // publish a passing marker after the last UI change.
  const head = sh("git", ["rev-parse", "HEAD"]);
  if (!manifestExists(head)) {
    throw new Error(
      `no visual artifact run for HEAD ${head}; run \`make e2e-visual\` after the final commit or pass --sha explicitly`,
    );
  }
  return head;
}

function currentUITree(sha) {
  // The digest excludes .artifacts and __screenshots__ so publishing the
  // evidence below cannot move the tree the manifest was captured against.
  return visualUITreeDigest(REPO_ROOT, sha);
}

function checkTreeBinding(manifest, sha) {
  if (!manifest.ui_tree) {
    throw new Error(
      `visual manifest for ${sha} has no ui_tree; rerun \`make e2e-visual\``,
    );
  }
  const tree = currentUITree(sha);
  if (manifest.ui_tree !== tree) {
    throw new Error(
      `visual manifest ui_tree ${manifest.ui_tree} does not match the ${sha} maquinista-ui source tree ${tree}; rerun after the final UI commit`,
    );
  }
}

function loadManifest(sha) {
  const file = path.join(ARTIFACTS, sha, "visual-manifest.json");
  return JSON.parse(readFileSync(file, "utf8"));
}

function isFile(relPath) {
  try {
    return statSync(path.join(REPO_ROOT, relPath)).isFile();
  } catch {
    return false;
  }
}

function repoSlug() {
  if (process.env.GITHUB_REPOSITORY) return process.env.GITHUB_REPOSITORY;
  try {
    return sh("gh", ["repo", "view", "--json", "nameWithOwner", "--jq", ".nameWithOwner"]);
  } catch {
    return "";
  }
}

function branchName() {
  if (process.env.E2E_VISUAL_BRANCH) return process.env.E2E_VISUAL_BRANCH;
  try {
    return sh("git", ["rev-parse", "--abbrev-ref", "HEAD"]);
  } catch {
    return "HEAD";
  }
}

function rawURL(repo, branch, relPath) {
  if (!repo || !relPath) return "";
  const encoded = relPath.split("/").map(encodeURIComponent).join("/");
  return `https://raw.githubusercontent.com/${repo}/${encodeURIComponent(branch)}/${encoded}`;
}

function image(alt, url) {
  return url ? `![${alt}](${url})` : `_${alt} (artifact not published)_`;
}

function evidenceBody(manifest, sha, published) {
  const repo = repoSlug();
  const branch = branchName();
  const rows = manifest.routes ?? [];
  const changed = rows.filter((r) => r.status === "changed" || r.status === "new");
  const videos = manifest.videos ?? [];
  const header = Buffer.from(JSON.stringify(manifest), "utf8").toString("base64url");

  // A raw.githubusercontent URL only renders when the artifact is reachable
  // on the PR branch. Report the explicit status instead of emitting broken
  // images when the caller disabled publishing (or git refused it).
  const url = (relPath) => (published ? rawURL(repo, branch, relPath) : "");

  const lines = [];
  lines.push("## Evidence");
  lines.push("");
  lines.push(
    `Visual manifest for \`${sha}\` — ${rows.length} route capture(s), ` +
      `${changed.length} changed/new, ${videos.length} recorded flow(s).`,
  );
  lines.push("");
  lines.push(`<!-- visual-manifest:${header} -->`);
  lines.push("");
  lines.push("| Project | Route | Status | Pixels | Ratio | Diff |");
  lines.push("| --- | --- | --- | ---: | ---: | --- |");
  for (const row of rows) {
    const ratio = `${(Number(row.ratio ?? 0) * 100).toFixed(2)}%`;
    lines.push(
      `| ${row.project} | \`${row.route}\` | ${row.status} | ${row.pixels ?? 0} | ${ratio} | ${
        row.diff ? `\`${row.diff}\`` : "—"
      } |`,
    );
  }

  if (changed.length) {
    lines.push("");
    lines.push("### Changed routes");
    for (const row of changed) {
      lines.push("");
      lines.push(`<details><summary><code>${row.project} | ${row.route}</code> — ${row.status}</summary>`);
      lines.push("");
      if (row.status === "changed") {
        lines.push("Before (committed baseline):");
        lines.push("");
        lines.push(image(`${row.project} ${row.route} before`, url(row.baseline)));
        lines.push("");
      }
      lines.push("After (this run):");
      lines.push("");
      lines.push(image(`${row.project} ${row.route} after`, url(row.screenshot)));
      lines.push("");
      lines.push("</details>");
    }
  }

  if (videos.length) {
    lines.push("");
    lines.push("### Recorded flows");
    lines.push("");
    for (const v of videos) {
      const link = url(v.path);
      lines.push(`- **${v.project} / ${v.name}** — ${link ? `[webm](${link})` : `\`${v.path}\``}`);
    }
  }

  lines.push("");
  lines.push(
    "_Reviewer rule: a PR touching `maquinista-ui/**` needs this section; a " +
      "`changed`/`new` route above 0.10% must be fixed or explicitly baselined in the same PR._",
  );
  return lines.join("\n");
}

function replaceEvidence(body, evidence) {
  const re = /^##[ \t]+Evidence[ \t]*$/m;
  const match = re.exec(body);
  if (!match) {
    return `${body.trimEnd()}\n\n${evidence}\n`;
  }
  const start = match.index;
  const rest = body.slice(match.index + match[0].length);
  const next = /^##[ \t]+/m.exec(rest);
  const end = next ? match.index + match[0].length + next.index : body.length;
  return `${body.slice(0, start)}${evidence}${next ? "\n\n" : "\n"}${body.slice(end).replace(/^\s*\n/, "")}`;
}

function resolvePR() {
  const explicit = arg("pr", process.env.PR_NUMBER ?? "");
  if (explicit) return explicit;
  return sh("gh", ["pr", "view", "--json", "number", "--jq", ".number"]);
}

/**
 * publishArtifacts commits the evidence files the body actually links to, so
 * the raw URLs render in GitHub. Changed/new screenshots and diffs, recorded
 * flows, and every referenced baseline are included: a baseline-refresh run
 * must publish the refreshed PNGs, not only a passing marker pointing at files
 * that never entered the PR. A --no-publish run (or a repository without a
 * push seam) still writes the same manifest marker, but the body shows the
 * artifact paths instead of pretending an unpublished image exists.
 */
function publishArtifacts(manifest) {
  if (hasFlag("no-publish")) return false;
  const files = new Set();
  for (const row of manifest.routes ?? []) {
    if (row.baseline && isFile(row.baseline)) files.add(row.baseline);
    if (row.status !== "changed" && row.status !== "new") continue;
    if (row.screenshot) files.add(row.screenshot);
    if (row.diff) files.add(row.diff);
  }
  for (const video of manifest.videos ?? []) {
    if (video.path) files.add(video.path);
  }
  const paths = [...files].filter((p) => p && !p.startsWith(".."));
  if (!paths.length) return false;

  try {
    const branch = branchName();
    if (!branch || branch === "HEAD" || branch === "main") return false;
    run("git", ["add", "--force", "--", ...paths]);
    const staged = run("git", ["diff", "--cached", "--name-only", "--", ...paths]).trim();
    if (!staged) return true; // already published by an earlier report pass
    run("git", ["commit", "-m", `chore(visual): publish evidence for ${manifest.sha}`, "--", ...paths]);
    run("git", ["push", "origin", `HEAD:${branch}`]);
    console.log(`published ${paths.length} visual artifact(s) on ${branch}`);
    return true;
  } catch (err) {
    console.error(
      `[visual-report] could not publish artifacts (${err instanceof Error ? err.message.split("\n")[0] : String(err)}); body will show paths only`,
    );
    return false;
  }
}

function main() {
  const sha = arg("sha", latestSHA());
  const manifest = loadManifest(sha);
  checkTreeBinding(manifest, sha);
  const published = hasFlag("dry-run") ? false : publishArtifacts(manifest);
  const evidence = evidenceBody(manifest, sha, published);
  const pr = hasFlag("dry-run") ? "" : resolvePR();
  const current = pr
    ? sh("gh", ["pr", "view", pr, "--json", "body", "--jq", ".body"])
    : "";
  const body = replaceEvidence(current, evidence);

  if (hasFlag("dry-run") || !pr) {
    process.stdout.write(`${body}\n`);
    return;
  }

  const file = path.join(tmpdir(), `maquinista-visual-${process.pid}.md`);
  try {
    writeFileSync(file, `${body}\n`, "utf8");
    sh("gh", ["pr", "edit", pr, "--body-file", file]);
  } finally {
    rmSync(file, { force: true });
  }
  console.log(`visual evidence published to PR #${pr} (${sha})`);
}

main();
