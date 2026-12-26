// Task view — the dashboard home of the same operator quick actions the
// origin-thread Telegram card carries (MAQ-445). Reads through the router;
// this slice holds no database credential.

import Link from "next/link";
import { notFound } from "next/navigation";

import { Badge } from "@/components/ui/badge";
import { Card } from "@/components/ui/card";
import { TaskActions } from "@/components/dash/task-actions";
import { serverFetch } from "@/lib/server-api";
import type { TaskAction, TaskDecision, TaskView } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function TaskDetailPage(props: {
  params: Promise<{ id: string }>;
}) {
  const { id } = await props.params;
  let notFoundFlag = false;
  let error: string | null = null;
  let task: TaskView | null = null;
  let actions: TaskAction[] = [];
  let decisions: TaskDecision[] = [];

  try {
    const res = await serverFetch(`/api/tasks/${encodeURIComponent(id)}`);
    if (res.status === 404) {
      notFoundFlag = true;
    } else if (!res.ok) {
      const body = await res.text().catch(() => "");
      throw new Error(
        `GET /api/tasks/${id} ${res.status}${body ? `: ${body.slice(0, 200)}` : ""}`,
      );
    } else {
      const body = (await res.json()) as {
        task?: TaskView;
        actions?: TaskAction[];
        decisions?: TaskDecision[];
      };
      task = body.task ?? null;
      actions = body.actions ?? [];
      decisions = body.decisions ?? [];
      if (!task) notFoundFlag = true;
    }
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  if (notFoundFlag) notFound();

  return (
    <section
      data-testid="task-detail-page"
      data-task-id={id}
      className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-4xl"
    >
      {error && (
        <p
          data-testid="task-detail-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {error}
        </p>
      )}

      {task && (
        <div className="flex flex-col gap-3">
          <header className="flex flex-wrap items-center gap-2">
            <h2 data-testid="task-detail-title" className="text-title font-semibold sm:text-display">
              {task.title || task.id}
            </h2>
            <Badge variant="secondary" className="font-mono">
              {task.status}
            </Badge>
            {task.snoozed_until && (
              <Badge variant="outline">snoozed until {task.snoozed_until}</Badge>
            )}
          </header>

          <p className="text-xs text-muted-foreground">
            task <span className="font-mono">{task.id}</span>
            {task.ticket_url && (
              <>
                {" · "}
                <Link href={task.ticket_url} target="_blank" rel="noreferrer">
                  ticket
                </Link>
              </>
            )}
            {task.pr_url && (
              <>
                {" · "}
                <Link href={task.pr_url} target="_blank" rel="noreferrer">
                  PR
                </Link>
              </>
            )}
          </p>

          <TaskActions
            taskId={task.id}
            actions={actions}
            status={task.status}
            statusSince={task.status_since}
          />

          {task.body && (
            <Card className="whitespace-pre-wrap p-3 text-sm">{task.body}</Card>
          )}

          <section data-testid="task-decisions" className="flex flex-col gap-1">
            <h3 className="text-sm font-semibold">Decision log</h3>
            {decisions.length === 0 ? (
              <p className="text-xs text-muted-foreground">
                no operator decisions yet
              </p>
            ) : (
              <ul className="flex flex-col gap-1 text-xs text-muted-foreground">
                {decisions.map((d) => (
                  <li key={d.id} data-testid={`task-decision-${d.id}`}>
                    <span className="font-mono">{d.verb}</span> · {d.actor} ·{" "}
                    {d.result}
                    {d.detail ? ` — ${d.detail}` : ""}
                  </li>
                ))}
              </ul>
            )}
          </section>
        </div>
      )}
    </section>
  );
}
