"use client";

import { useState, useEffect, useRef } from "react";
import { useQuery } from "@tanstack/react-query";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";
import { AnimatePresence, motion, useReducedMotion } from "framer-motion";

import { cn } from "@/lib/utils";
import {
  useAgentLive,
  useAgentStatus,
  useAgentTurnErrors,
  formatElapsed,
} from "@/lib/use-agent-live";
import { useDashStreamStatus } from "@/lib/sse";
import type { LiveToolCall, LiveTurnError } from "@/lib/use-agent-live";
import type { ConversationItem } from "@/lib/types";
import type { SystemPromptEnvelope } from "@/lib/system-prompt";
import { decodeSystemPromptEnvelope } from "@/lib/system-prompt";

const TOOL_EMOJI: Record<string, string> = {
  bash: "🖥",
  computer: "🖥",
  edit_file: "✏️",
  edit: "✏️",
  write_file: "✏️",
  write: "✏️",
  read_file: "📄",
  read: "📄",
  list_files: "📂",
  list: "📂",
  ls: "📂",
  glob: "📁",
  find: "📁",
  task: "📋",
  web_search: "🔍",
  websearch: "🔍",
  web_fetch: "🌐",
  webfetch: "🌐",
  grep: "🔎",
};

function toolEmoji(name: string): string {
  return TOOL_EMOJI[name.toLowerCase()] ?? "🔮";
}

const CHAT_EXQUOTE_RE =
  /(?:\u0002)?EXPQUOTE_START(?:\u0002)?([\s\S]*?)(?:\u0002)?EXPQUOTE_END(?:\u0002)?/g;

// Sanitize expandable-quote markers that may exist in legacy rows or come from
// non-pi sources: complete pairs become markdown blockquotes, stray tokens are
// dropped so no EXPQUOTE string ever reaches bubble text.
function sanitizeBubbleText(text: string): string {
  let out = text.replace(CHAT_EXQUOTE_RE, (_match, inner: string) => {
    const body = (inner ?? "").trim();
    if (!body) return "";
    return body
      .split("\n")
      .map((line) => `> ${line}`)
      .join("\n");
  });
  for (const marker of [
    "\u0002EXPQUOTE_START\u0002",
    "\u0002EXPQUOTE_END\u0002",
    "\u0002EXPQUOTE_START",
    "\u0002EXPQUOTE_END",
    "EXPQUOTE_START",
    "EXPQUOTE_END",
  ]) {
    out = out.split(marker).join("");
  }
  return out;
}

// Rewrite generic legacy tool headers to the same per-tool icon the live tool
// events use, so old and new rows render consistently.
function normalizeToolHeaders(text: string): string {
  return text.replace(
    /^(?:🖥|🔮)\s+\*\*([A-Za-z0-9_.-]+)\*\*/gm,
    (_match, name: string) => `${toolEmoji(name)} **${name}**`,
  );
}

type BubbleSegment = { kind: "text" | "thinking"; text: string };

// splitThinkingBlocks lifts Go-side FormatChatThinking blocks
// ("> 💭 **Thinking**" + quoted lines) into their own collapsible segment.
function splitThinkingBlocks(text: string): BubbleSegment[] {
  const lines = text.split("\n");
  const segments: BubbleSegment[] = [];
  let buffer: string[] = [];
  const flush = () => {
    const body = buffer.join("\n");
    if (body.trim()) segments.push({ kind: "text", text: body });
    buffer = [];
  };
  for (let i = 0; i < lines.length; i++) {
    if (lines[i].trim() === "> 💭 **Thinking**") {
      flush();
      const thought: string[] = [];
      i++;
      while (i < lines.length && lines[i].startsWith("> ")) {
        thought.push(lines[i].slice(2));
        i++;
      }
      i--;
      segments.push({ kind: "thinking", text: thought.join("\n") });
    } else {
      buffer.push(lines[i]);
    }
  }
  flush();
  if (segments.length === 0) return [{ kind: "text", text }];
  return segments;
}

function BubbleBody({ text }: { text: string }) {
  const cleaned = normalizeToolHeaders(sanitizeBubbleText(text));
  const segments = splitThinkingBlocks(cleaned);
  if (segments.length === 1 && segments[0].kind === "text") {
    return (
      <ReactMarkdown components={mdComponents} remarkPlugins={[remarkGfm]}>
        {segments[0].text}
      </ReactMarkdown>
    );
  }
  return (
    <div className="flex flex-col gap-1">
      {segments.map((seg, i) =>
        seg.kind === "thinking" ? (
          <details
            key={i}
            data-testid="conv-thinking"
            className="rounded border border-border/50 bg-muted/30 px-2 py-1 text-xs"
          >
            <summary className="flex min-h-11 cursor-pointer select-none items-center text-[11px] font-medium text-muted-foreground sm:min-h-0">
              💭 Thinking
            </summary>
            <pre className="mt-1 whitespace-pre-wrap break-words font-sans text-xs opacity-80">
              {seg.text}
            </pre>
          </details>
        ) : (
          <ReactMarkdown
            key={i}
            components={mdComponents}
            remarkPlugins={[remarkGfm]}
          >
            {seg.text}
          </ReactMarkdown>
        ),
      )}
    </div>
  );
}

// Props: agentId (DM/timeline view), conversationId (single thread), or
// channelId (web channel chat — same inbox/outbox rows filtered by channel).
// liveAgentId enables inline tool-call display via SSE — pass the agent's id
// when the view is scoped to one agent.
type Props =
  | { agentId: string; conversationId?: undefined; channelId?: undefined; liveAgentId?: string }
  | { conversationId: string; agentId?: undefined; channelId?: undefined; liveAgentId?: string }
  | { channelId: string; agentId?: undefined; conversationId?: undefined; liveAgentId?: string };

const mdComponents = {
  p: ({ children }: { children?: React.ReactNode }) => (
    <p className="mb-1 last:mb-0 leading-snug">{children}</p>
  ),
  strong: ({ children }: { children?: React.ReactNode }) => (
    <strong className="font-semibold">{children}</strong>
  ),
  em: ({ children }: { children?: React.ReactNode }) => (
    <em className="italic">{children}</em>
  ),
  code: ({ children }: { children?: React.ReactNode }) => (
    <code className="rounded px-1 py-0.5 font-mono text-xs">
      {children}
    </code>
  ),
  pre: ({ children }: { children?: React.ReactNode }) => (
    <pre className="my-1 overflow-x-auto rounded bg-foreground/8 border border-border/40 p-2 font-mono text-xs">
      {children}
    </pre>
  ),
  ul: ({ children }: { children?: React.ReactNode }) => (
    <ul className="my-1 ml-4 list-disc">{children}</ul>
  ),
  ol: ({ children }: { children?: React.ReactNode }) => (
    <ol className="my-1 ml-4 list-decimal">{children}</ol>
  ),
  li: ({ children }: { children?: React.ReactNode }) => (
    <li className="leading-snug">{children}</li>
  ),
  h1: ({ children }: { children?: React.ReactNode }) => (
    <h1 className="mb-1 text-base font-bold">{children}</h1>
  ),
  h2: ({ children }: { children?: React.ReactNode }) => (
    <h2 className="mb-1 text-sm font-bold">{children}</h2>
  ),
  h3: ({ children }: { children?: React.ReactNode }) => (
    <h3 className="mb-1 text-sm font-semibold">{children}</h3>
  ),
  table: ({ children }: { children?: React.ReactNode }) => (
    <div className="my-1 overflow-x-auto">
      <table className="min-w-full text-xs border-collapse">{children}</table>
    </div>
  ),
  thead: ({ children }: { children?: React.ReactNode }) => (
    <thead className="border-b border-current/20">{children}</thead>
  ),
  th: ({ children }: { children?: React.ReactNode }) => (
    <th className="px-2 py-1 text-left font-semibold">{children}</th>
  ),
  td: ({ children }: { children?: React.ReactNode }) => (
    <td className="px-2 py-1 border-t border-current/10">{children}</td>
  ),
  a: ({ href, children }: { href?: string; children?: React.ReactNode }) => (
    <a
      href={href}
      className="underline underline-offset-2 opacity-80 hover:opacity-100"
      target="_blank"
      rel="noopener noreferrer"
    >
      {children}
    </a>
  ),
  blockquote: ({ children }: { children?: React.ReactNode }) => (
    <blockquote className="my-1 border-l-2 border-current/40 pl-2 opacity-80">
      {children}
    </blockquote>
  ),
};

function SystemPromptDisclosure({
  envelope,
}: {
  envelope: SystemPromptEnvelope;
}) {
  const [showRaw, setShowRaw] = useState(false);
  return (
    <details
      data-testid="conv-system-prompt"
      className="w-full max-w-[85%] rounded-2xl border border-border/60 bg-muted/30 px-3 py-2 text-sm"
    >
      <summary className="flex min-h-11 cursor-pointer items-center gap-2 text-xs font-medium text-muted-foreground sm:min-h-0">
        <span>System prompt</span>
        <span className="rounded bg-muted/60 px-1.5 py-0.5 font-mono text-[10px] uppercase tracking-wide">
          {envelope.type}
        </span>
      </summary>
      <div className="mt-2 flex justify-end">
        <button
          type="button"
          data-testid="conv-system-prompt-raw-toggle"
          aria-pressed={showRaw}
          onClick={() => setShowRaw((v) => !v)}
          className="rounded border border-border/60 px-1.5 py-0.5 text-[10px] text-muted-foreground hover:text-foreground"
        >
          {showRaw ? "markdown" : "raw"}
        </button>
      </div>
      {showRaw ? (
        <pre
          data-testid="conv-system-prompt-raw"
          className="mt-1 overflow-x-auto whitespace-pre-wrap break-words rounded border border-border/40 bg-foreground/8 p-2 font-mono text-xs"
        >
          {envelope.raw}
        </pre>
      ) : (
        <div
          data-testid="conv-system-prompt-markdown"
          className="mt-1 text-foreground"
        >
          <ReactMarkdown components={mdComponents} remarkPlugins={[remarkGfm]}>
            {envelope.prompt}
          </ReactMarkdown>
        </div>
      )}
    </details>
  );
}

export function ConversationView(props: Props) {
  const agentId = "agentId" in props ? props.agentId : undefined;
  const conversationId =
    "conversationId" in props ? props.conversationId : undefined;
  const channelId = "channelId" in props ? props.channelId : undefined;
  const liveAgentId = props.liveAgentId ?? agentId;
  const streamStatus = useDashStreamStatus();

  const queryKey = channelId
    ? (["conversation", "channel", channelId] as const)
    : agentId
      ? (["conversation", "agent", agentId] as const)
      : (["conversation", conversationId] as const);
  const queryPath = channelId
    ? `/api/channels/${encodeURIComponent(channelId)}/timeline`
    : agentId
      ? `/api/agents/${encodeURIComponent(agentId)}/timeline`
      : `/api/conversations/${encodeURIComponent(conversationId!)}`;

  const q = useQuery<{ items: ConversationItem[] }, Error>({
    queryKey,
    queryFn: async () => {
      const res = await fetch(queryPath, { cache: "no-store" });
      if (!res.ok) throw new Error(`GET ${queryPath} ${res.status}`);
      return res.json() as Promise<{ items: ConversationItem[] }>;
    },
    // SSE invalidation is the primary update path. Only poll while the
    // stream is not open (initial connect or reconnect) so a 3 s read storm
    // cannot starve the composer's mutation budget.
    refetchInterval: streamStatus === "open" ? false : 15_000,
  });

  // Live tool events from SSE — appended inline below historical items.
  const liveEvents = useAgentLive(liveAgentId ?? "");
  // MAQ-517: dashboard-only turn-error bubbles (never in agent_outbox).
  const liveTurnErrors = useAgentTurnErrors(liveAgentId ?? "");
  // Terminal spinner status — shown as a "thinking" indicator between tool calls.
  const agentStatus = useAgentStatus(liveAgentId ?? "");

  const bottomRef = useRef<HTMLDivElement | null>(null);
  const stickToBottomRef = useRef(true);
  const reduceMotion = useReducedMotion();

  // Track whether the reader is at the bottom. New messages only follow the
  // stream when they were already there; scrolling up preserves position.
  useEffect(() => {
    const main = document.querySelector(
      '[data-testid="dash-main"]',
    ) as HTMLElement | null;
    if (!main) return;
    const onScroll = () => {
      const distance = main.scrollHeight - main.scrollTop - main.clientHeight;
      stickToBottomRef.current = distance < 120;
    };
    onScroll();
    main.addEventListener("scroll", onScroll, { passive: true });
    return () => main.removeEventListener("scroll", onScroll);
  }, []);

  useEffect(() => {
    if (!stickToBottomRef.current) return;
    // Defer one frame so framer-motion has committed the new element's height
    // before we measure scrollHeight. Target the outer scroll container directly
    // (dash-main) rather than relying on scrollIntoView, which can be confused
    // by absolutely-positioned children and layout shifts.
    const raf = requestAnimationFrame(() => {
      const main = document.querySelector(
        '[data-testid="dash-main"]',
      ) as HTMLElement | null;
      if (main) {
        main.scrollTo({
          top: main.scrollHeight,
          behavior: reduceMotion ? "auto" : "smooth",
        });
      }
    });
    return () => cancelAnimationFrame(raf);
  }, [q.data, liveEvents.length, liveTurnErrors.length, reduceMotion]);

  if (q.isLoading) {
    return (
      <p
        data-testid="conv-loading"
        className="py-6 text-center text-sm text-muted-foreground"
      >
        Loading conversation…
      </p>
    );
  }
  if (q.isError) {
    return (
      <p
        data-testid="conv-error"
        className="py-6 text-center text-sm text-destructive"
      >
        {q.error.message}
      </p>
    );
  }
  const items = q.data?.items ?? [];

  const isEmpty =
    items.length === 0 && liveEvents.length === 0 && liveTurnErrors.length === 0;
  if (isEmpty) {
    return (
      <p
        data-testid="conv-empty"
        className="py-6 text-center text-sm text-muted-foreground"
      >
        No messages in this conversation.
      </p>
    );
  }

  // Build a unified timeline: DB inbox/outbox items + live SSE tool events,
  // sorted chronologically so tool calls appear between the messages they
  // belong to rather than piling up at the bottom.
  type DbEntry    = { kind: "db";    item: ConversationItem; at: number };
  type ToolEntry  = { kind: "tool";  call: LiveToolCall;      at: number };
  type ErrorEntry = { kind: "error"; err: LiveTurnError;      at: number };
  type Entry = DbEntry | ToolEntry | ErrorEntry;

  const timeline: Entry[] = [
    ...items.map((item): DbEntry => ({
      kind: "db",
      item,
      at: new Date(item.at).getTime(),
    })),
    ...liveEvents.map((call): ToolEntry => ({
      kind: "tool",
      call,
      at: call.startedAt.getTime(),
    })),
    ...liveTurnErrors.map((err): ErrorEntry => ({
      kind: "error",
      err,
      at: err.at.getTime(),
    })),
  ].sort((a, b) => a.at - b.at);

  return (
    <div
      data-testid="conv-view"
      data-agent-id={agentId ?? ""}
      data-conversation-id={conversationId ?? ""}
      data-channel-id={channelId ?? ""}
      className="flex flex-col gap-2 py-3"
    >
      <AnimatePresence>
        {timeline.map((entry, index) => {
          if (entry.kind === "db") {
            const it = entry.item;
            const bubbleID = it.message_id ?? it.id;
            if (it.kind === "inbox") {
              const envelope = decodeSystemPromptEnvelope(it.excerpt);
              if (envelope) {
                // Session-opening prompt — collapsed disclosure, prose by
                // default, escaped wire envelope reachable behind "raw".
                return (
                  <motion.div
                    key={`db-inbox-${it.id}`}
                    data-testid={`conv-bubble-${it.id}`}
                    className="flex w-full justify-start"
                    initial={reduceMotion ? false : { opacity: 0, y: 6 }}
                    animate={reduceMotion ? undefined : { opacity: 1, y: 0 }}
                    exit={reduceMotion ? undefined : { opacity: 0 }}
                    transition={reduceMotion ? { duration: 0 } : { type: "spring", stiffness: 380, damping: 30, delay: Math.min(index * 0.04, 0.3) }}
                  >
                    <SystemPromptDisclosure envelope={envelope} />
                  </motion.div>
                );
              }
            }
            if (it.kind === "inbox" && (it.from_kind ?? "user") === "user") {
              // Operator message — compact, right-aligned, no bubble chrome.
              // The gateway collapses channel fan-out rows by message_id, so
              // one post is one bubble even when the channel has N agents.
              return (
                <motion.div
                  key={`db-inbox-${bubbleID}`}
                  data-testid="conv-user-message"
                  data-bubble-id={it.id}
                  className="flex w-full justify-end"
                  initial={reduceMotion ? false : { opacity: 0, y: 6 }}
                  animate={reduceMotion ? undefined : { opacity: 1, y: 0 }}
                  exit={reduceMotion ? undefined : { opacity: 0 }}
                  transition={reduceMotion ? { duration: 0 } : { type: "spring", stiffness: 380, damping: 30, delay: Math.min(index * 0.04, 0.3) }}
                >
                  <div className="max-w-[70%] rounded-2xl px-3 py-2 text-sm bg-muted/30 text-foreground border border-border/50 text-right">
                    <p className="leading-snug">
                      {sanitizeBubbleText(it.excerpt ?? "")}
                    </p>
                    <time className="mt-1 block text-[10px] text-muted-foreground">
                      {new Date(it.at).toLocaleTimeString()}
                    </time>
                  </div>
                </motion.div>
              );
            }
            // Agent/system messages (outbox replies and channel A2A inbox
            // rows) are left-aligned with the sender named explicitly.
            const sender = it.kind === "inbox"
              ? it.from_id || it.from_kind || "system"
              : it.agent_handle || it.agent_id;
            const badge = it.kind === "inbox"
              ? (it.from_kind ?? "system").toUpperCase()
              : "APP";
            return (
              <motion.div
                key={`db-${it.kind}-${bubbleID}`}
                data-testid={it.kind === "inbox" ? "conv-agent-message" : "conv-app-message"}
                data-bubble-id={it.id}
                className="flex w-full flex-col items-start justify-start"
                initial={reduceMotion ? false : { opacity: 0, y: 12, scale: 0.96 }}
                animate={reduceMotion ? undefined : { opacity: 1, y: 0, scale: 1 }}
                exit={reduceMotion ? undefined : { opacity: 0, scale: 0.95, y: -4 }}
                transition={reduceMotion ? { duration: 0 } : { type: "spring", stiffness: 380, damping: 30, delay: Math.min(index * 0.04, 0.3) }}
              >
                <div
                  data-testid={it.kind === "inbox" ? "inbox-attribution" : "app-attribution"}
                  className="mb-1 flex items-center gap-1.5 pl-1 text-[11px] text-muted-foreground"
                >
                  <span className="font-medium text-foreground">{sender}</span>
                  <span className="inline-flex h-4 items-center rounded-full border border-border px-1.5 text-[9px] font-semibold uppercase tracking-wide">
                    {badge}
                  </span>
                </div>
                <div className="max-w-[80%] rounded-2xl px-3 py-2 text-sm bg-muted/50 text-foreground border border-border/60">
                  <BubbleBody text={it.excerpt ?? "*empty*"} />
                  <time className="mt-1 block text-[10px] text-muted-foreground text-left">
                    {new Date(it.at).toLocaleTimeString()}
                  </time>
                </div>
              </motion.div>
            );
          }

          if (entry.kind === "error") {
            // MAQ-517 dashboard-only system bubble: a terminal error turn
            // end, emitted from the transcript tail and never persisted to
            // agent_outbox (watchdog liveness is untouched).
            return (
              <motion.div
                key={`turn-error-${entry.err.id}`}
                data-testid={`conv-turn-error-${entry.err.id}`}
                className="flex w-full justify-start"
                initial={reduceMotion ? false : { opacity: 0, y: 10, scale: 0.97 }}
                animate={reduceMotion ? undefined : { opacity: 1, y: 0, scale: 1 }}
                exit={reduceMotion ? undefined : { opacity: 0, scale: 0.95, y: -4 }}
                transition={reduceMotion ? { duration: 0 } : { type: "spring", stiffness: 380, damping: 30 }}
              >
                <div className="flex max-w-[80%] items-start gap-2 rounded-2xl border border-destructive/40 bg-destructive/10 px-3 py-2 text-sm text-foreground">
                  <span className="shrink-0 text-base leading-none">⚠️</span>
                  <div>
                    <p className="font-medium text-destructive">
                      Turn ended with error
                    </p>
                    <p className="mt-0.5 whitespace-pre-wrap break-words text-xs">
                      {entry.err.message}
                    </p>
                    <time className="mt-1 block text-[10px] text-muted-foreground">
                      {entry.err.at.toLocaleTimeString()}
                    </time>
                  </div>
                </div>
              </motion.div>
            );
          }

          // SSE tool event
          const call = entry.call;
          return (
            <motion.div
              key={`tool-${call.id}`}
              data-testid={`conv-tool-${call.id}`}
              className="flex w-full justify-start"
              initial={reduceMotion ? false : { opacity: 0, y: 10, scale: 0.97 }}
              animate={reduceMotion ? undefined : { opacity: 1, y: 0, scale: 1 }}
              exit={reduceMotion ? undefined : { opacity: 0, scale: 0.95, y: -4 }}
              transition={reduceMotion ? { duration: 0 } : { type: "spring", stiffness: 380, damping: 30 }}
            >
              <div
                className={cn(
                  "flex items-center gap-2 rounded-2xl px-3 py-2 text-sm font-mono",
                  call.status === "error"
                    ? "bg-destructive/10 text-foreground border border-destructive/30"
                    : call.status === "done"
                      ? "bg-muted/30 text-muted-foreground border border-border/40"
                      : "bg-muted/50 text-foreground border border-border/60",
                )}
              >
                <span className="text-base leading-none shrink-0">{toolEmoji(call.toolName)}</span>
                <span className="font-medium text-foreground">{call.toolName}</span>
                {call.toolInput && (
                  <span className="opacity-50 truncate max-w-[160px]">({call.toolInput})</span>
                )}
                <span className="shrink-0 ml-1 tabular-nums text-[11px] opacity-60">
                  {call.elapsedMs !== undefined ? formatElapsed(call.elapsedMs) : ""}
                </span>
                <motion.span
                  className="shrink-0"
                  initial={false}
                  animate={call.status !== "running" ? { scale: 1, opacity: 1 } : { scale: 0, opacity: 0 }}
                  transition={reduceMotion ? { duration: 0 } : { type: "spring", stiffness: 500, damping: 20 }}
                >
                  {call.status === "done" && (
                    <span className="text-status-success">✓</span>
                  )}
                  {call.status === "error" && (
                    <span className="text-destructive">✗</span>
                  )}
                </motion.span>
                {call.status === "running" && (
                  <motion.span
                    className="shrink-0 text-muted-foreground"
                    animate={reduceMotion ? { opacity: 1 } : { opacity: [1, 0.3, 1] }}
                    transition={reduceMotion ? { duration: 0 } : { duration: 1.2, repeat: Infinity, ease: "easeInOut" }}
                  >
                    ···
                  </motion.span>
                )}
              </div>
            </motion.div>
          );
        })}
      </AnimatePresence>

      {/* Agent status spinner — always at the bottom, shows current thinking state */}
      <AnimatePresence>
        {agentStatus && (
          <motion.div
            key="agent-status"
            className="flex w-full justify-start"
            initial={reduceMotion ? false : { opacity: 0, y: 8 }}
            animate={reduceMotion ? undefined : { opacity: 1, y: 0 }}
            exit={reduceMotion ? undefined : { opacity: 0, y: -4 }}
            transition={reduceMotion ? { duration: 0 } : { type: "spring", stiffness: 380, damping: 30 }}
          >
            <div className="flex items-center gap-2 rounded-2xl px-3 py-2 text-sm font-mono bg-muted/50 text-muted-foreground border border-border/60">
              <motion.span
                animate={reduceMotion ? { opacity: 1 } : { opacity: [1, 0.3, 1] }}
                transition={reduceMotion ? { duration: 0 } : { duration: 1.2, repeat: Infinity, ease: "easeInOut" }}
              >
                ✻
              </motion.span>
              <span>{agentStatus}</span>
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      <div ref={bottomRef} />
    </div>
  );
}
