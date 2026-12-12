#!/usr/bin/env bash
# sandbox-sizing-gate.sh — MAQ-292 box gate: measure the 1 vCPU / 256 MiB
# light-agent shape on a real Firecracker host.
#
# Companion to sandbox-e2-gate.sh: this one is about RAM, not disks. It boots
# a 256 MiB guest through firecracker.Provider.SpawnSized, reads the booted
# config.json back to prove Firecracker got the requested shape, then runs the
# real runner binary plus a node allocation inside the guest. A pass is the
# measurement the ticket asks for: 256 MiB is viable for LIGHT agents (the
# fleet/heavy default stays 512 MiB unless the soul spec asks for more).
#
# Builds the test binary and wraps it in `timeout -s TERM`: TestMain
# (kvm_gate_test.go, shared with the other box gates) tears every tracked VM
# down on TERM and exits 99; the driver then re-verifies with pgrep that no
# firecracker process survived.
#
# Usage: scripts/sandbox-sizing-gate.sh [rundir]
# Env:
#   MAQUINISTA_KVM_GATE_ASSETS        default ~/sandbox-assets
#   MAQUINISTA_SIZING_GATE_RUNDIR     default ~/sandbox-sizing-run (never /tmp)
#   MAQUINISTA_SIZING_GATE_ALLOC_MIB  node buffer inside the guest (default 128)
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
ASSETS="${MAQUINISTA_KVM_GATE_ASSETS:-$HOME/sandbox-assets}"
RUNDIR="${MAQUINISTA_SIZING_GATE_RUNDIR:-${1:-$HOME/sandbox-sizing-run}}"

[ -e /dev/kvm ] || { echo "SIZING gate: /dev/kvm not usable — KVM host required"; exit 1; }
[ -f "$ASSETS/rootfs.img" ] || { echo "SIZING gate: $ASSETS/rootfs.img missing (build with scripts/mkrootfs.sh)"; exit 1; }
FCBIN="$(ls "$ASSETS"/firecracker-v*-x86_64 2>/dev/null | sort | tail -1 || true)"
[ -n "$FCBIN" ] || { echo "SIZING gate: no FC binary in $ASSETS (want firecracker-v*-x86_64)"; exit 1; }
mkdir -p "$RUNDIR"

echo "== SIZING gate (MAQ-292): FC=$(basename "$FCBIN") kernel=$(ls "$ASSETS"/vmlinux-* | tail -1 | xargs basename) assets=$ASSETS rundir=$RUNDIR"

BIN="$RUNDIR/firecracker-sizing.test"
( cd "$REPO" && go test -c -o "$BIN" ./internal/sandbox/firecracker )

RC=0
timeout -s TERM 300 env \
  MAQUINISTA_SIZING_GATE=1 \
  MAQUINISTA_KVM_GATE_ASSETS="$ASSETS" \
  MAQUINISTA_SIZING_GATE_RUNDIR="$RUNDIR" \
  MAQUINISTA_SIZING_GATE_ALLOC_MIB="${MAQUINISTA_SIZING_GATE_ALLOC_MIB:-128}" \
  "$BIN" -test.run TestVMSizingGate -test.v -test.timeout 5m || RC=$?

echo "== driver no-orphan re-verify:"
sleep 1
if pgrep -fa "firecracker-v.*--api-sock $RUNDIR" >/dev/null 2>&1; then
  echo "ORPHAN_CHECK=FC_PROCESS_SURVIVED"
  pgrep -fa "firecracker-v.*--api-sock $RUNDIR"
  exit 1
fi
echo "ORPHAN_CHECK=clean"
exit "$RC"
