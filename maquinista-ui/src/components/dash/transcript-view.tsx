"use client";

import { useEffect, useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";

import { cn } from "@/lib/utils";
import { parseTranscript } from "@/lib/transcript";
import type { TranscriptMeta, TranscriptTurn } from "@/lib/transcript";

function roleLabel(turn: TranscriptTurn): string {
  switch (turn.kind) {
    case "user":
      return "User / prompt";
    case "assistant":
      return "Assistant";
    case "thinking":
      return "Thinking";
    case "tool":
      return `Tool · ${turn.name ?? "call"}`;
    case "result":
      return `Result${turn.name ? ` · ${turn.name}` : ""}`;
    case "meta":
      return "Meta";
  }
}

function Turn({ turn }: { turn: TranscriptTurn }) {
  const isTool = turn.kind === "tool" || turn.kind === "result";
  return (
    <li
      data-testid="transcript-turn"
      className={cn(
        "rounded-lg border p-3 text-sm",
        turn.kind === "user" && "border-primary/30 bg-primary/5",
        turn.kind === "assistant" && "border-border/60 bg-card",
        turn.kind === "thinking" && "border-border/60 bg-muted/30",
        isTool && "border-border/40 bg-muted/30",
        turn.kind === "meta" && "border-border/40 bg-transparent",
      )}
    >
      <div className="mb-1 flex items-center gap-2 text-[11px] uppercase tracking-wide text-muted-foreground">
        <span>{roleLabel(turn)}</span>
        {turn.at && (
          <time className="ml-auto normal-case tracking-normal">
            {new Date(turn.at).toLocaleTimeString()}
          </time>
        )}
      </div>
      {turn.kind === "thinking" ? (
        <details>
          <summary className="cursor-pointer text-xs text-muted-foreground">
            Show reasoning
          </summary>
          <pre className="mt-1 overflow-x-auto whitespace-pre-wrap break-words font-mono text-xs">
            {turn.text}
          </pre>
        </details>
      ) : (
        <pre
          className={cn(
            "overflow-x-auto whitespace-pre-wrap break-words",
            isTool ? "font-mono text-xs" : "font-sans",
          )}
        >
          {turn.text}
        </pre>
      )}
    </li>
  );
}

const TRANSCRIPT_PAGE_SIZE = 20;

type TranscriptList = {
  transcripts: TranscriptMeta[];
  limit: number;
  offset: number;
  has_more: boolean;
};

export function TranscriptView({ agentId }: { agentId: string }) {
  const [selected, setSelected] = useState<string | null>(null);
  const [page, setPage] = useState(0);

  useEffect(() => {
    setPage(0);
  }, [agentId]);

  const list = useQuery<TranscriptList, Error>({
    queryKey: ["transcripts", agentId, page],
    queryFn: async () => {
      const offset = page * TRANSCRIPT_PAGE_SIZE;
      const res = await fetch(
        `/api/agents/${encodeURIComponent(agentId)}/transcripts?limit=${TRANSCRIPT_PAGE_SIZE}&offset=${offset}`,
        { cache: "no-store" },
      );
      if (!res.ok) throw new Error(`GET transcripts ${res.status}`);
      return res.json() as Promise<TranscriptList>;
    },
    refetchInterval: 10_000,
  });

  const rows = useMemo(() => list.data?.transcripts ?? [], [list.data]);
  useEffect(() => {
    if (rows.length === 0) {
      setSelected(null);
      return;
    }
    if (!selected || !rows.some((r) => r.id === selected)) {
      setSelected(rows[0].id);
    }
  }, [rows, selected]);

  const detail = useQuery<{ transcript: TranscriptMeta; content: string }, Error>({
    queryKey: ["transcript", agentId, selected],
    enabled: !!selected,
    queryFn: async () => {
      const res = await fetch(
        `/api/agents/${encodeURIComponent(agentId)}/transcripts/${encodeURIComponent(selected!)}`,
        { cache: "no-store" },
      );
      if (!res.ok) throw new Error(`GET transcript ${res.status}`);
      return res.json() as Promise<{ transcript: TranscriptMeta; content: string }>;
    },
  });

  if (list.isLoading) {
    return (
      <p data-testid="transcript-loading" className="py-6 text-center text-sm text-muted-foreground">
        Loading transcripts…
      </p>
    );
  }
  if (list.isError) {
    return (
      <p data-testid="transcript-error" className="py-6 text-center text-sm text-destructive">
        {list.error.message}
      </p>
    );
  }
  if (rows.length === 0) {
    return (
      <p data-testid="transcript-empty" className="py-6 text-center text-sm text-muted-foreground">
        No persisted transcripts yet. Capture only runs at leg end / stop /
        freeze / archive, and only while MAQUINISTA_TRANSCRIPT_PERSIST is on.
      </p>
    );
  }

  const turns = detail.data ? parseTranscript(detail.data.content) : [];

  return (
    <div data-testid="transcript-view" className="flex flex-col gap-3 py-2">
      <div className="flex flex-wrap items-center gap-2">
        {rows.map((row) => (
          <button
            key={row.id}
            type="button"
            data-testid={`transcript-row-${row.id}`}
            aria-pressed={selected === row.id}
            onClick={() => setSelected(row.id)}
            className={cn(
              "min-h-11 rounded-full border px-3 py-2 text-xs",
              selected === row.id
                ? "border-foreground/40 bg-foreground/10"
                : "border-border/60 text-muted-foreground hover:text-foreground",
            )}
          >
            {new Date(row.captured_at).toLocaleString()} · {row.capture_reason} ·{" "}
            {(row.byte_size / 1024).toFixed(1)} KiB
          </button>
        ))}
      </div>
      {(page > 0 || list.data?.has_more) && (
        <div className="flex items-center justify-between gap-2">
          <button
            type="button"
            data-testid="transcript-newer"
            disabled={page === 0}
            onClick={() => setPage((p) => Math.max(0, p - 1))}
            className="min-h-11 rounded-full border border-border/60 px-4 text-xs text-muted-foreground disabled:opacity-40"
          >
            Newer versions
          </button>
          <span className="text-[11px] text-muted-foreground">
            Page {page + 1} · {rows.length} of latest {TRANSCRIPT_PAGE_SIZE} per page
          </span>
          <button
            type="button"
            data-testid="transcript-older"
            disabled={!list.data?.has_more}
            onClick={() => setPage((p) => p + 1)}
            className="min-h-11 rounded-full border border-border/60 px-4 text-xs text-muted-foreground disabled:opacity-40"
          >
            Older versions
          </button>
        </div>
      )}

      {detail.isLoading && (
        <p className="py-4 text-center text-sm text-muted-foreground">Loading transcript…</p>
      )}
      {detail.isError && (
        <p className="py-4 text-center text-sm text-destructive">{detail.error.message}</p>
      )}
      {detail.data && (
        <>
          <dl
            data-testid="transcript-meta"
            className="grid grid-cols-2 gap-x-3 gap-y-1 rounded border border-border/40 p-2 text-[11px] text-muted-foreground sm:grid-cols-4"
          >
            <div><dt className="inline">Runner: </dt><dd className="inline text-foreground">{detail.data.transcript.runner || "?"}</dd></div>
            <div><dt className="inline">Round: </dt><dd className="inline text-foreground">{detail.data.transcript.round ?? "—"}</dd></div>
            <div><dt className="inline">Bytes: </dt><dd className="inline text-foreground">{detail.data.transcript.byte_size}</dd></div>
            <div><dt className="inline">Reason: </dt><dd className="inline text-foreground">{detail.data.transcript.capture_reason}</dd></div>
          </dl>
          <p className="break-all font-mono text-[10px] text-muted-foreground">
            {detail.data.transcript.path}
          </p>
          {turns.length === 0 ? (
            <p data-testid="transcript-no-turns" className="py-4 text-center text-sm text-muted-foreground">
              This session file has no displayable conversation turns.
            </p>
          ) : (
            <ol data-testid="transcript-turns" className="flex flex-col gap-2">
              {turns.map((turn) => (
                <Turn key={turn.id} turn={turn} />
              ))}
            </ol>
          )}
        </>
      )}
    </div>
  );
}
