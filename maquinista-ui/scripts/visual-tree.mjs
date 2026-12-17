// MAQ-376 — the tree binding shared by the visual producer, verifier and
// report script (and mirrored by the Go merge gate).
//
// Evidence is captured before the report commits its screenshots, diffs,
// videos and baseline refreshes. A plain `git rev-parse <ref>:maquinista-ui`
// therefore changes as soon as `make e2e-visual-report` publishes anything,
// which made every real publish invalidate its own marker. Bind to the UI
// source tree instead: the same recursive listing with the evidence paths
// removed. Publishing an artifact cannot move this digest; changing UI code,
// tests or committed baselines (which live in __screenshots__) can.

import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";

export const VISUAL_TREE_EXCLUDES = [
  "maquinista-ui/tests/e2e/.artifacts",
  "maquinista-ui/tests/e2e/__screenshots__",
];

/**
 * visualTreeDigest hashes `git ls-tree -r --full-tree` output after removing
 * entries under VISUAL_TREE_EXCLUDES. It keeps the git object ids and modes,
 * so it changes whenever the retained source tree changes.
 */
export function visualTreeDigest(listing) {
  const hash = createHash("sha256");
  for (const raw of listing.split("\n")) {
    const line = raw.replace(/\r$/, "");
    if (!line) continue;
    const tab = line.indexOf("\t");
    const file = tab >= 0 ? line.slice(tab + 1) : "";
    if (
      VISUAL_TREE_EXCLUDES.some(
        (prefix) => file === prefix || file.startsWith(`${prefix}/`),
      )
    ) {
      continue;
    }
    hash.update(line);
    hash.update("\n");
  }
  return hash.digest("hex");
}

/** Read and hash the retained maquinista-ui tree at ref in repoRoot. */
export function visualUITreeDigest(repoRoot, ref = "HEAD") {
  const listing = execFileSync(
    "git",
    ["ls-tree", "-r", "--full-tree", ref, "--", "maquinista-ui"],
    { cwd: repoRoot, encoding: "utf8" },
  );
  return visualTreeDigest(listing);
}
