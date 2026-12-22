// System prompt envelopes — ADR-0029 D5 / OS-6.
//
// A session-opening prompt is enqueued as a structured inbox payload:
//
//   {"type":"task","task_id":"…","prompt":"…"}
//
// The gateway's excerpt helper only unwraps `text`/`body`/`message`/
// `summary`, so the whole envelope falls through to the chat tab as an
// escaped JSON string (`\u0026`, `\u003c`). Decode it at render time and
// show the prose, not the wire format.

/** Envelope types that carry a session-opening prompt. */
const PROMPT_ENVELOPE_TYPES = new Set([
  "task",
  "review",
  "fix",
  "merge",
  "nudge",
]);

export type SystemPromptEnvelope = {
  /** Decoded prompt prose (markdown). */
  prompt: string;
  /** Original escaped JSON, kept for the "raw" view. */
  raw: string;
  /** Envelope type, e.g. "task" / "review" / "fix". */
  type: string;
  /** Full decoded object — available for labels/debugging. */
  payload: Record<string, unknown>;
};

/**
 * decodeSystemPromptEnvelope detects a structured prompt envelope in an
 * inbox excerpt and returns its prose. Returns null for ordinary messages,
 * `{type:"text", text:…}` payloads (already unwrapped by the gateway), and
 * malformed/partial JSON — those keep today's timeline rendering.
 */
export function decodeSystemPromptEnvelope(
  excerpt: string | null | undefined,
): SystemPromptEnvelope | null {
  if (!excerpt) return null;
  const raw = excerpt.trim();
  // Cheap shape guard: only object envelopes can be prompt envelope.
  if (!raw.startsWith("{") || !raw.endsWith("}")) return null;

  let payload: unknown;
  try {
    payload = JSON.parse(raw);
  } catch {
    return null;
  }
  if (!payload || typeof payload !== "object" || Array.isArray(payload)) {
    return null;
  }

  const obj = payload as Record<string, unknown>;
  const type = typeof obj.type === "string" ? obj.type : "";
  const prompt = typeof obj.prompt === "string" ? obj.prompt : "";
  if (!PROMPT_ENVELOPE_TYPES.has(type) || prompt.trim() === "") return null;

  return { prompt, raw, type, payload: obj };
}
