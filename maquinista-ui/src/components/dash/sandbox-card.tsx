"use client";

import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { cn } from "@/lib/utils";
import type {
  EgressAuditRow,
  OverlayFile,
  SandboxDiskSummary,
} from "@/lib/types";

// SandboxCard — fleet-level VM substrate panel on /agents (MAQ-58):
// the per-agent overlay store vs its budget (SANDBOX_MAX_VMS ×
// SANDBOX_VM_DISK_MB — display-only; admission control is the
// enforcer), the existing GC verb surfaced as a button (no new GC
// logic — POST /api/sandbox/disk/gc shells out to
// `maquinista sandbox disk gc`), and the global tail of the egress
// audit with fail-closed rows highlighted. Read-only otherwise.

type DiskPayload = SandboxDiskSummary & {
  gc_candidates: OverlayFile[];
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

export function SandboxCard() {
  const [gcBusy, setGcBusy] = useState(false);
  const queryClient = useQueryClient();

  const disk = useQuery<DiskPayload, Error>({
    queryKey: ["sandbox-disk"],
    queryFn: async () => {
      const res = await fetch("/api/sandbox/disk", { cache: "no-store" });
      if (!res.ok) throw new Error(`GET /api/sandbox/disk ${res.status}`);
      return (await res.json()) as DiskPayload;
    },
    staleTime: 10_000,
    refetchOnWindowFocus: true,
  });

  const egress = useQuery<{ rows: EgressAuditRow[] }, Error>({
    queryKey: ["sandbox-egress-global"],
    queryFn: async () => {
      const res = await fetch("/api/sandbox/egress?limit=8", {
        cache: "no-store",
      });
      if (!res.ok) throw new Error(`GET /api/sandbox/egress ${res.status}`);
      return (await res.json()) as { rows: EgressAuditRow[] };
    },
    staleTime: 5_000,
    refetchOnWindowFocus: true,
  });

  async function runGc() {
    setGcBusy(true);
    try {
      const res = await fetch("/api/sandbox/disk/gc", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ min_age: "24h" }),
      });
      const body = (await res.json().catch(() => ({}))) as {
        ok?: boolean;
        output?: string;
        error?: string;
      };
      if (!res.ok || !body.ok) {
        throw new Error(body.error ?? `HTTP ${res.status}`);
      }
      toast.success(`sandbox disk gc: ${body.output ?? "ok"}`);
      queryClient.invalidateQueries({ queryKey: ["sandbox-disk"] });
    } catch (err) {
      toast.error(
        `sandbox disk gc failed: ${err instanceof Error ? err.message : String(err)}`,
      );
    } finally {
      setGcBusy(false);
    }
  }

  const d = disk.data;
  const budgetPct =
    d && d.budget.total_bytes > 0
      ? Math.min(
          100,
          Math.round((d.stats.apparent_bytes / d.budget.total_bytes) * 100),
        )
      : 0;

  return (
    <Card
      data-testid="sandbox-card"
      className="mt-3 flex flex-col gap-2 p-3 text-xs"
    >
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-sm font-medium">Sandbox</span>
        <span className="text-muted-foreground">
          overlay store vs budget
        </span>
        <span className="ml-auto">
          <Button
            data-testid="sandbox-gc-button"
            size="sm"
            variant="outline"
            disabled={gcBusy || !d}
            onClick={runGc}
            title="maquinista sandbox disk gc --min-age 24h --yes"
          >
            {gcBusy ? "Running GC…" : "GC overlays (24h)"}
          </Button>
        </span>
      </div>

      {disk.isError && (
        <p data-testid="sandbox-disk-error" className="text-destructive">
          {disk.error.message}
        </p>
      )}

      {d && (
        <>
          <div
            data-testid="sandbox-disk-summary"
            className="flex flex-wrap gap-x-3 gap-y-1"
          >
            <span>
              {" "}
              {d.stats.files} overlay{d.stats.files === 1 ? "" : "s"}
            </span>
            <span>
              {humanBytes(d.stats.apparent_bytes)} budgeted ·{" "}
              {humanBytes(d.stats.allocated_bytes)} allocated
            </span>
            <span data-testid="sandbox-disk-budget">
              budget {humanBytes(d.stats.apparent_bytes)} /{" "}
              {humanBytes(d.budget.total_bytes)} ({d.budget.max_vms} ×{" "}
              {humanBytes(d.budget.per_vm_bytes)})
            </span>
            {d.stats.free_bytes !== null && (
              <span className="text-muted-foreground">
                {humanBytes(d.stats.free_bytes)} free on fs
              </span>
            )}
          </div>
          <div
            className="h-1.5 w-full overflow-hidden rounded-full bg-muted"
            role="presentation"
          >
            <div
              data-testid="sandbox-disk-budget-bar"
              data-budget-pct={budgetPct}
              className={cn(
                "h-full rounded-full",
                budgetPct >= 90
                  ? "bg-status-danger"
                  : budgetPct >= 70
                    ? "bg-status-warning"
                    : "bg-status-success",
              )}
              style={{ width: `${Math.max(budgetPct, d.stats.files > 0 ? 2 : 0)}%` }}
            />
          </div>
          {d.gc_candidates.length > 0 && (
            <p data-testid="sandbox-gc-candidates" className="text-muted-foreground">
              {d.gc_candidates.length} overlay(s) look garbage-collectable
              (agent gone, untouched 24h+)
            </p>
          )}
        </>
      )}

      <div className="mt-1 flex flex-wrap items-center gap-2">
        <span className="text-sm font-medium">Egress audit</span>
        <span className="text-muted-foreground">global, most recent first</span>
      </div>
      {egress.isError && (
        <p data-testid="sandbox-egress-error" className="text-destructive">
          {egress.error.message}
        </p>
      )}
      {egress.data && egress.data.rows.length === 0 && (
        <p data-testid="sandbox-egress-empty" className="text-muted-foreground">
          no egress traffic recorded
        </p>
      )}
      {egress.data && egress.data.rows.length > 0 && (
        <ul className="flex flex-col gap-1" data-testid="sandbox-egress-global">
          {egress.data.rows.map((r) => (
            <li
              key={r.id}
              data-testid="sandbox-egress-row"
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
              <span className="max-w-[10rem] truncate text-muted-foreground">
                {r.agent_handle ?? r.agent_id}
              </span>
              <code>{r.host}</code>
              <span className="text-muted-foreground">
                {r.method} {r.path} → {r.status ?? "-"} · {r.reason}
              </span>
              <span className="ml-auto text-muted-foreground">
                {new Date(r.ts).toLocaleTimeString()}
              </span>
            </li>
          ))}
        </ul>
      )}
    </Card>
  );
}
