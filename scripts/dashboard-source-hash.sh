#!/bin/sh
# Compute a content fingerprint for the dashboard's build inputs.
#
# The fingerprint covers every git-tracked file under maquinista-ui/src and
# maquinista-ui/public plus the tracked build configuration at the
# maquinista-ui root (package.json, package-lock.json, next.config.ts,
# tsconfig.json, postcss.config.mjs, components.json). mtimes never
# participate.
#
# For most files only the *content* participates, so a pure rename — same
# bytes, different path — does not change the fingerprint. Two areas are
# path-sensitive and contribute their relative path as well:
#   - maquinista-ui/src/app/** : the path determines the Next.js route.
#   - maquinista-ui/public/**  : the path determines the served URL.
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
#
# xargs keeps this POSIX-sh clean: `read -d` is a bash extension and is not
# understood by dash (the default /bin/sh on the runtime box).
git ls-files -z -- \
  maquinista-ui/src \
  maquinista-ui/public \
  maquinista-ui/package.json \
  maquinista-ui/package-lock.json \
  maquinista-ui/next.config.ts \
  maquinista-ui/tsconfig.json \
  maquinista-ui/postcss.config.mjs \
  maquinista-ui/components.json |
  xargs -0 sh -c '
    for path do
      case "$path" in
        maquinista-ui/src/app/*|maquinista-ui/public/*)
          hash_path=1
          ;;
        *)
          hash_path=0
          ;;
      esac
      if [ -f "$path" ]; then
        digest="$(sha256sum "$path" | cut -d" " -f1)"
        if [ "$hash_path" = 1 ]; then
          printf "PATH\t%s\t%s\n" "$path" "$digest"
        else
          printf "%s\n" "$digest"
        fi
      else
        printf "MISSING\t%s\n" "$path"
      fi
    done
  ' sh >"$tmp"

if [ ! -s "$tmp" ]; then
  echo "dashboard-source-hash: no tracked UI sources found under maquinista-ui/{src,public} or the root build config" >&2
  exit 1
fi

LC_ALL=C sort "$tmp" | sha256sum | cut -d' ' -f1
