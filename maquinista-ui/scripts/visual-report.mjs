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
//
// Env: PR_NUMBER, E2E_VISUAL_SHA, GITHUB_REPOSITORY, E2E_VISUAL_BRANCH.
// Run from maquinista-ui (the make target does this for you).

import { execFileSync } from "node:child_process";
import { readFileSync, readdirSync, statSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";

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

function sh(cmd, args, opts = {}) {
  return execFileSync(cmd, args, {
    cwd: opts.cwd ?? REPO_ROOT,
    encoding: "utf8",
    input: opts.input,
    stdio: opts.input ? ["pipe", "pipe", "pipe"] : ["ignore", "pipe", "pipe"],
  }).trim();
}

function latestSHA() {
  const fromEnv = process.env.E2E_VISUAL_SHA;
  if (fromEnv) return fromEnv;
  try {
    return sh("git", ["rev-parse", "HEAD"]);
  } catch {
    const dirs = readdirSync(ARTIFACTS, { withFileTypes: true })
      .filter((d) => d.isDirectory())
      .map((d) => ({
        name: d.name,
        at: statSync(path.join(ARTIFACTS, d.name)).mtimeMs,
      }))
      .sort((a, b) => b.at - a.at);
    if (!dirs.length) throw new Error("no visual artifact run found");
    return dirs[0].name;
  }
}

function loadManifest(sha) {
  const file = path.join(ARTIFACTS, sha, "visual-manifest.json");
  return JSON.parse(readFileSync(file, "utf8"));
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

function evidenceBody(manifest, sha) {
  const repo = repoSlug();
  const branch = branchName();
  const rows = manifest.routes ?? [];
  const changed = rows.filter((r) => r.status === "changed" || r.status === "new");
  const videos = manifest.videos ?? [];
  const header = Buffer.from(JSON.stringify(manifest), "utf8").toString("base64url");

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
        lines.push(image(`${row.project} ${row.route} before`, rawURL(repo, branch, row.baseline)));
        lines.push("");
      }
      lines.push("After (this run):");
      lines.push("");
      lines.push(image(`${row.project} ${row.route} after`, rawURL(repo, branch, row.screenshot)));
      lines.push("");
      lines.push("</details>");
    }
  }

  if (videos.length) {
    lines.push("");
    lines.push("### Recorded flows");
    lines.push("");
    for (const v of videos) {
      const url = rawURL(repo, branch, v.path);
      lines.push(`- **${v.project} / ${v.name}** — ${url ? `[webm](${url})` : `\`${v.path}\``}`);
    }
  }

  lines.push("");
  lines.push(
    "_Reviewer rule: a PR touching `maquinista-ui/**` needs this section; a " +
      "`changed` route above 0.10% must be fixed or explicitly baselined in the same PR._",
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

function main() {
  const sha = arg("sha", latestSHA());
  const manifest = loadManifest(sha);
  const evidence = evidenceBody(manifest, sha);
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
