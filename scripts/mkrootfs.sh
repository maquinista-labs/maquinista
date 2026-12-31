#!/usr/bin/env bash
# mkrootfs.sh — build the sandbox guest rootfs image (P3/P4).
#
# Inputs (paths, all required):
#   $1 = assets dir  : alpine.tar.gz (Alpine minirootfs), guestagent (agent binary)
#   $2 = output img  : rootfs.img path
#   $3 = size        : pipeline-capable images require >=1536M (e.g. 1536M)
#
# Size note (MAQ-295, docs/run-logs/2026-12-14-maq295-rootfs-policy.md):
# 512M was evaluated and rejected. Pre-MAQ-492 baked content was ~399 MiB and
# pre-boot /stage does not fit in 512M — RO injects worktree.tar + task.bundle,
# RW injects task.pack + task.meta. MAQ-492 adds the proof toolchain (~381 MiB
# installed, measured against Alpine 3.21.3's index), so the pipeline floor is
# unchanged but per-VM allocated content is larger; record the build print. The
# P5 cutover hit ENOSPC live. Since mke2fs -d writes a sparse image, shrinking
# SIZE alone also saves no allocated content blocks for cp --sparse=always.
#
# Runs UNPRIVILEGED (mke2fs -d populates the image from a staging dir; no
# root mount needed). The guest boots busybox init with a minimal inittab
# that respawns the vsock guest-agent on port 5001 — no openrc, no network:
# cold-boot speed is a measured P3 gate.
set -euo pipefail

ASSETS=$(realpath "${1:?usage: mkrootfs.sh <assets-dir> <out-img> <size>}")
OUT=$(realpath -m "${2:?}")
SIZE="${3:?}"

# Pipeline-capable floor from MAQ-295 / P5 cutover: the base content (~399 MiB)
# plus pre-boot stage-in exceeds 512M. Keep the warning non-fatal so the script
# stays usable for minimal probes, but a sub-1536M build will fail stage-in at
# spawn time on a task worktree. Compare the numeric size (not a fixed list of
# spellings) so 768M/1200M/1500M cannot silently bypass the floor.
SIZE_MIB=$(printf '%s\n' "$SIZE" | awk '
  {
    s = toupper($0)
    if (s !~ /^[0-9]+([.][0-9]+)?[KMGTP]?$/) exit 1
    unit = "M"
    if (s ~ /[KMGTP]$/) {
      unit = substr(s, length(s), 1)
      s = substr(s, 1, length(s) - 1)
    }
    factor = (unit == "K") ? 1/1024 : (unit == "M") ? 1 : (unit == "G") ? 1024 : (unit == "T") ? 1048576 : (unit == "P") ? 1073741824 : 0
    printf "%.0f\n", s * factor
  }') || SIZE_MIB=
if [ -n "$SIZE_MIB" ] && [ "$SIZE_MIB" -lt 1536 ]; then
  echo "mkrootfs: WARNING: SIZE=$SIZE is below the 1536M pipeline-capable floor (MAQ-295): pre-boot /stage will ENOSPC on real task worktrees" >&2
fi

STAGE=$(mktemp -d /tmp/mkrootfs.XXXXXX)
trap 'rm -rf "$STAGE"' EXIT

echo "== unpack alpine minirootfs"
tar -xzf "$ASSETS/alpine.tar.gz" -C "$STAGE" --no-same-owner

# MAQ-463: a guest without /bin/sh fails every exec channel command at boot
# (the coordinator respawn loop's "fork/exec /bin/sh: no such file or
# directory"). Refuse to build/seal an image whose shell is missing; the
# launcher separately fingerprints each per-VM copy against the sealed base.
if [ ! -e "$STAGE/bin/sh" ]; then
  echo "mkrootfs: $STAGE/bin/sh missing after unpack — refusing to build a guest image without a shell" >&2
  exit 1
fi

echo "== install guest-agent + init files"
# Alpine has no glibc: a CGO/dynamically linked agent installs fine and then
# dies at boot with "can't run '/sbin/guest-agent': No such file or directory"
# (missing interpreter), which reads as a broken image instead of a build flag.
# Build with CGO_ENABLED=0; refuse to bake anything else.
# Build with CGO_ENABLED=0; refuse to bake anything else. `file` is the
# authority — byte-grepping the first bytes misses Go build IDs that live
# deep in the debug info (box binary: "Go build" only at ~1.8 MB).
if command -v file >/dev/null; then
  if ! file "$ASSETS/guestagent" | grep -q 'statically linked'; then
    echo "mkrootfs: $ASSETS/guestagent is not a static binary — refusing (build with CGO_ENABLED=0)" >&2
    exit 1
  fi
fi
install -m 755 "$ASSETS/guestagent" "$STAGE/sbin/guest-agent"

# MAQ-303: the guest completion verb. vsockdone dials the host over vsock
# (CID 2 port 5005) with the done envelope — a guest has no DATABASE_URL,
# so the rootfs's `maquinista-done` is this wrapper, not the host script:
# the envelope IS the verb (ADR-0008 as amended). Same static-binary rule
# as the agent (Alpine has no glibc; refuse anything else).
if [ ! -x "$ASSETS/vsockdone" ]; then
  echo "mkrootfs: $ASSETS/vsockdone missing — build with: CGO_ENABLED=0 GOOS=linux go build -o <assets>/vsockdone ./cmd/vsockdone" >&2
  exit 1
fi
if command -v file >/dev/null; then
  if ! file "$ASSETS/vsockdone" | grep -q 'statically linked'; then
    echo "mkrootfs: $ASSETS/vsockdone is not a static binary — refusing (build with CGO_ENABLED=0)" >&2
    exit 1
  fi
fi
install -m 755 "$ASSETS/vsockdone" "$STAGE/usr/bin/vsockdone"
# The verb keeps its host name so the pipeline souls' completion contract
# ("finish with maquinista-done …") reads verbatim inside a VM; the shim
# passes the same argv shape (<task-id> "<summary>" and flags) through.
cat > "$STAGE/usr/bin/maquinista-done" <<'EOF'
#!/bin/sh
# Guest completion verb (MAQ-303): wraps vsockdone — no DB in the guest.
# Proof wall note (ADR-0021, MAQ-492): the rootfs bakes the proof toolchain
# (go/make/python3/psql) and spawn seeds the Go module-proxy egress, so the
# guest runs the named proofs; the host gates still re-run them on the push.
exec /usr/bin/vsockdone "$@"
EOF
chmod 755 "$STAGE/usr/bin/maquinista-done"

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

# MAQ-493: a guest that cannot install its generated environment manifest
# must not boot as a healthy session — its runner would start with wrong
# egress/credential facts. Fail loud on the serial console and stop init
# here (power off; if that is unavailable, keep sysinit from returning so
# the guest-agent never respawns into a manifest-less session).
manifest_fatal() {
  echo "MANIFEST-FAILED: $*" >&2
  sync
  poweroff -f 2>/dev/null || reboot -f 2>/dev/null || true
  exec /bin/sleep 31536000
}
# P4-7 egress: the loopback forwarder is the guest's first TCP user (the
# exec/pty/follow channels are all vsock), and nothing here brings lo up —
# the 127.0.0.1 address stays assigned but its route is gone, so the forwarder
# binds fine yet every connect to it fails with ENETUNREACH (gate g symptom:
# curl RC=7 → proxy code 000, "Network unreachable" on 127.0.0.1). Bring lo up
# before init respawns the agent; egress must never block boot, hence || true.
# ip/ifconfig are NOT busybox applets in this image (verified via debugfs —
# "applet not found"), hence iproute2 in the apk add below.
ip link set lo up 2>/dev/null || true

# P5 stage-in (MAQ-301 / ADR-0021 unblock 4; write-back family MAQ-304):
# /stage carries the task worktree snapshot the host wrote into this VM's
# disk BEFORE boot (debugfs). Two artifact families, selected by the host:
#
#   RO (reviewer): worktree.tar + task.bundle (replayed seed bundle,
#     refs/heads/task + refs/heads/origin/main) — offline browse + review
#     diff, no network, no pushes.
#   RW (implementor/fixer/merger): task.pack (thin pack with REAL SHAs:
#     tip tree + commit chain down to the merge-base — NO tar, the pack is
#     the content) + task.meta (KEY=VALUE sourced below: branch/head/base/
#     remote/identity). git unpack → refs → shallow → remote → identity →
#     reset --hard materializes /work from the packed tip tree. The guest
#     repo is created SHALLOW at the merge-base so fetch/push negotiation
#     through the git relay only ever moves the slice above the boundary.
#     Pushes land on the SAME branch name the pipeline's drainer and merge
#     queue address.
# Failure must be LOUD on the serial console: an empty-/work reviewer would
# fabricate a verdict; a write-back agent without git cannot deliver. On
# success /stage is removed — its ~90 MB are dead weight for the rest of
# the session.
if [ -f /stage/task.meta ]; then
  . /stage/task.meta
  mkdir -p /work
  # The rootfs bakes /work with the BUILD host's uid (mkrootfs runs
  # unprivileged; mke2fs -d preserves the staging dir's ownership) — git
  # refuses the repo ("detected dubious ownership") BEFORE anything else
  # can run. The guest is single-user root: reclaim FIRST (observed live
  # on the p5gate box proof 09/12 and again on the MAQ-304 pack-only
  # bootstrap).
  chown -R 0:0 /work 2>/dev/null || true
  if git -C /work init -q \
     && git -C /work unpack-objects -q < /stage/task.pack \
     && git -C /work update-ref "refs/heads/$stage_branch" "$stage_head" \
     && git -C /work symbolic-ref HEAD "refs/heads/$stage_branch" \
     && printf '%s\n' "$stage_base" > /work/.git/shallow \
     && { [ -z "$stage_remote" ] \
          || { git -C /work remote add origin "$stage_remote" \
               && git -C /work config remote.origin.fetch \
                    '+refs/heads/main:refs/remotes/origin/main'; }; } \
     && git -C /work config user.name "$stage_ident_name" \
     && git -C /work config user.email "$stage_ident_email" \
     && git -C /work reset -q --hard; then
    rm -f /stage/task.pack /stage/task.meta /stage/worktree.tar /stage/task.bundle
  else
    echo "STAGE-IN-FAILED: write-back git bootstrap (pack/refs/shallow/remote)" >&2
  fi
elif [ -f /stage/worktree.tar ]; then
  mkdir -p /work
  if tar -xf /stage/worktree.tar -C /work; then
    # The rootfs bakes /work with the BUILD host's uid (mkrootfs runs
    # unprivileged; mke2fs -d preserves the staging dir's ownership), and
    # busybox tar as root restores the tar's uid fields — barceloneta's.
    # git then refuses the repo ("detected dubious ownership": /work owner
    # 1000 != euid 0) and every guest git command dies with rc=128. The
    # guest is single-user root: reclaim the tree (observed live on the
    # p5gate box proof 09/12).
    chown -R 0:0 /work 2>/dev/null || true
    if [ -f /stage/task.bundle ]; then
      git -C /work init -q
      if git -C /work fetch -q /stage/task.bundle '+refs/heads/*:refs/heads/*' \
         && git -C /work checkout -q -f -B task refs/heads/task; then
        rm -f /stage/task.pack /stage/task.meta /stage/worktree.tar /stage/task.bundle
      else
        echo "STAGE-IN-FAILED: git bootstrap from /stage/task.bundle" >&2
      fi
    fi
  else
    echo "STAGE-IN-FAILED: tar extract /stage/worktree.tar" >&2
  fi
fi

# MAQ-493: generated environment manifest. agentspawn staged this flat file
# from the deployed rootfs manifest + live egress/conflict rows. pi appends
# .pi/APPEND_SYSTEM.md to its system prompt, so the guest starts already
# knowing the tools, egress/credential policy, proof pointer and (for a
# resolve leg) the parked conflict files. Copy even when no worktree was
# staged: the facts are about the VM, not the task.
if [ -f /stage/guest_manifest.md ]; then
  if ! mkdir -p /work/.pi; then
    manifest_fatal "mkdir /work/.pi"
  fi
  # The generated prompt layer is not task content: exclude /.pi/ from git
  # status/diff so a write-back guest's broad `git add -A` can never capture
  # the manifest in a task commit on the PR branch.
  if git -C /work rev-parse --git-dir >/dev/null 2>&1; then
    if ! mkdir -p /work/.git/info; then
      manifest_fatal "mkdir /work/.git/info"
    fi
    if ! grep -qxF '/.pi/' /work/.git/info/exclude 2>/dev/null; then
      if ! printf '%s\n' '# MAQ-493 generated environment manifest' '/.pi/' >> /work/.git/info/exclude; then
        manifest_fatal "append /.pi/ to .git/info/exclude"
      fi
    fi
  fi
  if ! cp /stage/guest_manifest.md /work/.pi/APPEND_SYSTEM.md; then
    manifest_fatal "copy /stage/guest_manifest.md"
  fi
fi
EOF
chmod 755 "$STAGE/etc/rc.sandbox"

cat > "$STAGE/etc/fstab" <<'EOF'
proc  /proc  proc     defaults 0 0
sysfs /sys   sysfs    defaults 0 0
devpts /dev/pts devpts defaults 0 0
EOF
echo "sandbox" > "$STAGE/etc/hostname"
# Guest-visible environment manifest (MAQ-496, pairs with the environment-
# manifest card): list the limits a leg must not rediscover by trial. Keep it
# short and factual — it is read by agents, not prose documentation.
mkdir -p "$STAGE/etc/maquinista"
cat > "$STAGE/etc/maquinista/environment.md" <<'EOF'
# Guest environment manifest

- Git remote: use MAQUINISTA_GIT_REMOTE (plain http://git.relay/...), branch
  MAQUINISTA_GIT_BRANCH. The host injects credentials; the VM holds no token.
- Pushes must NOT change .github/** (workflow/CI files). The git relay refuses
  such a push before it reaches GitHub: workflow files are host/CI-managed and
  the relay token has no GitHub workflow scope. Push code only; ask the
  operator for a workflow change.
- Proof toolchain is baked: go, make, python3, psql, plus Go module-proxy
  egress. Run the named proofs in-guest (go build/vet/test) at HEAD; never
  substitute an improvised structural check. If go is absent (an image that
  predates MAQ-492), delegate to the host gate and say so. The host gates
  still re-run build/tests on the pushed tree.
- No DATABASE_URL and no gh CLI in the guest. Completion is the
  maquinista-done vsock verb.
EOF
# Runner workspace: P4 spawns agent sessions with cwd=/work.
mkdir -p "$STAGE/work"
# No networking stack of any kind: vsock only.
rm -rf "$STAGE/etc/network"

echo "== install guest runners: node + pi (z.ai) + git + curl + probes + proof toolchain"
# P4-7: the default runner is pi on z.ai GLM (Otavio 03/12 — pi instead of
# claude/anthropic). The build host needs network here: apk (Alpine CDN)
# and npm (registry). pi-coding-agent 0.73.1 is the deployed box version —
# do NOT bump until fork/session equivalence is verified (pi skill).
#
# MAQ-351 guest tooling contract (probes) is superseded by MAQ-492: jq +
# ripgrep stay baked, and the PROOF toolchain is now baked too. Legs kept
# burning turns hunting for go/make/python3/psql and substituting structural
# checks (MAQ-483: 18 toolchain-hunt commands, no `go test`, a brace-counter
# in JS). The guest must be able to run the repo's named proofs; the host
# merge/pre-review gates still re-run them on the pushed tree, so this does
# not weaken the proof wall. Measured Alpine 3.21.3 increment from the
# APKINDEX (`apk add --simulate` on a base guest, 91 MiB -> 472 MiB):
#
#   package payload +139.9 MB, installed content +381 MiB, of which go
#   63.6 MB/191.6 MiB, gcc 53.1 MB/144.1 MiB, musl-dev 3.4 MB/9.9 MiB,
#   binutils 3.2 MB/10.3 MiB, python3 8.1 MB/23.6 MiB, make 118K/232K,
#   postgresql17-client 1.3 MB/3.2 MiB (+ small runtime deps).
#
# The measured cost is accepted for proof quality (MAQ-492, decided on size:
# it roughly doubles per-VM content, but every leg gets the real toolchain).
# Alpine 3.21 names the client package postgresql17-client; `psql` is the
# contract, not the package spelling. Standardize text search on rg (BusyBox
# grep lacks --exclude-dir).
APK="$STAGE/sbin/apk"
# Alpine ≥3.21 ships a DYNAMIC apk (musl + libcrypto) that can't run on the
# glibc build host — execute it through the stage's own musl loader with the
# stage's lib path (the static apk.static no longer ships in minirootfs).
LOADER="$STAGE/lib/ld-musl-x86_64.so.1"
if [ ! -x "$LOADER" ]; then
  echo "mkrootfs: musl loader missing from minirootfs — cannot install guest packages" >&2
  exit 1
fi
# --no-scripts: post-install/trigger scripts need chroot (unprivileged build
# can't). The only lossy one is update-ca-certificates — regenerate the bundle
# by hand right after (guest git does its own TLS inside the CONNECT tunnel).
STAGE_BYTES_BEFORE_APK=$(du -sb "$STAGE" | cut -f1)
LD_LIBRARY_PATH="$STAGE/usr/lib" "$LOADER" "$APK" --root "$STAGE" --arch x86_64 --initdb --no-scripts add nodejs npm git curl iproute2 jq ripgrep go make python3 postgresql17-client
STAGE_BYTES_AFTER_APK=$(du -sb "$STAGE" | cut -f1)
echo "== guest packages: stage content ${STAGE_BYTES_BEFORE_APK} -> ${STAGE_BYTES_AFTER_APK} B (+$((STAGE_BYTES_AFTER_APK - STAGE_BYTES_BEFORE_APK)))"
mkdir -p "$STAGE/etc/ssl/certs"
cat "$STAGE"/usr/share/ca-certificates/mozilla/*.crt > "$STAGE/etc/ssl/certs/ca-certificates.crt" 2>/dev/null || true
for bin in node git curl jq rg go make python3 psql; do
  if [ ! -x "$STAGE/usr/bin/$bin" ]; then
    echo "mkrootfs: $bin missing or not executable in stage — refusing to bake" >&2
    exit 1
  fi
done
# iproute2 lands in sbin on Alpine (usr/sbin or sbin depending on release) —
# checked separately from the usr/bin loop above.
if [ ! -x "$STAGE/usr/sbin/ip" ] && [ ! -x "$STAGE/sbin/ip" ]; then
  echo "mkrootfs: ip missing after iproute2 install — refusing to bake" >&2
  exit 1
fi
HOME="$STAGE/root" npm install --prefix "$STAGE/usr" -g @mariozechner/pi-coding-agent@0.73.1
if [ ! -x "$STAGE/usr/bin/pi" ]; then
  echo "mkrootfs: pi missing or not executable after npm install — refusing to bake" >&2
  exit 1
fi

# pi provider config: the box-verified zai/openai-completions setup with two
# sandbox deltas (plan P4-7):
#   1. baseUrl http:// (not https) — credentialed hosts refuse CONNECT, so
#      the guest speaks plain http to the local egress proxy, which rewrites
#      the scheme upstream and injects the real Authorization header.
#   2. Custom providers need an apiKey in models.json (pi throws without
#      one); the value baked here is the shared egress placeholder — the
#      proxy replaces Authorization host-side from MAQUINISTA_EGRESS_CRED_<REF>,
#      so nothing secret is baked into the image.
# 11/12: the baked default is deepseek/deepseek-v4.1-flash-1017 — the same
# model the house runners use (1M ctx, tool calls, $0.045/M in, $0.25/M out).
# History: 05/12 default moved from z.ai (out of balance) to
# nvidia/nemotron-3.5-lightning:free; the free tier then hit
# 429 free-models-per-day-high-balance and left every guest leg alive with no
# brain. Same openrouter provider, so the egress rule
# (guestModelRules["openrouter"]) is unchanged — this is a model swap only.
# The zai entry stays for the recharge switch: flipping settings.json + the
# egress rule is enough.
mkdir -p "$STAGE/root/.pi/agent"
cat > "$STAGE/root/.pi/agent/models.json" <<'EOF'
{
  "providers": {
    "openrouter": {
      "baseUrl": "http://openrouter.ai/api/v1",
      "api": "openai-completions",
      "apiKey": "sandbox-egress-placeholder",
      "models": [
        {
          "id": "deepseek/deepseek-v4.1-flash-1017",
          "name": "DeepSeek V4.1 Flash 1017 (OpenRouter)",
          "reasoning": true,
          "input": ["text"],
          "cost": {"input": 0.000000045, "output": 0.00000025, "cacheRead": 0.0000000025, "cacheWrite": 0},
          "contextWindow": 1048576,
          "maxTokens": 65536
        }
      ]
    },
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
# MAQ-515 approval policy: the guest pi profile (internal/sandbox/runner)
# launches with --no-extensions, so extension approval dialogs (the only
# approval source in pi 0.73.1) can never wedge a leg. read-discipline is
# loaded explicitly with --extension; no settings key is needed. Keep this
# file free of package/extensions entries that would re-enable approval UIs.
cat > "$STAGE/root/.pi/agent/settings.json" <<'EOF'
{
  "lastChangelogVersion": "0.73.1",
  "defaultProvider": "openrouter",
  "defaultModel": "deepseek/deepseek-v4.1-flash-1017"
}
EOF

# pi proxy preload (P4-7, 03/12): undici's ProxyAgent TUNNELS http:// targets
# via CONNECT, but the egress proxy refuses CONNECT to credentialed hosts —
# the host injects the real Authorization on the absolute-form path, so the
# guest must never open an end-to-end tunnel to them. pi builds
# EnvHttpProxyAgent without proxyTunnel:false, which made every model call
# die as "Connection error." (verified on the box: undici sends CONNECT for
# http://, the proxy 403s, the openai SDK wraps it as APIConnectionError).
# The fix is a node --import preload that wraps globalThis.fetch with a
# proxyTunnel:false dispatcher: http targets go absolute-form through the
# proxy (the curl path), https targets keep CONNECT, no_proxy stays direct.
UNDICI="$STAGE/usr/lib/node_modules/@mariozechner/pi-coding-agent/node_modules/undici/index.js"
CLIJS="$STAGE/usr/lib/node_modules/@mariozechner/pi-coding-agent/dist/cli.js"
if [ ! -f "$UNDICI" ] || ! grep -q "EnvHttpProxyAgent" "$CLIJS"; then
  echo "mkrootfs: pi vendored undici/cli.js layout changed — proxy preload guard failed, refusing to bake" >&2
  exit 1
fi
cat > "$STAGE/usr/lib/pi-proxy-preload.mjs" <<'EOF'
import { EnvHttpProxyAgent } from "/usr/lib/node_modules/@mariozechner/pi-coding-agent/node_modules/undici/index.js";
const agent = new EnvHttpProxyAgent({ bodyTimeout: 0, headersTimeout: 0, proxyTunnel: false });
const builtInFetch = globalThis.fetch;
globalThis.fetch = (input, init) => builtInFetch(input, { ...init, dispatcher: init?.dispatcher || agent });
EOF
# npm installs pi as a symlink (usr/bin/pi → ../lib/.../cli.js); `cat >`
# would follow it and rewrite dist/cli.js with this wrapper (exec self-loop)
# — remove the link first, then write a real file.
rm -f "$STAGE/usr/bin/pi"
cat > "$STAGE/usr/bin/pi" <<'EOF'
#!/bin/sh
# P4-7: preload wraps fetch with a proxyTunnel:false undici dispatcher —
# see /usr/lib/pi-proxy-preload.mjs for the full rationale.
exec node --import /usr/lib/pi-proxy-preload.mjs /usr/lib/node_modules/@mariozechner/pi-coding-agent/dist/cli.js "$@"
EOF
chmod 755 "$STAGE/usr/bin/pi"

# MAQ-495: cap tool output and carry the read discipline into every guest pi
# session. The guestagent exec channel has its own head+tail cap; pi's bash
# tool is a local child process, so the equivalent cap for the actual agent
# tool path is a pi extension (auto-discovered from ~/.pi/agent/extensions).
# The same extension appends the discipline to the system prompt each turn,
# because pi VM spawns do not receive the DB soul via --system-prompt.
mkdir -p "$STAGE/root/.pi/agent/extensions"
cat > "$STAGE/root/.pi/agent/extensions/read-discipline.ts" <<'EOF'
/**
 * MAQ-495: keep bulk tool output out of the model context.
 *
 * The built-in bash tool truncates to 50 KB — still more than the 6-13 KB
 * full-file/--help/ls dumps that dominated the MAQ-483 resolve leg. This
 * extension re-caps bash and file-search/read results to 4 KiB head + 4 KiB
 * tail with a marker that says how much was cut and how to read a range.
 * It also injects the read discipline into every turn's system prompt.
 */
const MAX = 8 * 1024;
const HEAD = MAX / 2;
const TAIL = MAX - HEAD;

function capText(text) {
  const buf = Buffer.from(text, "utf8");
  if (buf.length <= MAX) return text;

  const omitted = buf.length - HEAD - TAIL;
  const head = buf.subarray(0, HEAD).toString("utf8");
  const tail = buf.subarray(buf.length - TAIL).toString("utf8");
  const marker =
    `\n\n[guest tool output truncated: ${buf.length} bytes total; kept first ${HEAD} and last ${TAIL} bytes; ${omitted} bytes omitted. ` +
    'Read a narrower range instead: rg -n \'<pattern>\' <file>, then sed -n \'<start>,<end>p\' <file>. Never re-run the dump with a wider range.]\n\n';
  return head + marker + tail;
}

const DISCIPLINE = `
## Read discipline (MAQ-495)
- Search before reading: run \`rg -n '<pattern>' <path>\` (or \`grep -n\`) first, then read only the line ranges around hits (\`read\` with offset/limit, or \`sed -n '<start>,<end>p' <file>\`). Never dump a whole file with sed, cat, or a full-range read.
- Never run \`--help\` on a long-running daemon or service; read the checked-in docs/source instead.
- Never sweep the filesystem (\`find /\`) or list huge system trees (\`ls /usr/bin\`); scope every search to the repository or the exact path you need.
- Tool output is capped to its first and last 4 KiB. If a result is truncated, narrow the command; do not re-run the same dump with a wider range.
`;

export default function (pi) {
  pi.on("before_agent_start", async (event) => {
    if (event.systemPrompt.includes("Read discipline (MAQ-495)")) return;
    return { systemPrompt: event.systemPrompt + "\n" + DISCIPLINE };
  });

  pi.on("tool_result", async (event) => {
    if (!["bash", "read", "grep", "find", "ls"].includes(event.toolName)) return;
    if (!Array.isArray(event.content)) return;

    let changed = false;
    const content = event.content.map((block) => {
      if (!block || block.type !== "text" || typeof block.text !== "string") return block;
      const capped = capText(block.text);
      if (capped === block.text) return block;
      changed = true;
      return { ...block, text: capped };
    });
    if (changed) return { content };
  });
}
EOF

# MAQ-493: generated rootfs tool manifest. The guest environment manifest
# reads THIS file (via the host-side <rootfs>.manifest) instead of a
# hand-maintained list, so a changed bake list or package version reaches
# every next session automatically. Plain "name version" lines: the Go
# loader in internal/envmanifest accepts both this and JSON.
APK_VERSIONS=$(LD_LIBRARY_PATH="$STAGE/usr/lib" "$LOADER" "$APK" --root "$STAGE" info -v 2>/dev/null || true)
PI_VERSION=$(sed -n 's/^[[:space:]]*"version": "\([^"]*\)".*/\1/p' \
  "$STAGE/usr/lib/node_modules/@mariozechner/pi-coding-agent/package.json" 2>/dev/null | head -n1)
version_of() {
  printf '%s\n' "$APK_VERSIONS" | awk -v pkg="$1" '
    index($0, pkg "-") == 1 {
      s = substr($0, length(pkg) + 2)
      sub(/-r[0-9]+$/, "", s)
      print s
      exit
    }'
}
manifest_tmp="$STAGE/etc/maquinista.manifest.tmp"
mkdir -p "$STAGE/etc/maquinista"
{
  echo "# generated by scripts/mkrootfs.sh — do not hand-edit"
  printf 'node %s\n' "$(version_of nodejs)"
  printf 'npm %s\n' "$(version_of npm)"
  printf 'git %s\n' "$(version_of git)"
  printf 'curl %s\n' "$(version_of curl)"
  printf 'jq %s\n' "$(version_of jq)"
  printf 'rg %s\n' "$(version_of ripgrep)"
  printf 'ip %s\n' "$(version_of iproute2)"
  printf 'pi %s\n' "${PI_VERSION:-baked}"
  printf 'go %s\n' "$(version_of go)"
  printf 'make %s\n' "$(version_of make)"
  printf 'python3 %s\n' "$(version_of python3)"
  printf 'psql %s\n' "$(version_of postgresql17-client)"
} > "$manifest_tmp"
mv "$manifest_tmp" "$STAGE/etc/maquinista/tools.manifest"
# Host copy next to the sealed image: the daemon has no mounted guest fs at
# spawn time, so this is the source envmanifest.LoadRootfsTools reads.
cp "$STAGE/etc/maquinista/tools.manifest" "$OUT.manifest"
echo "== tool manifest: $OUT.manifest"
for bin in node npm git curl jq rg ip pi go make python3 psql; do
  if ! awk -v b="$bin" '$1 == b && $2 != "" { found = 1 } END { exit !found }' "$OUT.manifest"; then
    echo "mkrootfs: tool manifest missing or versionless ${bin} — refusing to bake a drifting manifest" >&2
    exit 1
  fi
done

echo "== build image ($SIZE) via mke2fs -d"
rm -f "$OUT"
MKE2FS=$(command -v mke2fs || echo /sbin/mke2fs)  # ssh non-login shells often miss /sbin in PATH
FINAL_STAGE_BYTES=$(du -sb "$STAGE" | cut -f1)
echo "== final stage content: ${FINAL_STAGE_BYTES} B"
"$MKE2FS" -q -t ext4 -d "$STAGE" "$OUT" "$SIZE"
# MAQ-463: seal the completed image. The launcher fingerprints every per-VM
# copy against the base and refuses a base whose digest does not match this
# manifest, so a copy taken mid-rewrite can never boot as a fresh rootfs.
SHA=$(sha256sum "$OUT" | awk '{print $1}')
printf '%s  %s\n' "$SHA" "$(basename "$OUT")" > "$OUT.sha256"
echo "== seal: $OUT.sha256 ($SHA)"
echo "== OK: $OUT ($(du -h "$OUT" | cut -f1))"
echo "== image size: apparent $(stat -c '%s' "$OUT" 2>/dev/null || echo unknown) B, allocated $(du -B1 "$OUT" | cut -f1) B"
