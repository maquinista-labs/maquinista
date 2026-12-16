"use client";

import { useQuery } from "@tanstack/react-query";

import { Card } from "@/components/ui/card";

// Local UI health. This slice is stateless: the pod holds no DSN, so there is
// no Postgres pool or watchdog detail to report from the browser. `/api/healthz`
// is the UI's own probe (exempt from the auth gate) and answers only what the
// pod knows about itself; anything DB-derived lives behind the gateway.
type UIHealth = {
  ok: boolean;
  version: string;
  uptime_ms: number;
  pid: number;
};

function humanDuration(ms: number): string {
  const s = Math.floor(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${s % 60}s`;
  const h = Math.floor(m / 60);
  return `${h}h ${m % 60}m`;
}

export function SystemHealthCard() {
  const q = useQuery<UIHealth, Error>({
    queryKey: ["healthz"],
    queryFn: async () => {
      const res = await fetch("/api/healthz", { cache: "no-store" });
      if (!res.ok) throw new Error(`GET /api/healthz ${res.status}`);
      return (await res.json()) as UIHealth;
    },
    staleTime: 5_000,
    refetchOnWindowFocus: true,
  });

  const h = q.data;
  if (!h) return null;

  return (
    <Card
      data-testid="system-health-card"
      className="mt-3 flex flex-wrap gap-x-4 gap-y-1 p-3 text-xs"
    >
      <span data-testid="health-uptime">up {humanDuration(h.uptime_ms)}</span>
      <span className="text-muted-foreground">ui {h.version}</span>
      <span className="text-muted-foreground">pid {h.pid}</span>
    </Card>
  );
}
