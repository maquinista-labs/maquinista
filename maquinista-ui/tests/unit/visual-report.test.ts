// MAQ-376 — the report must not invalidate the manifest it publishes.
//
// This drives the real scripts/visual-report.mjs against a throwaway git
// repository with a fake `gh`. It simulates the documented opt-in flow:
// E2E_VIDEO=1 produces artifacts under .artifacts/<sha>/, the report commits
// screenshots/diffs/videos plus a refreshed baseline and pushes, and the UI
// source tree binding must still match the manifest. A second capture/publish
// cycle proves the rerun loop terminates instead of chasing its own HEAD.

import { execFileSync } from "node:child_process";
import {
  chmodSync,
  cpSync,
  mkdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, describe, expect, it } from "vitest";

import {
  visualTreeDigest,
  visualUITreeDigest,
} from "../../scripts/visual-tree.mjs";

const SCRIPTS = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "../../scripts",
);

type RunEnv = NodeJS.ProcessEnv | undefined;

type TestRoute = {
  project: string;
  route: string;
  path: string;
  sha: string;
  ratio: number;
  pixels: number;
  status: string;
  baseline: string;
  screenshot: string;
  diff: string | null;
};

type TestManifest = {
  schema: string;
  sha: string;
  ui_tree: string;
  generated_at: string;
  threshold_ratio: number;
  routes: TestRoute[];
  videos: Array<{ project: string; name: string; path: string; sha: string }>;
};

function run(cwd: string, cmd: string, args: string[], env?: RunEnv): string {
  return execFileSync(cmd, args, {
    cwd,
    encoding: "utf8",
    env: env ?? process.env,
    stdio: ["ignore", "pipe", "pipe"],
  });
}

function write(repo: string, rel: string, content: string) {
  const file = path.join(repo, rel);
  mkdirSync(path.dirname(file), { recursive: true });
  writeFileSync(file, content);
}

function git(repo: string, ...args: string[]): string {
  return run(repo, "git", args).trim();
}

function manifestFor(
  repo: string,
  sha: string,
  screenshot: string,
  video: string,
): TestManifest {
  return {
    schema: "maquinista.visual/v1",
    sha,
    ui_tree: visualUITreeDigest(repo, "HEAD"),
    generated_at: new Date().toISOString(),
    threshold_ratio: 0.001,
    routes: [
      {
        project: "chromium-desktop",
        route: "/",
        path: "/agents",
        sha,
        ratio: 0,
        pixels: 0,
        status: "pass",
        baseline:
          "maquinista-ui/tests/e2e/__screenshots__/chromium-desktop/root.png",
        screenshot,
        diff: null,
      },
    ],
    videos: [
      { project: "chromium-desktop", name: "spawn-agent", path: video, sha },
    ],
  };
}

describe("visual report publishing", () => {
  const roots: string[] = [];

  afterEach(() => {
    for (const root of roots.splice(0)) {
      rmSync(root, { recursive: true, force: true });
    }
  });

  it("keeps the manifest bound after artifacts and a baseline refresh publish", () => {
    const root = path.join(
      tmpdir(),
      `maquinista-visual-report-${process.pid}-${Date.now()}`,
    );
    roots.push(root);
    const origin = path.join(root, "origin.git");
    const repo = path.join(root, "work");
    mkdirSync(root, { recursive: true });

    run(root, "git", ["init", "--bare", "-b", "maq376-test", origin]);
    run(root, "git", ["init", "-b", "maq376-test", repo]);
    git(repo, "config", "user.email", "test@test.com");
    git(repo, "config", "user.name", "Test");
    git(repo, "remote", "add", "origin", origin);

    write(repo, "maquinista-ui/src/app.ts", "export const version = 1;\n");
    write(
      repo,
      "maquinista-ui/tests/e2e/__screenshots__/chromium-desktop/root.png",
      "old baseline",
    );
    git(repo, "add", ".");
    git(repo, "commit", "-m", "ui source");
    git(repo, "push", "-u", "origin", "maq376-test");

    // A baseline refresh plus E2E_VIDEO=1 artifacts, exactly like a real run.
    write(
      repo,
      "maquinista-ui/tests/e2e/__screenshots__/chromium-desktop/root.png",
      "new baseline",
    );
    const firstSha = git(repo, "rev-parse", "HEAD");
    const firstScreenshot = `maquinista-ui/tests/e2e/.artifacts/${firstSha}/screens/chromium-desktop/root.png`;
    const firstDiff = `maquinista-ui/tests/e2e/.artifacts/${firstSha}/diff/chromium-desktop/root.png`;
    const firstVideo = `maquinista-ui/tests/e2e/.artifacts/${firstSha}/videos/chromium-desktop/spawn-agent.webm`;
    write(repo, firstScreenshot, "screenshot");
    write(repo, firstDiff, "diff");
    write(repo, firstVideo, "video");
    const firstManifest = manifestFor(
      repo,
      firstSha,
      firstScreenshot,
      firstVideo,
    );
    firstManifest.routes[0].status = "changed";
    firstManifest.routes[0].ratio = 0;
    firstManifest.routes[0].diff = firstDiff;
    write(
      repo,
      `maquinista-ui/tests/e2e/.artifacts/${firstSha}/visual-manifest.json`,
      `${JSON.stringify(firstManifest, null, 2)}\n`,
    );

    // The report is located inside the throwaway repo, so it resolves that
    // repo (not the real worktree) and can push to the throwaway origin.
    mkdirSync(path.join(repo, "maquinista-ui/scripts"), { recursive: true });
    for (const file of ["visual-report.mjs", "visual-tree.mjs"]) {
      cpSync(path.join(SCRIPTS, file), path.join(repo, "maquinista-ui/scripts", file));
    }

    const bin = path.join(root, "bin");
    const capture = path.join(root, "body.md");
    mkdirSync(bin, { recursive: true });
    const gh = path.join(bin, "gh");
    writeFileSync(
      gh,
      [
        "#!/bin/sh",
        'case "$*" in',
        '  "pr view --json number --jq .number") echo 1 ;;',
        '  "pr view 1 --json body --jq .body") printf "" ;;',
        "esac",
        'if [ "$1" = "pr" ] && [ "$2" = "edit" ] && [ "$4" = "--body-file" ]; then',
        '  cp "$5" "$VISUAL_REPORT_CAPTURE"',
        "fi",
        "exit 0",
      ].join("\n"),
    );
    chmodSync(gh, 0o755);

    const env = {
      ...process.env,
      PATH: `${bin}:${process.env.PATH}`,
      E2E_VIDEO: "1",
      GITHUB_REPOSITORY: "test/repo",
      VISUAL_REPORT_CAPTURE: capture,
    };

    const publish = (sha: string) =>
      run(
        repo,
        process.execPath,
        [
          "maquinista-ui/scripts/visual-report.mjs",
          "--sha",
          sha,
          "--pr",
          "1",
        ],
        env,
      );

    const firstOutput = publish(firstSha);
    expect(firstOutput).toContain("published");
    const afterFirst = git(repo, "rev-parse", "HEAD");
    expect(afterFirst).not.toBe(firstSha);
    expect(visualUITreeDigest(repo, "HEAD")).toBe(firstManifest.ui_tree);

    const committed = git(repo, "show", "--name-only", "--format=", afterFirst)
      .split("\n")
      .filter(Boolean);
    for (const file of [
      firstScreenshot,
      firstDiff,
      firstVideo,
      "maquinista-ui/tests/e2e/__screenshots__/chromium-desktop/root.png",
    ]) {
      expect(committed).toContain(file);
    }

    const markerFor = (body: string) => {
      const match = /<!-- visual-manifest:(\S*) -->/.exec(body);
      expect(match).not.toBeNull();
      return JSON.parse(
        Buffer.from(match![1], "base64url").toString("utf8"),
      );
    };
    const firstBody = markerFor(readFileSync(capture, "utf8"));
    expect(firstBody.ui_tree).toBe(visualUITreeDigest(repo, "HEAD"));
    expect(firstBody.videos[0].path).toBe(firstVideo);

    // Rerunning the opt-in flow writes another .artifacts/<new HEAD>/ run and
    // publishes it. The second publish must leave the new manifest bound too,
    // so the producer/gate loop converges instead of always being stale.
    const secondSha = afterFirst;
    const secondScreenshot = `maquinista-ui/tests/e2e/.artifacts/${secondSha}/screens/chromium-desktop/root.png`;
    const secondVideo = `maquinista-ui/tests/e2e/.artifacts/${secondSha}/videos/chromium-desktop/spawn-agent.webm`;
    write(repo, secondScreenshot, "screenshot 2");
    write(repo, secondVideo, "video 2");
    const secondManifest = manifestFor(
      repo,
      secondSha,
      secondScreenshot,
      secondVideo,
    );
    write(
      repo,
      `maquinista-ui/tests/e2e/.artifacts/${secondSha}/visual-manifest.json`,
      `${JSON.stringify(secondManifest, null, 2)}\n`,
    );

    expect(publish(secondSha)).toContain("published");
    const afterSecond = git(repo, "rev-parse", "HEAD");
    expect(afterSecond).not.toBe(secondSha);
    expect(visualUITreeDigest(repo, "HEAD")).toBe(secondManifest.ui_tree);
    const secondBody = markerFor(readFileSync(capture, "utf8"));
    expect(secondBody.ui_tree).toBe(visualUITreeDigest(repo, "HEAD"));
    expect(secondBody.videos[0].path).toBe(secondVideo);

    // A genuine source edit still moves the digest, so the binding is not
    // vacuous.
    write(repo, "maquinista-ui/src/app.ts", "export const version = 2;\n");
    git(repo, "add", ".");
    git(repo, "commit", "-m", "ui change");
    expect(visualUITreeDigest(repo, "HEAD")).not.toBe(secondManifest.ui_tree);
    expect(
      visualTreeDigest(git(repo, "ls-tree", "-r", "--full-tree", "HEAD", "--", "maquinista-ui") + "\n"),
    ).toBe(visualUITreeDigest(repo, "HEAD"));
  });
});
