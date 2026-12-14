#!/usr/bin/env bash
# deploy-on-merge.sh — the post-merge deploy service body (ADR-0024).
#
# The pipeline drops one uniquely named request file per merge into
# .deploy-requests/. maquinista-deploy.path starts this service on the first
# file; this script drains every request through the guarded `maquinista
# deploy --wait-idle` verb. Request files are removed ONLY after a successful
# deploy, so a failed attempt is retried by systemd (Restart=on-failure).
#
# The script deliberately loops: a merge can land while a deploy is building.
# The next iteration picks its request up; the deploy always pulls the latest
# origin/main, so no merged commit is skipped.
set -euo pipefail

REPO_DIR="${MAQUINISTA_DEPLOY_DIR:-/home/barceloneta/code/maquinista}"
REQ_DIR="${MAQUINISTA_DEPLOY_REQUEST_DIR:-$REPO_DIR/.deploy-requests}"
BIN="${MAQUINISTA_DEPLOY_BIN:-$REPO_DIR/maquinista}"
# systemd starts with a bare PATH; go lives in /usr/local/go/bin on the box.
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:${PATH:-}"

cd "$REPO_DIR"

drain_requests() {
  local files=("$@")
  echo "==> deploy requested by ${#files[@]} merge(s): ${files[*]##*/}"
  # deploy pulls origin/main and waits (--wait-idle) for live task-bound
  # agents and pending/merging queue entries to drain, re-checking right
  # before it stops the unit.
  "$BIN" deploy --wait-idle
  # A request written DURING the deploy is newer than the tree we pulled;
  # leave it for the next loop. Only remove the files this pass covered.
  for f in "${files[@]}"; do
    rm -f "$f"
  done
}

while true; do
  shopt -s nullglob
  reqs=("$REQ_DIR"/*.request)
  shopt -u nullglob
  if [ ${#reqs[@]} -eq 0 ]; then
    # Close the race between "the deploy removed the last request" and "the
    # path unit re-arms": listen for a moment before the service exits.
    sleep 2
    shopt -s nullglob
    reqs=("$REQ_DIR"/*.request)
    shopt -u nullglob
    if [ ${#reqs[@]} -eq 0 ]; then
      echo "==> no deploy requests left — service done"
      exit 0
    fi
  fi
  drain_requests "${reqs[@]}"
done
