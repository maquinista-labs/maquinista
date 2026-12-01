#!/usr/bin/env bash
# sandbox-handboot.sh — P3 hand-proof: real Firecracker boot + measured gates.
#
# Runs on the sandbox host (barceloneta). Expects in $ASSETS:
#   release-v1.17.0-x86_64/firecracker-v1.17.0-x86_64  (FC binary)
#   vmlinux-6.1.155, rootfs.img (built by mkrootfs.sh), vsockexec
#
# Gates (from plans/draft/sandbox-deployment.md):
#   1. cold boot to agent-ready (ms)
#   2. exec roundtrip over vsock (output + exit code propagation)
#   3. teardown with no orphan FC process
set -euo pipefail

ASSETS="${ASSETS:-$HOME/sandbox-assets}"
VM="$ASSETS/vm0"
FC="$ASSETS/release-v1.17.0-x86_64/firecracker-v1.17.0-x86_64"
KERNEL="$ASSETS/vmlinux-6.1.155"
ROOTFS="$ASSETS/rootfs.img"
CID=3
PORT=5001

mkdir -p "$VM"; cd "$VM"
rm -f api.sock serial.log vmux.sock

cat > config.json <<EOF
{
  "boot-source": {
    "kernel_image_path": "$KERNEL",
    "boot_args": "console=ttyS0 reboot=k panic=1 pci=off"
  },
  "drives": [
    {"drive_id": "rootfs", "path_on_host": "$ROOTFS", "is_root_device": true, "is_read_only": false}
  ],
  "machine-config": {"vcpu_count": 2, "mem_size_mib": 512, "smt": false},
  "vsock": {"guest_cid": $CID, "uds_path": "$VM/vmux.sock"}
}
EOF

T0=$(date +%s%N)
nohup "$FC" --api-sock "$VM/api.sock" --config-file "$VM/config.json" > "$VM/serial.log" 2>&1 &
FCPID=$!
echo "fc pid: $FCPID"

DEADLINE=$((SECONDS + 60))
BOOT_MS=FAILED
while [ $SECONDS -lt "$DEADLINE" ]; do
  if "$ASSETS/vsockexec" --uds "$VM/vmux.sock" "$PORT" true 2>/dev/null; then
    T1=$(date +%s%N)
    BOOT_MS=$(( (T1 - T0) / 1000000 ))
    break
  fi
  sleep 0.1
done

echo "GATE cold_boot_to_agent_ms=$BOOT_MS"
if [ "$BOOT_MS" = FAILED ]; then
  echo "== FAILED — serial console tail:"
  tail -30 "$VM/serial.log"
  kill "$FCPID" 2>/dev/null || true
  exit 1
fi

echo "== exec roundtrip:"
"$ASSETS/vsockexec" --uds "$VM/vmux.sock" "$PORT" 'uname -r; echo $((40+2)); ls / | head -5'

echo "== exit-code propagation (want rc=7):"
set +e
"$ASSETS/vsockexec" --uds "$VM/vmux.sock" "$PORT" 'exit 7'
RC=$?
set -e
echo "got rc=$RC"
if [ "$RC" != 7 ]; then
  echo "EXIT_CODE_GATE=FAIL"; kill "$FCPID" 2>/dev/null || true; exit 1
fi
echo "EXIT_CODE_GATE=ok"

echo "== teardown, no-orphan check:"
kill "$FCPID"
for _ in $(seq 1 50); do
  kill -0 "$FCPID" 2>/dev/null || break
  sleep 0.1
done
if kill -0 "$FCPID" 2>/dev/null; then
  echo "ORPHAN_CHECK=STILL_ALIVE"; exit 1
fi
echo "ORPHAN_CHECK=clean"

echo "== serial evidence (first 2 / last 3 lines):"
grep -m2 . "$VM/serial.log"
tail -3 "$VM/serial.log"
echo "== DONE"
