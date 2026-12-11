# MAQ-341 — the guest stops asking for a brain that doesn't exist: bake deepseek/deepseek-v4.1-flash-1017

- **Date:** 2026-12-11
- **Host:** barceloneta (KVM, `/dev/kvm`; assets `~/sandbox-assets`; rootfs rebuilt to a new file then renamed, rollback kept)
- **PR:** #135 (`guest-model-deepseek` worktree) → squash `7a5d62b` on `main`; deployed `scripts/deploy-barceloneta.sh` (build 7a5d62b, migrations current, service active)

## Verdict

**The guest's model is no longer nemotron.** `scripts/mkrootfs.sh` baked
`nvidia/nemotron-3.5-lightning:free` as the pi default (openrouter provider +
`settings.json` `defaultModel`), and the model lives **inside the rootfs** — it is
not an env var, so no host credential change ever reached it. Since 21:16 UTC
11/12 OpenRouter answered `429 free-models-per-day-high-balance` for that id, and
every guest leg booted into a VM with no model behind it: the pipeline churned
spawn → dead leg → respawn for ~70 min with a healthy-looking substrate.

The fix is config-only: the baked default becomes
`deepseek/deepseek-v4.1-flash-1017`, the same model the house runners use
(1M ctx, tool calls), on the **same openrouter credential and the same egress
rule** — so `guestModelRules["openrouter"]` and the seeded
`sandbox_egress_rules` row are untouched. Real pricing is baked too
(0.045/M in, 0.25/M out, cacheRead 2.5e-9) and `reasoning: true`, so ledger costs
stop reading zero.

## Proof

1. **Why nemotron** — the last guest leg's own transcript, `~/sandbox-run/implementor-84ec719a-…-r97/transcript/*.jsonl`:

```
{"type":"model_change", ... "provider":"openrouter","modelId":"nvidia/nemotron-3.5-lightning:free"}
```

2. **Rootfs rebuilt and verified before the swap** (image content, not the repo):

```
$ sudo debugfs -R "cat /root/.pi/agent/settings.json" rootfs.img.new
{ "lastChangelogVersion": "0.73.1", "defaultProvider": "openrouter",
  "defaultModel": "deepseek/deepseek-v4.1-flash-1017" }

$ sudo debugfs -R "cat /root/.pi/agent/models.json" rootfs.img.new
"baseUrl": "http://openrouter.ai/api/v1",   ← unchanged (egress proxy, not DNS)
"id": "deepseek/deepseek-v4.1-flash-1017", "reasoning": true,
"cost": {"input": 0.000000045, "output": 0.00000025, "cacheRead": 0.0000000025},
"contextWindow": 1048576, "maxTokens": 65536
```

3. **The credential reaches the model** (the guest's own OR key, 200, no 429):

```
model deepseek/deepseek-v4.1-flash-1017 → "ok" | usage.cost 7.448e-06 USD
key: label "maquinista" | $109.83 remaining | no free-tier flag
```

4. **Deploy:** `7a5d62b` active on the box, migrations current. Old image kept at
`~/sandbox-assets/rootfs.img.bak-nemotron-20261211` (rollback = `mv` back; no code
path depends on the model id).

**Not yet proven on the box:** a *live guest leg* calling deepseek — no implementor/fixer
dispatch happened after the swap (the box has only the host-bound healer running, ADR-0021).
The remaining gap is dispatch-time only; the 429 cause is the model id, and that id is gone
from the image.

## Related

- The sweep bug that caused the spawn churn is MAQ-339 (fix still open); the
  `agents_backfill_tmux_window` trigger stays until it lands.
- MAQ-294 (per-VM `serial.log` cap) is sitting in `pending_approval` — untouched by this change.