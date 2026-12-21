"use client";

// Operator quick actions on the task view (MAQ-445). The verb set comes from
// the server (the same catalog the Telegram keyboard renders); this component
// only posts to the shared guarded executor and shows the result. Force merge
// is the one confirm-only verb — it never executes on a single tap.

import { useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import type { TaskAction } from "@/lib/types";

export function TaskActions({
  taskId,
  actions,
  status,
  statusSince,
}: {
  taskId: string;
  actions: TaskAction[];
  /** Status rendered with these buttons; sent so a stale UI card is rejected. */
  status?: string;
  /** Episode timestamp rendered with these buttons (tasks.status_since). */
  statusSince?: string;
}) {
  const [busy, setBusy] = useState<string | null>(null);
  const [last, setLast] = useState<string | null>(null);

  async function fire(action: TaskAction) {
    if (action.confirm) {
      const ok = window.confirm(
        `${action.label} — ${action.description ?? "Confirm this action."}`,
      );
      if (!ok) return;
    }
    setBusy(action.verb);
    setLast(null);
    try {
      const res = await fetch(
        `/api/tasks/${encodeURIComponent(taskId)}/actions/${encodeURIComponent(action.verb)}`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            confirm: Boolean(action.confirm),
            expected_status: status,
            expected_status_since: statusSince,
          }),
        },
      );
      const body = (await res.json().catch(() => ({}))) as {
        error?: string;
        result?: { message?: string; result?: string };
      };
      if (!res.ok) throw new Error(body.error ?? `HTTP ${res.status}`);
      const message = body.result?.message ?? body.result?.result ?? "ok";
      setLast(message);
      toast.success(message);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      setLast(message);
      toast.error(`${action.label} failed: ${message}`);
    } finally {
      setBusy(null);
    }
  }

  if (actions.length === 0) return null;

  return (
    <div data-testid="task-actions" className="flex flex-col gap-2">
      <div className="flex flex-wrap gap-2">
        {actions.map((action) =>
          action.url ? (
            <Button
              key={action.verb}
              asChild
              size="sm"
              variant="outline"
              data-testid={`task-action-${action.verb}`}
            >
              <a href={action.url} target="_blank" rel="noreferrer noopener">
                {action.label}
              </a>
            </Button>
          ) : (
            <Button
              key={action.verb}
              size="sm"
              variant={action.confirm ? "destructive" : "secondary"}
              data-testid={`task-action-${action.verb}`}
              disabled={busy !== null}
              onClick={() => fire(action)}
              title={action.description}
            >
              {busy === action.verb ? `${action.label}…` : action.label}
            </Button>
          ),
        )}
      </div>
      {last && (
        <p
          data-testid="task-action-result"
          className="text-xs text-muted-foreground"
        >
          {last}
        </p>
      )}
    </div>
  );
}
