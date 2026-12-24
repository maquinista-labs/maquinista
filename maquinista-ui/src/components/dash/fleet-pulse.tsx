"use client";

import { useQuery } from "@tanstack/react-query";
import { useRouter } from "next/navigation";

import { cn } from "@/lib/utils";
import type { FleetPulse as FleetPulseCounts } from "@/lib/types";

type Tile = {
  key: string;
  label: string;
  count: number;
  href: string;
  testId: string;
};

export function FleetPulse({ initial }: { initial?: FleetPulseCounts }) {
  const router = useRouter();
  const q = useQuery<FleetPulseCounts, Error>({
    queryKey: ["fleet"],
    queryFn: async () => {
      const res = await fetch("/api/fleet", { cache: "no-store" });
      if (!res.ok) throw new Error(`GET /api/fleet ${res.status}`);
      return (await res.json()) as FleetPulseCounts;
    },
    initialData: initial,
    staleTime: 10_000,
  });

  const f = q.data;
  if (!f) return null;

  const tiles: Tile[] = [
    {
      key: "running",
      label: "Running",
      count: f.running,
      href: "/agents?state=running,idle",
      testId: "fleet-running",
    },
    {
      key: "agent_mail",
      label: "Agent mail",
      count: f.agent_mail_count ?? 0,
      href: "/agents",
      testId: "fleet-agent-mail",
    },
    {
      key: "needs_human",
      label: "Needs human",
      count: f.needs_human,
      href: "/operator",
      testId: "fleet-needs-human",
    },
    {
      key: "in_review",
      label: "In review",
      count: f.in_review,
      href: "/agents?task_status=review",
      testId: "fleet-in-review",
    },
    {
      key: "merge_queue",
      label: "Merge queue",
      count: f.merge_queue,
      href: "/agents?task_status=ready_to_merge",
      testId: "fleet-merge-queue",
    },
    {
      key: "failed_24h",
      label: "Failed 24h",
      count: f.failed_24h,
      href: "/agents?state=failed,frozen",
      testId: "fleet-failed-24h",
    },
  ];

  return (
    <div data-testid="fleet-pulse" className="mb-4 min-w-0">
      <div className="grid grid-cols-3 gap-2 sm:grid-cols-6">
        {tiles.map((t) => {
          const zero = t.count === 0;
          return (
            <button
              key={t.key}
              type="button"
              data-testid={t.testId}
              data-count={t.count}
              data-zero={zero ? "true" : "false"}
              data-href={t.href}
              onClick={() => router.push(t.href)}
              aria-label={`${t.label}: ${t.count}`}
              className={cn(
                "flex min-w-0 flex-col items-center justify-center gap-0.5 overflow-hidden rounded-xl border border-border/60 bg-card px-1.5 py-2 text-center transition-colors hover:bg-accent/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                zero && "border-border/40 bg-muted/30 opacity-60",
              )}
            >
              <span className="max-w-full break-words text-[10px] leading-tight tracking-wide text-muted-foreground uppercase">
                {t.label}
              </span>
              <span
                className={cn(
                  "text-lg leading-none font-semibold tabular-nums",
                  zero ? "text-muted-foreground" : "text-foreground",
                )}
              >
                {t.count}
              </span>
            </button>
          );
        })}
      </div>
    </div>
  );
}
