#!/bin/sh
# Compute a content fingerprint for the dashboard's build inputs.
#
# The fingerprint covers every git-tracked file under maquinista-ui/src,
# maquinista-ui/public, plus maquinista-ui/package-lock.json. Only the file
# *contents* participate (the per-file hashes are sorted before the final
# digest), so a pure rename — same bytes, different path — does not change
# the fingerprint. mtimes never participate.
#
# This is intentionally based on `git ls-files`: untracked scratch files and
# ignored build output (.next/, node_modules/) are not UI source.
set -eu

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

if ! git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  echo "dashboard-source-hash: $root is not a git worktree" >&2
  exit 1
fi

tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT

# `public/` is optional; listing a non-existent path is a no-op for
# git ls-files. A tracked-but-deleted file contributes a MISSING marker so
# deleting source without staging still changes the fingerprint.
git ls-files -z -- maquinista-ui/src maquinista-ui/public maquinista-ui/package-lock.json |
  while IFS= read -r -d '' path; do
    if [ -f "$path" ]; then
      sha256sum "$path" | cut -d' ' -f1
    else
      printf 'MISSING\t%s\n' "$path"
    fi
  done >"$tmp"

if [ ! -s "$tmp" ]; then
  echo "dashboard-source-hash: no tracked UI sources found under maquinista-ui/{src,public,package-lock.json}" >&2
  exit 1
fi

LC_ALL=C sort "$tmp" | sha256sum | cut -d' ' -f1
