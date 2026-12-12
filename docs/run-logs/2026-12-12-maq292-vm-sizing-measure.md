# MAQ-292 — 256 MiB light-agent sizing: measurement and box gate

- **Date:** 2026-12-12
- **Host:** implementor sandbox (no `/dev/kvm` exposed; Firecracker boot not
  possible here)
- **Branch:** `maq292`
- **Related:** migration 056, `sandbox.SizedProvider`,
  `agentspawn.SpawnSized`, `firecracker.Provider.SpawnSized`

## Verdict

**256 MiB is a credible LIGHT-agent shape, but the fleet default stays 512
MiB.** The runner's measured resident memory leaves useful headroom inside a
256 MiB guest; the end-to-end proof is now encoded as a box gate
(`TestVMSizingGate`, `scripts/sandbox-sizing-gate.sh`) and runs on the KVM
host. Heavy implementor/fixer workloads keep the 512 MiB default or request
more through their soul spec.

## Host-side measurement (runner RSS)

The implementor sandbox has io/pid/cpu/memory cgroup controllers and a cached
`pi-coding-agent` 0.73.1 install, so the runner's own memory shape was
measured directly from `/proc/<pid>/status` while the TUI was idle:

| workload | peak RSS |
|---|---|
| `pi --version` | ~58–61 MiB |
| idle `pi` TUI (6 s, no model turn) | **108,128 KiB ≈ 106 MiB** |

The guest also pays the Firecracker kernel/busybox/guest-agent baseline
(typically tens of MiB), so 256 MiB leaves roughly 100+ MiB for a light
agent's model turn and tool output. A 128 MiB node buffer is the gate's
working-set probe; allocating it after starting `pi` is the pass condition.

This host measurement is directional, not a substitute for the guest gate: it
does not include the guest kernel, vsock agent, or Firecracker memory layout.

## Box gate (the authoritative measurement)

```sh
scripts/sandbox-sizing-gate.sh
# or:
MAQUINISTA_SIZING_GATE=1 go test -run TestVMSizingGate -v ./internal/sandbox/firecracker
```

The gate:

1. spawns a real VM through `SpawnSized` with **1 vCPU / 256 MiB**;
2. reads the booted `config.json` back and asserts Firecracker received
   `"vcpu_count": 1` / `"mem_size_mib": 256`;
3. reads guest `MemTotal`/`MemAvailable`;
4. runs `/usr/bin/pi --version` plus a node allocation (default 128 MiB) and
   fails on OOM/non-zero exec;
5. checks `serial.log` for OOM-kill evidence;
6. kills the VM and re-verifies the no-orphan contract.

Not run in this implementor sandbox because `/dev/kvm` is absent. The gate is
the measurement artifact; a pass there justifies opting a light template into
`vcpus=1, mem_mib=256` (migration 056 columns / `soul import` sections). It
does not justify lowering the fleet default.

## Recommended shapes

| shape | vcpus | mem_mib | use |
|---|---:|---:|---|
| light | 1 | 256 | reviewer / short-context tasks (after the box gate passes) |
| default | 2 | 512 | unchanged fleet default |
| heavy | 4 | 1024 | implementor / fixer / long-context work |

Sizing remains per agent (template → `agent_souls`); `0` means backend default.
After a gate pass, the operator-facing opt-in is:

```sh
maquinista soul template set-vm pipeline-reviewer 1 256
```
