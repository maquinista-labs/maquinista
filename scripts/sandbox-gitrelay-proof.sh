#!/usr/bin/env bash
# sandbox-gitrelay-proof.sh — MAQ-302 box gate: credentialed git relay for
# guests, proven end to end on a REAL Firecracker microVM.
#
# The proof (internal/sandbox/firecracker/gitrelay_proof_test.go) boots one
# VM and, from inside it, `git clone`s the task repo and `git push`es a
# scratch branch through the full production chain:
#
#   guest git → loopback proxy 3128 → vsock 5004 → host egress proxy
#     → gitrelay.Relay (rewrites http://git.relay/... → upstream, injects
#       the HOST-held token) → authenticated `git http-backend` upstream.
#
# Gates: clone lands in the guest; the guest commit lands as a scratch
# branch on the upstream bare repo (verified host-side); zero bare (401)
# requests ever reached the upstream (no silent empty-auth); an out-of-scope
# clone is refused. ADR-0021 unblock #1.
#
# Builds the test binary and wraps it in `timeout -s TERM`: TestMain
# (kvm_gate_test.go, shared with the KVM/E2 gates) tears every tracked VM
# down on TERM and exits 99; the driver then re-verifies with pgrep that no
# firecracker process survived.
#
# Usage: scripts/sandbox-gitrelay-proof.sh [rundir]
# Env:
#   MAQUINISTA_KVM_GATE_ASSETS        default ~/sandbox-assets
#   MAQUINISTA_GITRELAY_PROOF_RUNDIR  default ~/sandbox-gitrelay-run
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
ASSETS="${MAQUINISTA_KVM_GATE_ASSETS:-$HOME/sandbox-assets}"
RUNDIR="${MAQUINISTA_GITRELAY_PROOF_RUNDIR:-${1:-$HOME/sandbox-gitrelay-run}}"

[ -e /dev/kvm ] || { echo "gitrelay proof: /dev/kvm not usable — KVM host required"; exit 1; }
[ -f "$ASSETS/rootfs.img" ] || { echo "gitrelay proof: $ASSETS/rootfs.img missing (build with scripts/mkrootfs.sh)"; exit 1; }
[ -n "$(command -v git)" ] || { echo "gitrelay proof: git not on PATH (upstream + ground truth need it)"; exit 1; }
FCBIN="$(ls "$ASSETS"/firecracker-v*-x86_64 2>/dev/null | sort | tail -1 || true)"
[ -n "$FCBIN" ] || { echo "gitrelay proof: no FC binary in $ASSETS (want firecracker-v*-x86_64)"; exit 1; }
mkdir -p "$RUNDIR"

echo "== gitrelay proof (MAQ-302): FC=$(basename "$FCBIN") assets=$ASSETS rundir=$RUNDIR"
echo "== ADR-0119: one Go suite / one VM at a time — make sure no other gate is running."

BIN="$RUNDIR/firecracker-gitrelay.test"
( cd "$REPO" && go test -c -o "$BIN" ./internal/sandbox/firecracker )

RC=0
timeout -s TERM 900 env \
  MAQUINISTA_GITRELAY_PROOF=1 \
  MAQUINISTA_KVM_GATE_ASSETS="$ASSETS" \
  MAQUINISTA_GITRELAY_PROOF_RUNDIR="$RUNDIR" \
  "$BIN" -test.run TestGitRelayVMProof -test.v -test.timeout 14m || RC=$?

echo "== driver no-orphan re-verify:"
sleep 1
if pgrep -fa "firecracker-v.*--api-sock $RUNDIR" >/dev/null 2>&1; then
  echo "ORPHAN_CHECK=FC_PROCESS_SURVIVED"
  pgrep -fa "firecracker-v.*--api-sock $RUNDIR"
  exit 1
fi
echo "ORPHAN_CHECK=clean"
exit "$RC"
