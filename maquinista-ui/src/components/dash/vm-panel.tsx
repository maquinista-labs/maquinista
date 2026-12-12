"use client";

import { useQuery } from "@tanstack/react-query";

import { Badge } from "@/components/ui/badge";
import { Card } from "@/components/ui/card";
import {
  vmStateClass,
  vmStateLabel,
} from "@/components/dash/backend-badge";
import { cn } from "@/lib/utils";
import type { EgressAuditRow, OverlayFile, VmInfo } from "@/lib/types";

// VmPanel — the agent detail's VM tab (MAQ-58). Shows what the
// sandbox store and the egress tables know about this agent's VM
// substrate: instance id + state, boot age, the writable overlay
// (same shape as `maquinista sandbox disk ls --json`), the egress
// allowlist, and the tail of the egress audit trail. Fail-closed
// blocks (allowed=false, the isolation proof) are highlighted and
// never filtered out.
//
// tmux agents get one quiet line — the badge on the header is all
// they need; this tab is the VM substrate's home.

type SandboxPayload = {
  backend: "tmux" | "vm";
  vm: VmInfo | null;
  egress: {
    rules: {
      agent_id: string;
      host: string;
      scheme: string;
      credential_ref: string | null;
    }[];
    recent: EgressAuditRow[];
  } | null;
};

function humanBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let v = n;
  let u = 0;
  for (; v >= 1024 && u < units.length - 1; v /= 1024, u++) {
    /* walk */
  }
  return `${v >= 10 ? Math.round(v) : v.toFixed(1)} ${units[u]}`;
}

function humanAge(iso: string | null): string {
  if (!iso) return "unknown";
  const ms = Date.now() - new Date(iso).getTime();
  if (ms < 0) return "just booted";
  const s = Math.floor(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ${m % 60}m`;
  return `${Math.floor(h / 24)}d ${h % 24}h`;
}

function overlayLine(o: OverlayFile): string {
  return `${o.agent_id}.img — ${humanBytes(o.apparent_bytes)} budgeted, ${humanBytes(o.allocated_bytes)} allocated`;
}

export function VmPanel({ agentId }: { agentId: string }) {
  const q = useQuery<SandboxPayload, Error>({
    queryKey: ["agent-sandbox", agentId],
    queryFn: async () => {
      const res = await fetch(
        `/api/agents/${encodeURIComponent(agentId)}/sandbox`,
        { cache: "no-store" },
      );
      if (!res.ok) throw new Error(`GET sandbox ${res.status}`);
      return (await res.json()) as SandboxPayload;
    },
    staleTime: 5_000,
    refetchOnWindowFocus: true,
  });

  if (q.isLoading) {
    return (
      <p
        data-testid="vm-panel-loading"
        className="text-sm text-muted-foreground"
      >
        Loading sandbox state…
      </p>
    );
  }
  if (q.isError || !q.data) {
    return (
      <p
        data-testid="vm-panel-error"
        className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
      >
        {q.error?.message ?? "sandbox state unavailable"}
      </p>
    );
  }

  const { backend, vm, egress } = q.data;
  if (backend !== "vm" || !vm) {
    return (
      <p
        data-testid="vm-panel-tmux"
        className="text-sm text-muted-foreground"
      >
        tmux backend — this agent runs in a shared-host tmux window, no VM
        substrate.
      </p>
    );
  }

  const blocked = egress?.recent.filter((r) => !r.allowed) ?? [];
  const allowed = egress?.recent.filter((r) => r.allowed) ?? [];

  return (
    <div className="flex flex-col gap-3" data-testid="vm-panel">
      {/* Instance */}
      <Card className="flex flex-col gap-1 p-3 text-sm" data-testid="vm-instance-card">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-medium">Instance</span>
          <Badge
            variant="outline"
            data-testid="vm-instance-state"
            data-vm-state={vm.state}
            className={cn(vmStateClass(vm.state))}
          >
            {vmStateLabel(vm.state)}
          </Badge>
          {vm.state === "adopted" && (
            <span
              data-testid="vm-adopted-note"
              className="text-xs text-muted-foreground"
            >
              VM alive, agent row parked — reconcile will promote stopped → running
            </span>
          )}
        </div>
        <div className="text-xs text-muted-foreground">
          id <code data-testid="vm-instance-id">{vm.instance_id}</code>
          {" · "}booted {humanAge(vm.booted_at)}
        </div>
        <div className="text-xs text-muted-foreground" data-testid="vm-overlay">
          disk{" "}
          {vm.overlay ? (
            <code>{overlayLine(vm.overlay)}</code>
          ) : (
            "no overlay image in the sandbox store"
          )}
        </div>
      </Card>

      {/* Egress allowlist */}
      <Card className="flex flex-col gap-1 p-3 text-sm" data-testid="vm-egress-rules-card">
        <span className="font-medium">Egress allowlist</span>
        {!egress || egress.rules.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            no rules — the guest boots with no outbound path (fail closed)
          </p>
        ) : (
          <ul className="text-xs" data-testid="vm-egress-rules">
            {egress.rules.map((r) => (
              <li key={`${r.host}:${r.scheme}`}>
                <code>{r.scheme}://{r.host}</code>
                {r.credential_ref && (
                  <span className="text-muted-foreground">
                    {" "}
                    · cred <code>{r.credential_ref}</code> (host-side)
                  </span>
                )}
              </li>
            ))}
          </ul>
        )}
      </Card>

      {/* Egress audit — blocked first: that is the isolation proof */}
      <Card className="flex flex-col gap-2 p-3 text-sm" data-testid="vm-egress-audit-card">
        <div className="flex items-center gap-2">
          <span className="font-medium">Egress audit</span>
          <span className="text-xs text-muted-foreground">
            recent {egress?.recent.length ?? 0}
            {blocked.length > 0 && (
              <span data-testid="vm-egress-blocked-count">
                {" "}
                · {blocked.length} blocked
              </span>
            )}
          </span>
        </div>
        {!egress || egress.recent.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            no egress traffic recorded
          </p>
        ) : (
          <ul className="flex flex-col gap-1 text-xs" data-testid="vm-egress-audit">
            {[...blocked, ...allowed].map((r) => (
              <li
                key={r.id}
                data-testid="vm-egress-row"
                data-allowed={r.allowed}
                className={cn(
                  "flex flex-wrap items-center gap-x-2 rounded px-1.5 py-0.5",
                  !r.allowed && "bg-destructive/10 text-destructive",
                )}
              >
                {!r.allowed && (
                  <Badge variant="destructive" className="h-4 px-1.5 text-[10px]">
                    BLOCKED
                  </Badge>
                )}
                <code>{r.host}</code>
                <span className="text-muted-foreground">
                  {r.method} {r.path}
                </span>
                {r.status !== null && (
                  <span className="text-muted-foreground">→ {r.status}</span>
                )}
                <span className="text-muted-foreground">{r.reason}</span>
                {r.bytes !== null && (
                  <span className="text-muted-foreground">
                    {humanBytes(r.bytes)}
                  </span>
                )}
                <span className="ml-auto text-muted-foreground">
                  {new Date(r.ts).toLocaleTimeString()}
                </span>
              </li>
            ))}
          </ul>
        )}
      </Card>
    </div>
  );
}
