#!/usr/bin/env bash
# mkrootfs.sh — build the sandbox guest rootfs image (P3/P4).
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
# Alpine has no glibc: a CGO/dynamically linked agent installs fine and then
# dies at boot with "can't run '/sbin/guest-agent': No such file or directory"
# (missing interpreter), which reads as a broken image instead of a build flag.
# Build with CGO_ENABLED=0; refuse to bake anything else.
if ! head -c 4000 "$ASSETS/guestagent" | grep -aq 'statically linked\|Go BuildID'; then
  echo "mkrootfs: $ASSETS/guestagent is not a Go binary — refusing" >&2
  exit 1
fi
if command -v file >/dev/null && file "$ASSETS/guestagent" | grep -q 'dynamically linked'; then
  echo "mkrootfs: $ASSETS/guestagent is dynamically linked; Alpine has no glibc — rebuild with CGO_ENABLED=0" >&2
  exit 1
fi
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
# P4: the PTY channel spawns children under a real pty (openpty → /dev/pts/N);
# devtmpfs provides /dev/ptmx but the slave side needs devpts mounted.
mkdir -p /dev/pts
mount -t devpts devpts /dev/pts 2>/dev/null || true
hostname sandbox
EOF
chmod 755 "$STAGE/etc/rc.sandbox"

cat > "$STAGE/etc/fstab" <<'EOF'
proc  /proc  proc     defaults 0 0
sysfs /sys   sysfs    defaults 0 0
devpts /dev/pts devpts defaults 0 0
EOF
echo "sandbox" > "$STAGE/etc/hostname"
# Runner workspace: P4 spawns agent sessions with cwd=/work.
mkdir -p "$STAGE/work"
# No networking stack of any kind: vsock only.
rm -rf "$STAGE/etc/network"

echo "== install guest runners: node + pi (z.ai) + git + curl"
# P4-7: the default runner is pi on z.ai GLM (Otavio 03/12 — pi instead of
# claude/anthropic). The build host needs network here: apk (Alpine CDN)
# and npm (registry). pi-coding-agent 0.73.1 is the deployed box version —
# do NOT bump until fork/session equivalence is verified (pi skill).
APK="$STAGE/sbin/apk.static"
[ -x "$APK" ] || APK="$STAGE/sbin/apk"
"$APK" --root "$STAGE" --arch x86_64 --initdb add nodejs npm git curl
HOME="$STAGE/root" npm install --prefix "$STAGE/usr" -g @mariozechner/pi-coding-agent@0.73.1

# pi provider config: the box-verified zai/openai-completions setup with two
# sandbox deltas (plan P4-7):
#   1. baseUrl http:// (not https) — credentialed hosts refuse CONNECT, so
#      the guest speaks plain http to the local egress proxy, which rewrites
#      the scheme upstream and injects the real Authorization header.
#   2. no apiKey field — pi takes it from ZAI_API_KEY, which the runner
#      profile sets to a placeholder (the real key stays in the daemon env
#      as MAQUINISTA_EGRESS_CRED_ZAI; nothing secret is baked into the
#      image).
mkdir -p "$STAGE/root/.pi/agent"
cat > "$STAGE/root/.pi/agent/models.json" <<'EOF'
{
  "providers": {
    "zai": {
      "baseUrl": "http://api.z.ai/api/coding/paas/v4",
      "api": "openai-completions",
      "models": [
        {
          "id": "glm-5.3-flash",
          "name": "GLM-5.3-Flash",
          "reasoning": true,
          "input": ["text"],
          "cost": {"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0},
          "contextWindow": 200000,
          "maxTokens": 131072,
          "compat": {
            "supportsDeveloperRole": false,
            "thinkingFormat": "zai",
            "zaiToolStream": true
          }
        }
      ]
    }
  }
}
EOF
cat > "$STAGE/root/.pi/agent/settings.json" <<'EOF'
{
  "lastChangelogVersion": "0.73.1",
  "defaultProvider": "zai",
  "defaultModel": "glm-5.3-flash"
}
EOF

echo "== build image ($SIZE) via mke2fs -d"
rm -f "$OUT"
MKE2FS=$(command -v mke2fs || echo /sbin/mke2fs)  # ssh non-login shells often miss /sbin in PATH
"$MKE2FS" -q -t ext4 -d "$STAGE" "$OUT" "$SIZE"
echo "== OK: $OUT ($(du -h "$OUT" | cut -f1))"
