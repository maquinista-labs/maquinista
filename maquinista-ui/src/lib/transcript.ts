// ADR-0032 transcript reader: the gateway returns the raw runner session
// JSONL; the dashboard turns it into a readable turn list. This is the
// model-interaction log (tool calls, results, user/soul turns included),
// distinct from the inbox/outbox message log the Chat tab renders.

export type TranscriptMeta = {
  id: string;
  agent_id: string;
  task_id: string | null;
  runner: string;
  round: number | null;
  path: string;
  byte_size: number;
  sha256: string;
  captured_at: string;
  capture_reason: string;
};

export type TranscriptTurnKind =
  | "user"
  | "assistant"
  | "thinking"
  | "tool"
  | "result"
  | "meta";

export type TranscriptTurn = {
  id: string;
  kind: TranscriptTurnKind;
  role: string;
  name?: string;
  text: string;
  at?: string;
};

type AnyRecord = Record<string, unknown>;

function asRecord(v: unknown): AnyRecord | null {
  return v && typeof v === "object" && !Array.isArray(v)
    ? (v as AnyRecord)
    : null;
}

function asString(v: unknown): string {
  return typeof v === "string" ? v : "";
}

function textFromContent(content: unknown): string {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  const parts: string[] = [];
  for (const block of content) {
    const b = asRecord(block);
    if (!b) continue;
    const type = asString(b.type);
    if (type === "text" || type === "thinking") {
      const text = asString(b.text) || asString(b.thinking);
      if (text) parts.push(text);
    }
  }
  return parts.join("\n");
}

function toolInput(b: AnyRecord): string {
  const input = b.input ?? b.arguments ?? b.args;
  if (typeof input === "string") return input;
  if (input === undefined || input === null) return "";
  try {
    return JSON.stringify(input, null, 2);
  } catch {
    return String(input);
  }
}

function resultText(b: AnyRecord): string {
  const content = b.content ?? b.text ?? b.result;
  if (typeof content === "string") return content;
  if (Array.isArray(content)) return textFromContent(content);
  if (content !== undefined && content !== null) {
    try {
      return JSON.stringify(content, null, 2);
    } catch {
      return String(content);
    }
  }
  return "";
}

function lineToTurns(line: string, index: number): TranscriptTurn[] {
  let obj: AnyRecord | null = null;
  try {
    obj = asRecord(JSON.parse(line));
  } catch {
    return [];
  }
  if (!obj) return [];
  const sourceID = asString(obj.uuid) || asString(obj.id) || String(index);
  const at = asString(obj.timestamp) || undefined;

  // pi wraps the message under `message` with a message role; claude puts
  // the role on the entry itself. Normalize both.
  const message = asRecord(obj.message);
  let role = asString(obj.type);
  let content: unknown = message?.content;
  if (role === "message" && message) role = asString(message.role);
  // brisar-bridge writes flat {type:"message", role, text} entries with no
  // nested message object (including role:"system" persona markers).
  if (!message && obj.type === "message" && typeof obj.text === "string") {
    const bridgeRole = asString(obj.role) || "message";
    const text = asString(obj.text);
    if (!text.trim()) return [];
    const kind: TranscriptTurn["kind"] =
      bridgeRole === "assistant"
        ? "assistant"
        : bridgeRole === "user"
          ? "user"
          : "meta";
    return [{ id: sourceID, kind, role: bridgeRole, text, at }];
  }
  if (!message && obj.type !== "user" && obj.type !== "assistant") {
    if (obj.type === "summary") {
      const summary = asString(obj.summary);
      return summary
        ? [{ id: sourceID, kind: "meta", role: "summary", text: summary, at }]
        : [];
    }
    return [];
  }
  if (role === "toolResult" || role === "tool_result") role = "toolResult";

  const turns: TranscriptTurn[] = [];
  const isToolResult = role === "toolResult" || role === "tool_result";
  if (typeof content === "string") {
    if (content.trim()) {
      turns.push({
        id: sourceID,
        kind: isToolResult
          ? "result"
          : role === "assistant"
            ? "assistant"
            : "user",
        role,
        text: content,
        at,
      });
    }
    return turns;
  }
  if (!Array.isArray(content)) return turns;

  content.forEach((block, i) => {
    const b = asRecord(block);
    if (!b) return;
    const type = asString(b.type);
    const id = `${sourceID}:${i}`;
    if (type === "text") {
      const text = asString(b.text);
      if (!text.trim()) return;
      turns.push({
        id,
        kind: isToolResult
          ? "result"
          : role === "assistant"
            ? "assistant"
            : role === "user"
              ? "user"
              : "meta",
        role,
        text,
        at,
      });
      return;
    }
    if (type === "thinking") {
      const text = asString(b.thinking) || asString(b.text);
      if (!text.trim()) return;
      turns.push({ id, kind: "thinking", role, text, at });
      return;
    }
    if (type === "tool_use" || type === "toolCall" || type === "tool") {
      turns.push({
        id,
        kind: "tool",
        role: "assistant",
        name: asString(b.name) || asString(b.toolName) || "tool",
        text: toolInput(b),
        at,
      });
      return;
    }
    if (type === "tool_result" || type === "toolResult") {
      turns.push({
        id,
        kind: "result",
        role: "toolResult",
        name: asString(b.name) || asString(b.toolName),
        text: resultText(b),
        at,
      });
    }
  });

  if (turns.length === 0 && role === "toolResult") {
    const text = textFromContent(content);
    if (text.trim()) {
      turns.push({ id: sourceID, kind: "result", role, text, at });
    }
  }
  return turns;
}

export function parseTranscript(raw: string): TranscriptTurn[] {
  const out: TranscriptTurn[] = [];
  raw.split(/\r?\n/).forEach((line, i) => {
    const trimmed = line.trim();
    if (!trimmed) return;
    out.push(...lineToTurns(trimmed, i));
  });
  return out;
}
