"use client";

import Link from "next/link";
import { useState } from "react";

import { BackendBadge } from "@/components/dash/backend-badge";
import { Badge } from "@/components/ui/badge";
import { Card } from "@/components/ui/card";
import { cn } from "@/lib/utils";
import type { AgentListItem } from "@/lib/types";

// ADR-0029 D4: the card speaks five honest work states. The daemon writes a
// wider agents.status vocabulary; this maps it (plus the sidecar liveness
// signals last_seen/tmux_window/stop_requested) to the operator-facing set.
export type AgentState =
  | "running"
  | "idle"
  | "stopped"
  | "failed"
  | "frozen";

export type DotColor = "green" | "amber" | "gray" | "red" | "slate";

// A live pane is "idle" once it has been quiet for this long. This is the
// card's presentation window, not the watchdog's retirement threshold.
export const AGENT_IDLE_AFTER_MS = 10 * 60 * 1000;

type StateMeta = {
  state: AgentState;
  label: string;
  dot: DotColor;
  dotClass: string;
  textClass: string;
  description: string;
};

export const AGENT_STATE_META: StateMeta[] = [
  {
    state: "running",
    label: "Running",
    dot: "green",
    dotClass: "bg-emerald-500",
    textClass: "text-emerald-700 dark:text-emerald-400",
    description: "live pane with recent activity",
  },
  {
    state: "idle",
    label: "Idle",
    dot: "amber",
    dotClass: "bg-amber-500",
    textClass: "text-amber-700 dark:text-amber-400",
    description: "live pane, quiet for at least 10 minutes",
  },
  {
    state: "stopped",
    label: "Stopped",
    dot: "gray",
    dotClass: "bg-zinc-500",
    textClass: "text-muted-foreground",
    description: "clean exit",
  },
  {
    state: "failed",
    label: "Failed",
    dot: "red",
    dotClass: "bg-red-500",
    textClass: "text-red-700 dark:text-red-400",
    description: "error exit, kill, or a vanished pane",
  },
  {
    state: "frozen",
    label: "Frozen",
    dot: "slate",
    dotClass: "bg-slate-500",
    textClass: "text-slate-700 dark:text-slate-300",
    description: "watchdog retirement after going silent",
  },
];

const STATE_BY_KEY = Object.fromEntries(
  AGENT_STATE_META.map((m) => [m.state, m]),
) as Record<AgentState, StateMeta>;

function hasLivePane(a: AgentListItem): boolean {
  return Boolean(a.tmux_window && a.tmux_window !== "");
}

// agentStatusState is the single mapping used by both the dot and the label.
// Terminal states win over liveness signals so a retired row never reads as
// live just because it still carries an old timestamp.
export function agentStatusState(
  a: AgentListItem,
  now = Date.now(),
): AgentState {
  if (a.status === "frozen") return "frozen";
  const failedTerminal =
    a.status === "failed" || a.status === "dead" || a.status === "crashed";
  // The watchdog retires a leg with agents.status='dead', not 'frozen'. Its
  // task_context observation (exposed as freeze_cause/watchdog_retired) is
  // the only signal that separates that retirement from a crash or kill.
  if (
    failedTerminal &&
    (a.watchdog_retired ||
      (a.freeze_cause != null && a.freeze_cause !== ""))
  ) {
    return "frozen";
  }
  if (failedTerminal) return "failed";
  if (a.status === "archived" || a.status === "stopped") return "stopped";

  // An active row with a kill/stop request did not exit cleanly.
  if (a.stop_requested) return "failed";

  // A live status without a pane binding is a dead leg, not a running one.
  // Spawn/provision rows are the exception: they have not drawn a pane yet.
  const spawning = a.status === "spawning" || a.status === "provisioning";
  if (!hasLivePane(a) && !spawning) return "failed";

  // The daemon's own idle status means the pane is alive but quiet.
  if (a.status === "idle") return "idle";

  if (!a.last_seen) return "running";
  const ageMs = now - new Date(a.last_seen).getTime();
  if (Number.isFinite(ageMs) && ageMs >= AGENT_IDLE_AFTER_MS) return "idle";
  return "running";
}

// agentStatusDot keeps the historical export (and data-dot contract) while
// deriving the color from the five-state taxonomy.
export function agentStatusDot(a: AgentListItem, now = Date.now()): DotColor {
  return STATE_BY_KEY[agentStatusState(a, now)].dot;
}

// --- readable pipeline identity (ADR-0029 D3) ------------------------------

export type AgentHandleParts = {
  role: string;
  task: string;
  round: number | null;
};

const PIPELINE_ROLES = [
  "implementer",
  "implementor",
  "reviewer",
  "fixer",
  "merger",
  "healer",
] as const;

const UUID_RE =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const MAQ_RE = /^maq[-_]?0*(\d+)$/i;

// parseAgentHandle recognises the minted pipeline shape
// <role>-<task>[-r<N>] (including the past-the-ladder -r<N>-<tag> suffix).
// A round-less handle only counts when its task segment is recognisably a
// task id, so an ordinary human handle like reviewer-old-handle is untouched.
export function parseAgentHandle(handle: string | null): AgentHandleParts | null {
  if (!handle) return null;
  const match = /^([a-z]+)-(.+?)(?:-r(\d+)(?:-[0-9a-f]{4})?)?$/i.exec(handle);
  if (!match) return null;
  const role = match[1].toLowerCase();
  if (!(PIPELINE_ROLES as readonly string[]).includes(role)) return null;

  const task = match[2];
  const round = match[3] ? Number(match[3]) : null;
  if (round === null && !UUID_RE.test(task) && !MAQ_RE.test(task)) {
    return null;
  }
  return { role, task, round };
}

function roleLabel(role: string): string {
  const normalized = role === "implementor" ? "implementer" : role;
  return normalized.charAt(0).toUpperCase() + normalized.slice(1);
}

function shortTask(task: string): string {
  const maq = MAQ_RE.exec(task);
  if (maq) return `MAQ-${maq[1]}`;
  const compact = task.replace(/-/g, "");
  if (/^[0-9a-f]{8,}$/i.test(compact)) return compact.slice(0, 8);
  return task;
}

export function readableAgentIdentity(agent: AgentListItem): {
  title: string;
  parts: AgentHandleParts | null;
  chip: string | null;
} {
  const givenHandle = agent.handle?.trim() ? agent.handle : agent.id;
  const parts = parseAgentHandle(givenHandle);
  if (!parts) {
    return { title: givenHandle, parts: null, chip: null };
  }

  const task =
    (agent.task_ref && agent.task_ref.trim()) || shortTask(parts.task);
  const round =
    agent.spawned_round != null
      ? agent.spawned_round
      : parts.round;
  const title = [
    roleLabel(parts.role),
    task,
    round != null ? `r${round}` : null,
  ]
    .filter(Boolean)
    .join(" · ");
  return { title, parts, chip: shortTask(parts.task) };
}

// --- status legend ----------------------------------------------------------

export function AgentStatusLegend() {
  return (
    <div
      data-testid="agent-status-legend"
      aria-label="Agent status legend"
      className="sticky top-0 z-10 mb-2 flex items-center gap-2 overflow-x-auto rounded-lg border border-border/60 bg-background/95 px-2 py-1 text-[10px] text-muted-foreground [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
    >
      {AGENT_STATE_META.map((meta) => (
        <span
          key={meta.state}
          data-testid={`agent-legend-${meta.state}`}
          className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap"
          title={meta.description}
        >
          <span
            aria-hidden
            className={cn("h-2 w-2 rounded-full", meta.dotClass)}
          />
          {meta.label}
        </span>
      ))}
    </div>
  );
}

// --- card -------------------------------------------------------------------

function relativeTime(iso: string | null, now = Date.now()): string {
  if (!iso) return "never";
  const diff = (now - new Date(iso).getTime()) / 1000;
  if (diff < 5) return "just now";
  if (diff < 60) return `${Math.floor(diff)}s ago`;
  if (diff < 3600) return `${Math.floor(diff / 60)}m ago`;
  if (diff < 86400) return `${Math.floor(diff / 3600)}h ago`;
  return `${Math.floor(diff / 86400)}d ago`;
}

function warningExplanation(a: AgentListItem, state: AgentState): string {
  if (state === "frozen") {
    if (a.freeze_cause === "first_token_stall") {
      return "The watchdog retired this session after it never produced a first token.";
    }
    if (a.freeze_cause === "silent_success") {
      return "The watchdog retired this session after its turn ended without a completion verb.";
    }
    return "The watchdog retired this session after it went silent.";
  }
  if (a.stop_requested) {
    return "A stop/kill was requested; this session did not exit cleanly.";
  }
  return "This session exited with an error, or its terminal pane disappeared.";
}

export function AgentCard({ agent }: { agent: AgentListItem }) {
  const state = agentStatusState(agent);
  const meta = STATE_BY_KEY[state];
  const identity = readableAgentIdentity(agent);
  const warning = state === "failed" || state === "frozen";
  const [showWarning, setShowWarning] = useState(false);
  const [copied, setCopied] = useState(false);

  async function copyId() {
    try {
      await navigator.clipboard?.writeText(agent.id);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      // Clipboard can be unavailable (permissions/insecure context); the
      // chip still exposes the full id through its accessible label.
    }
  }

  return (
    <Card
      data-testid={`agent-card-${agent.id}`}
      data-status={agent.status}
      data-agent-state={state}
      data-dot={meta.dot}
      className="relative flex flex-col gap-2 p-3 transition-colors hover:bg-accent/40 focus-within:ring-2 focus-within:ring-ring sm:gap-2 sm:p-4"
    >
      {/* One stretched link keeps the whole card tappable without nesting the
          copy/warning buttons inside an anchor. */}
      <Link
        href={`/agents/${encodeURIComponent(agent.id)}`}
        aria-label={`Open ${identity.title}`}
        className="absolute inset-0 z-0 rounded-xl focus-visible:outline-none"
      />

      <div className="flex min-w-0 items-center gap-1">
        <span
          aria-hidden
          data-testid="agent-status-dot"
          data-state={state}
          className={cn(
            "inline-block h-2.5 w-2.5 shrink-0 rounded-full",
            meta.dotClass,
          )}
        />
        <span
          data-testid="agent-status"
          data-state={state}
          className={cn("shrink-0 text-[11px] font-medium", meta.textClass)}
        >
          {meta.label}
        </span>
        <span
          data-testid="agent-card-title"
          data-agent-id={agent.id}
          className="min-w-0 flex-1 truncate text-body font-medium"
        >
          {identity.title}
        </span>
        {identity.chip && (
          <button
            type="button"
            data-testid="agent-id-chip"
            data-compact-hit="true"
            aria-label={`Copy full id ${agent.id}`}
            onClick={(event) => {
              event.preventDefault();
              event.stopPropagation();
              void copyId();
            }}
            className="relative z-10 shrink-0 rounded border border-border/70 bg-muted/50 px-1 py-1 font-mono text-[10px] leading-none text-muted-foreground transition-colors before:absolute before:-inset-3 before:content-[''] hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            {copied ? "copied" : identity.chip}
          </button>
        )}
        {warning && (
          <button
            type="button"
            data-testid="agent-warning"
            data-warning-state={state}
            data-compact-hit="true"
            aria-label={`Why is this ${meta.label.toLowerCase()}?`}
            aria-expanded={showWarning}
            onClick={(event) => {
              event.preventDefault();
              event.stopPropagation();
              setShowWarning((open) => !open);
            }}
            className={cn(
              "relative z-10 inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-full border text-[10px] font-bold transition-colors before:absolute before:-inset-3 before:content-[''] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
              state === "frozen"
                ? "border-slate-500/60 bg-slate-500/10 text-slate-700 dark:text-slate-300"
                : "border-red-500/60 bg-red-500/10 text-red-700 dark:text-red-400",
            )}
          >
            !
          </button>
        )}
        <span className="ml-auto shrink-0 font-mono text-[11px] text-muted-foreground">
          #{agent.role}
        </span>
        {agent.unread_inbox_count > 0 && (
          <Badge
            data-testid="agent-unread-badge"
            variant="default"
            className="h-4 shrink-0 px-2 font-mono text-[10px] leading-none"
          >
            {agent.unread_inbox_count}
          </Badge>
        )}
      </div>

      {warning && showWarning && (
        <p
          data-testid="agent-warning-explanation"
          role="status"
          className={cn(
            "rounded-md border px-2 py-1 text-xs",
            state === "frozen"
              ? "border-slate-500/40 bg-slate-500/10 text-slate-700 dark:text-slate-300"
              : "border-red-500/40 bg-red-500/10 text-red-700 dark:text-red-400",
          )}
        >
          {warningExplanation(agent, state)}
        </p>
      )}

      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-[11px] text-muted-foreground">
        <BackendBadge runner={agent.runner} vm={agent.vm} />
        {agent.runner !== "vm" && (agent.runner || agent.model) && (
          <span className="min-w-0 truncate font-mono">
            {agent.runner}
            {agent.model ? ` · ${agent.model}` : ""}
          </span>
        )}
        <span className="whitespace-nowrap">
          last seen {relativeTime(agent.last_seen)}
        </span>
        {agent.persona && (
          <span className="whitespace-nowrap font-mono">
            #{agent.persona}
          </span>
        )}
      </div>

      {agent.last_outbox_excerpt && (
        <p
          data-testid="agent-last-outbox"
          className="line-clamp-2 text-body text-foreground/80"
        >
          “{agent.last_outbox_excerpt}”
        </p>
      )}
    </Card>
  );
}
