"use client";

import { useState } from "react";
import { useQuery } from "@tanstack/react-query";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import type { Artifact } from "@/lib/types";

// ArtifactPanel — the right-panel viewer for ADR-0012 S-1a.
//
// The list is left, the published bundle renders in a sandboxed iframe on the
// right. `allow-scripts` keeps an interactive app alive; the absence of
// `allow-same-origin` gives it an opaque origin. The gateway response also
// carries `Content-Security-Policy: sandbox allow-scripts; default-src 'none'`
// so host-origin reads are blocked even if this attribute is dropped.
function humanBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  return `${(n / 1024).toFixed(1)} KiB`;
}

export function ArtifactPanel({ agentId }: { agentId: string }) {
  const q = useQuery<Artifact[], Error>({
    queryKey: ["agent-artifacts", agentId],
    queryFn: async () => {
      const res = await fetch(
        `/api/agents/${encodeURIComponent(agentId)}/artifacts`,
        { cache: "no-store" },
      );
      if (!res.ok) throw new Error(`GET artifacts ${res.status}`);
      const body = (await res.json()) as { artifacts: Artifact[] };
      return body.artifacts ?? [];
    },
    staleTime: 5_000,
    refetchOnWindowFocus: true,
  });

  const [selected, setSelected] = useState<string | null>(null);

  if (q.isLoading) {
    return (
      <p
        data-testid="artifact-panel-loading"
        className="text-sm text-muted-foreground"
      >
        Loading artifacts…
      </p>
    );
  }
  if (q.isError) {
    return (
      <p
        data-testid="artifact-panel-error"
        className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
      >
        {q.error?.message ?? "artifacts unavailable"}
      </p>
    );
  }

  const artifacts = q.data ?? [];
  if (artifacts.length === 0) {
    return (
      <p
        data-testid="artifact-empty"
        className="text-sm text-muted-foreground"
      >
        No artifacts published yet — an agent can publish one with{" "}
        <code>maquinista artifact publish app.html</code>.
      </p>
    );
  }

  const current =
    artifacts.find((a) => a.id === selected) ?? artifacts[0];

  return (
    <div
      data-testid="artifact-panel"
      className="grid gap-3 md:grid-cols-[minmax(0,0.9fr)_minmax(0,1.6fr)]"
    >
      <div className="flex flex-col gap-2" data-testid="artifact-list">
        {artifacts.map((a) => {
          const active = a.id === current.id;
          return (
            <button
              key={a.id}
              type="button"
              data-testid={`artifact-item-${a.slug}`}
              aria-pressed={active}
              onClick={() => setSelected(a.id)}
              className={`rounded border p-3 text-left text-sm ${
                active
                  ? "border-primary bg-primary/10"
                  : "border-border hover:bg-accent"
              }`}
            >
              <div className="flex items-center gap-2">
                <span className="font-medium">{a.title}</span>
                {a.hosting_enabled && (
                  <Badge variant="outline" data-testid="artifact-hosted-badge">
                    hosted
                  </Badge>
                )}
              </div>
              <div className="mt-1 text-xs text-muted-foreground">
                {humanBytes(a.bytes)} · {a.slug}
              </div>
            </button>
          );
        })}
      </div>

      <Card
        className="flex min-h-[22rem] flex-col gap-2 p-3"
        data-testid="artifact-viewer"
      >
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <span className="font-medium" data-testid="artifact-title">
            {current.title}
          </span>
          <span className="text-xs text-muted-foreground">
            {current.contract} · {humanBytes(current.bytes)}
          </span>
          {!current.hosting_enabled && (
            <Badge variant="outline" data-testid="artifact-local-badge">
              viewer-only (hosting off)
            </Badge>
          )}
        </div>
        <div className="text-xs text-muted-foreground">
          URL stub <code data-testid="artifact-url-stub">{current.url_stub}</code>
        </div>
        <iframe
          data-testid="artifact-frame"
          title={current.title}
          src={`/api/artifacts/${encodeURIComponent(current.id)}/html`}
          sandbox="allow-scripts"
          referrerPolicy="no-referrer"
          className="h-[26rem] w-full rounded border bg-background"
        />
        <div className="flex items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            data-testid="artifact-reload"
            onClick={() => q.refetch()}
          >
            Reload latest
          </Button>
          <span className="text-xs text-muted-foreground">
            sandboxed iframe · CSP blocks host-origin access
          </span>
        </div>
      </Card>
    </div>
  );
}
