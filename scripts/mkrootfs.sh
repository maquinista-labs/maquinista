#!/usr/bin/env bash
# mkrootfs.sh — build the sandbox guest rootfs image (P3).
#
# Inputs (paths, all required):
#   $1 = assets dir  : alpine.tar.gz (Alpine minirootfs), guestagent (agent binary)
#   $2 = output img  : rootfs.img path
#   $3 = size        : e.g. 512M
#
# Runs UNPRIVILEGED (mke2fs -d populates the image from a staging dir; no
# root mount needed). The guest boots busybox init with a minimal inittab
# that respawns the vsock guest-agent on port 5001 — no openrc, no network:
# cold-boot speed is a measured P3 gate.
set -euo pipefail

ASSETS=$(realpath "${1:?usage: mkrootfs.sh <assets-dir> <out-img> <size>}")
OUT=$(realpath -m "${2:?}")
SIZE="${3:?}"
STAGE=$(mktemp -d /tmp/mkrootfs.XXXXXX)
trap 'rm -rf "$STAGE"' EXIT

echo "== unpack alpine minirootfs"
tar -xzf "$ASSETS/alpine.tar.gz" -C "$STAGE" --no-same-owner

echo "== install guest-agent + init files"
install -m 755 "$ASSETS/guestagent" "$STAGE/sbin/guest-agent"

cat > "$STAGE/etc/inittab" <<'EOF'
# Sandbox guest: minimal busybox init. No openrc — respawn the vsock
# exec agent directly; it IS the guest's purpose.
::sysinit:/etc/rc.sandbox
::respawn:/sbin/guest-agent
::restart:/sbin/init
::shutdown:/bin/umount -a -r
EOF

cat > "$STAGE/etc/rc.sandbox" <<'EOF'
#!/bin/sh
mount -t proc none /proc
mount -t sysfs none /sys
mount -t devtmpfs none /dev 2>/dev/null || true
hostname sandbox
EOF
chmod 755 "$STAGE/etc/rc.sandbox"

cat > "$STAGE/etc/fstab" <<'EOF'
proc  /proc  proc     defaults 0 0
sysfs /sys   sysfs    defaults 0 0
EOF
echo "sandbox" > "$STAGE/etc/hostname"
# No networking stack of any kind: vsock only.
rm -rf "$STAGE/etc/network"

echo "== build image ($SIZE) via mke2fs -d"
rm -f "$OUT"
MKE2FS=$(command -v mke2fs || echo /sbin/mke2fs)  # ssh non-login shells often miss /sbin in PATH
"$MKE2FS" -q -t ext4 -d "$STAGE" "$OUT" "$SIZE"
echo "== OK: $OUT ($(du -h "$OUT" | cut -f1))"
