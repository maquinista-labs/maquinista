"use client";

// Operator quick actions on the task view (MAQ-445, hierarchy MAQ-502). The
// verb set comes from the server (the same catalog the Telegram keyboard
// renders); this component only posts to the shared guarded executor and
// shows the result. Force merge is the one confirm-only verb — it never
// executes on a single tap.

import { useState } from "react";
import {
  CheckIcon,
  ClockIcon,
  ExternalLinkIcon,
  SearchIcon,
  TriangleAlertIcon,
  WrenchIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import type { TaskAction } from "@/lib/types";

const ACTION_ICONS = {
  resolve: CheckIcon,
  investigate: SearchIcon,
  snooze: ClockIcon,
  repair: WrenchIcon,
  force_merge: TriangleAlertIcon,
} as const;

type ActionIcon = (typeof ACTION_ICONS)[keyof typeof ACTION_ICONS];

function iconFor(verb: string): ActionIcon | null {
  return ACTION_ICONS[verb as keyof typeof ACTION_ICONS] ?? null;
}

export function TaskActions({
  taskId,
  actions,
  status,
  statusSince,
  ticketUrl,
  prUrl,
}: {
  taskId: string;
  actions: TaskAction[];
  /** Status rendered with these buttons; sent so a stale UI card is rejected. */
  status?: string;
  /** Episode timestamp rendered with these buttons (tasks.status_since). */
  statusSince?: string;
  /** Linear ticket link, rendered in the shared links row. */
  ticketUrl?: string | null;
  /** PR/GitHub link, rendered beside the ticket when present. */
  prUrl?: string | null;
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

  // One primary verb, a compact group of secondary actions, then link rows.
  // Unknown/future verbs still render in the secondary group so a catalog
  // addition never silently disappears from the dashboard.
  const primary = actions.find(
    (action) => action.verb === "approve" && !action.url,
  );
  const forceMerge = actions.find(
    (action) => action.verb === "force_merge" && !action.url,
  );
  const grouped = actions.filter(
    (action) =>
      !action.url &&
      action !== primary &&
      action !== forceMerge &&
      action.verb !== "link" &&
      action.verb !== "force_merge",
  );
  const linkAction = actions.find(
    (action) => action.verb === "link" && action.url,
  );

  // The gateway's link action points at the ticket (or the PR when there is
  // no ticket). Prefer the task's explicit URLs so both rows can render.
  const ticket = ticketUrl || (!prUrl ? linkAction?.url : undefined);
  const pullRequest =
    prUrl || (ticket && linkAction?.url !== ticket ? linkAction?.url : undefined);

  const links: Array<{
    key: string;
    testId: string;
    label: string;
    url: string;
  }> = [];
  if (ticket) {
    links.push({
      key: "ticket",
      testId: linkAction
        ? `task-action-${linkAction.verb}`
        : "task-action-ticket",
      label: "Linear ticket",
      url: ticket,
    });
  }
  if (pullRequest) {
    links.push({
      key: "pr",
      testId: "task-action-pr",
      label: "Pull request",
      url: pullRequest,
    });
  }

  if (actions.length === 0 && links.length === 0) return null;

  return (
    <div data-testid="task-actions" className="flex flex-col gap-3">
      {primary && (
        <div data-testid="task-actions-primary">
          <Button
            className="min-h-12 w-full gap-2 text-sm"
            size="lg"
            data-testid={`task-action-${primary.verb}`}
            disabled={busy !== null}
            onClick={() => fire(primary)}
            title={primary.description}
          >
            {busy === primary.verb ? `${primary.label}…` : primary.label}
          </Button>
        </div>
      )}

      {grouped.length > 0 && (
        <div
          data-testid="task-actions-group"
          className="grid grid-cols-2 gap-2"
        >
          {grouped.map((action) => {
            const Icon = iconFor(action.verb);
            return (
              <Button
                key={action.verb}
                size="lg"
                variant="secondary"
                className="min-h-11 w-full justify-start gap-2 text-sm"
                data-testid={`task-action-${action.verb}`}
                disabled={busy !== null}
                onClick={() => fire(action)}
                title={action.description}
              >
                {Icon && <Icon aria-hidden="true" />}
                {busy === action.verb ? `${action.label}…` : action.label}
              </Button>
            );
          })}
        </div>
      )}

      {links.length > 0 && (
        <div data-testid="task-actions-links" className="flex flex-col gap-2">
          {links.map((link) => (
            <Button
              key={link.key}
              asChild
              variant="outline"
              className="min-h-11 w-full justify-between gap-2 text-sm"
              data-testid={link.testId}
            >
              <a href={link.url} target="_blank" rel="noreferrer noopener">
                <span>{link.label}</span>
                <ExternalLinkIcon aria-hidden="true" />
              </a>
            </Button>
          ))}
        </div>
      )}

      {forceMerge && (
        <Button
          size="lg"
          variant="destructive"
          className="min-h-11 w-full justify-start gap-2 text-sm"
          data-testid={`task-action-${forceMerge.verb}`}
          disabled={busy !== null}
          onClick={() => fire(forceMerge)}
          title={forceMerge.description}
        >
          <TriangleAlertIcon aria-hidden="true" />
          {busy === forceMerge.verb ? `${forceMerge.label}…` : forceMerge.label}
        </Button>
      )}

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
