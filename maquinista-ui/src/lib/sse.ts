"use client";

import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";

// SSE event shapes. The server emits one event per pg NOTIFY
// channel; payload contains {payload: <notify payload string>}
// plus any augmentation the server added.
type SSEEvent = {
  type:
    | "ready"
    | "agent_inbox_new"
    | "agent_outbox_new"
    | "channel_delivery_new"
    | "agent_stop"
    | "tool_event"
    | "agent_status"
    | "task_events"
    | "scheduled_jobs_change"
    | "webhook_handlers_change"
    | "dash.health_tick"
    | "error";
  data: unknown;
};

// AgentStatusPayload is the parsed JSON from an "agent_status" pg_notify payload.
// text is the current spinner status (e.g. "Running Bash(...)"); empty string means idle.
export type AgentStatusPayload = {
  agent_id: string;
  text: string;
};

// ToolEventPayload is the parsed JSON from a "tool_event" pg_notify payload.
export type ToolEventPayload = {
  agent_id: string;
  type: "tool_use" | "tool_result" | "turn_error";
  tool_name?: string;
  tool_use_id?: string;
  tool_input?: string;  // present on tool_use; also on tool_result for paired events
  text?: string;        // present on tool_result (truncated result content)
  /** MAQ-517 dashboard-only terminal-error bubble fields. */
  entry_id?: string;
  message?: string;
  is_error?: boolean;
};

export type SSEStatus = "connecting" | "open" | "closed";

// Shared connection state lets polling views observe the single EventSource
// opened by their shell without opening another /api/stream connection.
let sharedStreamStatus: SSEStatus = "connecting";
const streamStatusSubscribers = new Set<(status: SSEStatus) => void>();

function publishStreamStatus(status: SSEStatus) {
  sharedStreamStatus = status;
  for (const notify of streamStatusSubscribers) notify(status);
}

export function useDashStreamStatus(): SSEStatus {
  const [status, setStatus] = useState<SSEStatus>(sharedStreamStatus);
  useEffect(() => {
    setStatus(sharedStreamStatus);
    streamStatusSubscribers.add(setStatus);
    return () => {
      streamStatusSubscribers.delete(setStatus);
    };
  }, []);
  return status;
}

// useDashStream opens a single EventSource to /api/stream and
// invalidates the relevant TanStack Query caches on each event.
// Exports connection status for a "live" indicator in the UI.
export function useDashStream() {
  const queryClient = useQueryClient();
  const [status, setStatus] = useState<SSEStatus>("connecting");
  const retryRef = useRef(0);

  useEffect(() => {
    // Disable in SSR; the hook is client-only but guard anyway.
    if (typeof window === "undefined") return;

    const updateStatus = (next: SSEStatus) => {
      setStatus(next);
      publishStreamStatus(next);
    };

    let cancelled = false;
    let source: EventSource | null = null;

    const connect = () => {
      if (cancelled) return;
      source = new EventSource("/api/stream");
      updateStatus("connecting");

      source.addEventListener("open", () => {
        updateStatus("open");
        retryRef.current = 0;
      });

      const bump = (type: SSEEvent["type"]) => (ev: MessageEvent) => {
        const payload = (() => {
          try {
            return JSON.parse(ev.data);
          } catch {
            return ev.data;
          }
        })();

        switch (type) {
          case "agent_inbox_new":
            queryClient.invalidateQueries({ queryKey: ["agents"] });
            queryClient.invalidateQueries({ queryKey: ["fleet"] });
            queryClient.invalidateQueries({ queryKey: ["inbox"] });
            queryClient.invalidateQueries({ queryKey: ["conversation"] });
            queryClient.invalidateQueries({ queryKey: ["channels"] });
            queryClient.invalidateQueries({ queryKey: ["channel"] });
            break;
          case "agent_outbox_new":
            queryClient.invalidateQueries({ queryKey: ["agents"] });
            queryClient.invalidateQueries({ queryKey: ["fleet"] });
            queryClient.invalidateQueries({ queryKey: ["outbox"] });
            queryClient.invalidateQueries({ queryKey: ["conversation"] });
            queryClient.invalidateQueries({ queryKey: ["channels"] });
            queryClient.invalidateQueries({ queryKey: ["channel"] });
            break;
          case "channel_delivery_new":
            queryClient.invalidateQueries({ queryKey: ["outbox"] });
            break;
          case "agent_stop":
            queryClient.invalidateQueries({ queryKey: ["agents"] });
            queryClient.invalidateQueries({ queryKey: ["fleet"] });
            break;
          case "task_events":
            queryClient.invalidateQueries({ queryKey: ["fleet"] });
            break;
          case "scheduled_jobs_change":
          case "webhook_handlers_change":
            queryClient.invalidateQueries({ queryKey: ["jobs"] });
            break;
          case "dash.health_tick":
            queryClient.invalidateQueries({ queryKey: ["health"] });
            break;
        }
        // No-op for payload for now; kept for future targeted cache
        // writes (e.g. update a single row in-place).
        void payload;
      };

      source.addEventListener(
        "ready",
        () => {
          updateStatus("open");
          retryRef.current = 0;
        },
      );
      source.addEventListener("agent_inbox_new", bump("agent_inbox_new"));
      source.addEventListener("agent_outbox_new", bump("agent_outbox_new"));
      source.addEventListener(
        "channel_delivery_new",
        bump("channel_delivery_new"),
      );
      source.addEventListener("agent_stop", bump("agent_stop"));
      source.addEventListener("task_events", bump("task_events"));
      source.addEventListener("scheduled_jobs_change", bump("scheduled_jobs_change"));
      source.addEventListener("webhook_handlers_change", bump("webhook_handlers_change"));
      source.addEventListener("dash.health_tick", bump("dash.health_tick"));

      // tool_event: re-dispatch as a DOM CustomEvent so per-agent hooks can
      // subscribe without opening a second SSE connection. Also invalidate
      // the conversation query so new text messages appear without waiting
      // for agent_outbox_new (both events arrive in the same monitor poll).
      source.addEventListener("tool_event", (ev: MessageEvent) => {
        try {
          const frame = JSON.parse(ev.data) as { payload: string };
          const detail = JSON.parse(frame.payload) as ToolEventPayload;
          window.dispatchEvent(
            new CustomEvent("maq:tool_event", { detail }),
          );
          queryClient.invalidateQueries({ queryKey: ["conversation"] });
        } catch {
          /* malformed payload — ignore */
        }
      });

      // agent_status: re-dispatch as a DOM CustomEvent so per-agent components
      // can subscribe. No cache invalidation needed — this is ephemeral display only.
      source.addEventListener("agent_status", (ev: MessageEvent) => {
        try {
          const frame = JSON.parse(ev.data) as { payload: string };
          const detail = JSON.parse(frame.payload) as AgentStatusPayload;
          console.debug("[sse] agent_status", detail);
          window.dispatchEvent(
            new CustomEvent("maq:agent_status", { detail }),
          );
        } catch (err) {
          console.warn("[sse] agent_status parse error", err, ev.data);
        }
      });

      source.addEventListener("error", () => {
        updateStatus("closed");
        source?.close();
        if (cancelled) return;
        const delay = Math.min(30_000, 500 * 2 ** retryRef.current);
        retryRef.current += 1;
        setTimeout(connect, delay);
      });
    };

    connect();

    return () => {
      cancelled = true;
      source?.close();
    };
  }, [queryClient]);

  return status;
}
