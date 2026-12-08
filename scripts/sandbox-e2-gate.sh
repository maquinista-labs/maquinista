#!/usr/bin/env bash
# sandbox-e2-gate.sh — E2 box gate (MAQ-300): two concurrent Firecracker cold
# boots with distinct per-VM disk.img + stale run-dir recovery.
#
# Companion to sandbox-handboot.sh (P3): the hand-proof boots ONE VM at a
# time — sequential boots could never challenge the shared-rootfs assumption
# the per-VM disk copy (PRs #87/#88) retired. This gate runs the Go test
# TestE2ConcurrentBoot (internal/sandbox/firecracker/e2_gate_test.go) against
# the real FC binary/kernel/rootfs in $ASSETS: two concurrent cold boots with
# distinct disk.img, no `Device or resource busy` anywhere, both exec
# channels answered, ORPHAN_CHECK=clean — plus a stale run-dir (crash
# leftovers incl. a live vmux.sock listener) that must not break the next
# boot.
#
# Builds the test binary and wraps it in `timeout -s TERM`: TestMain
# (kvm_gate_test.go, shared with the E2 gate) tears every tracked VM down on
# TERM and exits 99; the driver then re-verifies with pgrep that no
# firecracker process survived.
#
# Usage: scripts/sandbox-e2-gate.sh [rundir]
# Env:
#   MAQUINISTA_KVM_GATE_ASSETS  default ~/sandbox-assets
#   MAQUINISTA_E2_GATE_RUNDIR   default ~/sandbox-e2-run (plan gate 8: never /tmp)
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
ASSETS="${MAQUINISTA_KVM_GATE_ASSETS:-$HOME/sandbox-assets}"
RUNDIR="${MAQUINISTA_E2_GATE_RUNDIR:-${1:-$HOME/sandbox-e2-run}}"

[ -e /dev/kvm ] || { echo "E2 gate: /dev/kvm not usable — KVM host required"; exit 1; }
[ -f "$ASSETS/rootfs.img" ] || { echo "E2 gate: $ASSETS/rootfs.img missing (build with scripts/mkrootfs.sh)"; exit 1; }
FCBIN="$(ls "$ASSETS"/firecracker-v*-x86_64 2>/dev/null | sort | tail -1 || true)"
[ -n "$FCBIN" ] || { echo "E2 gate: no FC binary in $ASSETS (want firecracker-v*-x86_64)"; exit 1; }
mkdir -p "$RUNDIR"

echo "== E2 gate (MAQ-300): FC=$(basename "$FCBIN") kernel=$(ls "$ASSETS"/vmlinux-* | tail -1 | xargs basename) assets=$ASSETS rundir=$RUNDIR"

BIN="$RUNDIR/firecracker-e2.test"
( cd "$REPO" && go test -c -o "$BIN" ./internal/sandbox/firecracker )

RC=0
timeout -s TERM 900 env \
  MAQUINISTA_E2_GATE=1 \
  MAQUINISTA_KVM_GATE_ASSETS="$ASSETS" \
  MAQUINISTA_E2_GATE_RUNDIR="$RUNDIR" \
  "$BIN" -test.run TestE2ConcurrentBoot -test.v -test.timeout 14m || RC=$?

echo "== driver no-orphan re-verify:"
sleep 1
if pgrep -fa "firecracker-v.*--api-sock $RUNDIR" >/dev/null 2>&1; then
  echo "ORPHAN_CHECK=FC_PROCESS_SURVIVED"
  pgrep -fa "firecracker-v.*--api-sock $RUNDIR"
  exit 1
fi
echo "ORPHAN_CHECK=clean"
exit "$RC"
