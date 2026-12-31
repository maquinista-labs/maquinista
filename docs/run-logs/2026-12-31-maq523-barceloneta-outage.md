# MAQ-523 — Barceloneta engine-host outage (2026-12-29)

- **Status:** OPEN — root cause not yet established; needs physical access to
  barceloneta. This file is the evidence hand-off and the on-box procedure,
  not a completed diagnosis.
- **Ticket:** Linear MAQ-523 — root-cause the outage, restart the engine +
  gateway, document the cause.
- **Host:** barceloneta, the ASUS NUC / Proxmox 9 home server that runs the
  engine tier (orchestrator + gateway + Postgres + cloudflared), per
  [ADR-0004](../../ADRs/0004-barceloneta-nuc-execution-box.md) and
  [arch/deploy.md](../../arch/deploy.md).
- **Detected:** 2026-12-29 ~11:54 local by operator screenshots. The host had
  already been dark since ~2026-12-28 late evening, so the outage ran 12+ h
  before a human noticed.
- **Investigated from:** the task implementor sandbox, 2026-12-31. That
  substrate has no tailnet route (`nc 100.74.121.4 22` → network
  unreachable), no `ssh`/`tailscale`, and public egress is denied by the
  sandbox proxy (`CONNECT tunnel failed, response 403` for both
  `maquinista.46-225-43-58.sslip.io` and `gateway.46-225-43-58.sslip.io`).
  No command in this run-log was executed against the host.

## Observed evidence

| Observation | Meaning |
|---|---|
| `maquinista-ui` rendered all tabs with `502` from `maquinista-router` | The brisakube UI/router tier was up. The router's upstream — the engine-side gateway through the cloudflared tunnel — was unavailable. |
| Router was itself up | The failure is on the engine side of the router, not the public ingress or the UI pod. |
| Barceloneta offline on the tailnet | `tailscale status` reported `tx 11544 rx 0` at ~15:00Z on 2026-12-29; no reply packets from the host. |
| SSH impossible | The host could not be reached even on the operator tailnet. |
| `wtmp begins Tue Aug 25 22:33:00 2026` | The last recorded boot predates the incident. This is the wtmp horizon, not proof that the box booted on 2026-12-28; the on-box boot history below is the authoritative check. |

The router-side `502` and the tailnet silence are consistent with the engine
host being down or network-isolated. They do **not** distinguish power loss,
ISP failure, hardware failure or an OOM/stall. Asserting one of those without
the on-box evidence below would be invention, so this run-log leaves the
cause open.

## Root-cause hypotheses and discriminating evidence

| Hypothesis | What it would explain | Evidence that confirms / rules it out |
|---|---|---|
| **Power loss / no auto-boot** (home host; ADR-0004 explicitly lists power cuts as a home-host reality) | Host off after a mains event; may stay off even after mains returns if the BIOS AC-power-recovery setting is off. | UPS event log, PSU/front-panel LED, BIOS “power on after power loss”, `last -x`, `journalctl --list-boots`, wall-clock drift. A cold boot with no preceding clean shutdown points here. |
| **Residential ISP / upstream network loss** | Host is alive but unreachable over tailnet and cloudflared; router sees `502`. | Host `uptime` spans the incident, local services healthy, `tailscale status`/`cloudflared` logs show dial failures, `ping 1.1.1.1` fails from the console. |
| **Hardware fault / kernel panic / NVMe failure** | Host frozen or crashes early; no SSH, no tunnel. | Monitor/keyboard console shows panic, pstore entries, `journalctl -k -b -1` errors, `smartctl`/`nvme smart-log` failures, repeated boot attempts. |
| **Memory pressure / OOM / PVE-induced stall** | Engine or whole host stalls under Firecracker + PVE + LXC load. | OOM-kill lines in the previous boot, `systemctl --failed`, PVE/LXC state, memory floor violations (`arch/sandbox.md` capacity gate), no clean explanation in the logs. |

## On-box procedure (Otavio / physical access)

Capture evidence **before** rebooting if the box is on and reachable from a
local console; a reboot erases the volatile part of the diagnosis.

### 1. Physical state

- Is the NUC powered? PSU LED, fan, front-panel LED; is the UPS on battery or
  bypass; did the UPS log a mains event?
- Is a monitor/keyboard attached? If the console shows a panic, freeze or
  firmware screen, photograph it before touching power.
- Check the BIOS/UEFI “AC Power Recovery / Restore on AC Power Loss” setting.
  If it is off, a power cut alone explains the indefinite darkness even after
  mains returned.

### 2. Boot and kernel history

```sh
date; uptime -s; cat /proc/uptime
last -x | head -30
journalctl --list-boots --no-pager
journalctl -b -1 -p err..alert --no-pager | tail -200
journalctl -k -b -1 --no-pager | grep -iE 'oom|out of memory|panic|mce|thermal|nvme|ext4|i/o error' | tail -100
dmesg -T | tail -200
ls -la /sys/fs/pstore/ 2>/dev/null
```

The previous boot (`-b -1`) is usually the one that died. A clean shutdown
versus a hard cut, an OOM run, and a storage error each leave different marks
there.

### 3. Hardware and service health

```sh
free -h; uptime; systemctl --failed --no-pager
smartctl -a /dev/nvme0 2>/dev/null | tail -40
nvme smart-log /dev/nvme0 2>/dev/null
pveversion; pvesm status; pct list
systemctl status maquinista maquinista-tunnel postgresql --no-pager
journalctl -u maquinista -b -1 --no-pager | tail -200
```

Also inspect the Proxmox/LXC guests (`ct100`–`ct102` per ADR-0004): if the
whole host survived but only some services died, the cause is not physical.

### 4. Network path

```sh
ip -br a; ip r; resolvectl status 2>/dev/null
ping -c 3 1.1.1.1
tailscale status; systemctl status tailscaled --no-pager
journalctl -u tailscaled --since '-2 days' --no-pager | tail -100
systemctl status maquinista-tunnel --no-pager
journalctl -u maquinista-tunnel --since '-2 days' --no-pager | tail -100
```

If the host is up and only the network path is broken, do **not** restart the
orchestrator; repair the network/tailscale/tunnel and keep the engine intact.

### 5. Restart order once the box is reachable

```sh
# Postgres first — the gateway and orchestrator both depend on it.
sudo -n systemctl status postgresql --no-pager
sudo -n systemctl restart maquinista
sudo -n systemctl restart maquinista-tunnel
sleep 4
systemctl is-active maquinista maquinista-tunnel postgresql
journalctl -u maquinista --since '-2 min' --no-pager | grep -iE 'panic|fatal|ERROR' || true
curl -fsS http://127.0.0.1:8901/healthz
```

Then verify the public chain from brisakube / outside the tailnet:

```sh
curl -fsS https://gateway.46-225-43-58.sslip.io/healthz
curl -fsS https://maquinista.46-225-43-58.sslip.io/healthz
# Full public gate (probes, auth, dashboard REST, SSE):
maquinista-router/deploy/gate.sh
```

The daemon reconciles agents from the DB on start, so pane restoration is not
a manual step. If a deploy request was queued while the host was down, verify
the binary freshness on boot rather than assuming the post-merge unit ran.

## What must be added after physical access

Replace the open status with the confirmed cause and the evidence that
separates it from the other rows in the hypothesis table. At minimum record:

- the exact power/console state found;
- `last -x` / `journalctl --list-boots` and the previous-boot error tail;
- whether the engine, Postgres, tailscale or cloudflared was the first
  failure;
- the restart commands that actually brought the public chain back;
- the elapsed time from power/network restoration to green.

## Follow-ups this outage already justifies

- **Detection took 12+ h and came from hand-watching screenshots.** The
  public edge should alarm on engine unavailability independently of the
  engine host (brisakube/router-side probe of
  `https://gateway.<ip>.sslip.io/healthz`, plus a Telegram/Pipeline note),
  instead of waiting for a human to open the dashboard.
- **Home-host power is an accepted failure mode (ADR-0004), but not an
  accepted multi-hour blindness.** Decide whether the box gets UPS telemetry,
  BIOS AC-power-recovery, or a remote power switch; without at least one of
  them, a mains cut can keep the engine dark indefinitely.
- **OOM/coexistence budget remains a live suspect** (Firecracker + PVE + LXC
  on 16 GB). If the previous boot shows OOM kills, that is a separate
  reliability ticket, not a one-off restart.
