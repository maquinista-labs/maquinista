import { describe, expect, it } from "vitest";

import { parseTranscript } from "./transcript";

describe("parseTranscript", () => {
  it("renders claude user/assistant/tool blocks", () => {
    const raw = [
      JSON.stringify({
        type: "user",
        uuid: "u1",
        timestamp: "2026-12-24T10:00:00Z",
        message: { content: [{ type: "text", text: "find the bug" }] },
      }),
      JSON.stringify({
        type: "assistant",
        uuid: "a1",
        timestamp: "2026-12-24T10:00:01Z",
        message: {
          content: [
            { type: "thinking", thinking: "look at the logs" },
            { type: "tool_use", id: "t1", name: "bash", input: { cmd: "ls" } },
          ],
        },
      }),
      JSON.stringify({
        type: "user",
        uuid: "r1",
        message: {
          content: [
            { type: "tool_result", tool_use_id: "t1", content: "a.go" },
          ],
        },
      }),
    ].join("\n");

    const turns = parseTranscript(raw);
    expect(turns.map((t) => t.kind)).toEqual([
      "user",
      "thinking",
      "tool",
      "result",
    ]);
    expect(turns[0].text).toContain("find the bug");
    expect(turns[2].name).toBe("bash");
    expect(turns[2].text).toContain("ls");
    expect(turns[3].text).toContain("a.go");
  });

  it("renders pi message/toolResult lines and skips metadata", () => {
    const raw = [
      JSON.stringify({ type: "session", id: "s1", cwd: "/tmp" }),
      JSON.stringify({
        type: "message",
        id: "m1",
        message: { role: "user", content: [{ type: "text", text: "list" }] },
      }),
      JSON.stringify({
        type: "message",
        id: "m2",
        message: {
          role: "assistant",
          content: [{ type: "text", text: "three files" }],
        },
      }),
      JSON.stringify({
        type: "message",
        id: "m3",
        message: {
          role: "toolResult",
          content: [{ type: "text", text: "a\nb\nc" }],
        },
      }),
      "{broken json",
    ].join("\n");

    const turns = parseTranscript(raw);
    expect(turns.map((t) => t.role)).toEqual([
      "user",
      "assistant",
      "toolResult",
    ]);
    expect(turns[2].kind).toBe("result");
  });

  it("renders brisar-bridge flat message lines", () => {
    const raw = [
      JSON.stringify({
        type: "session",
        session_id: "b1",
        agent_id: "tenant-1",
        timestamp: "2026-12-24T10:00:00Z",
      }),
      JSON.stringify({
        type: "message",
        seq: 1,
        role: "system",
        text: "persona marker",
        timestamp: "2026-12-24T10:00:01Z",
      }),
      JSON.stringify({
        type: "message",
        seq: 2,
        role: "user",
        text: "hello",
        timestamp: "2026-12-24T10:00:02Z",
      }),
      JSON.stringify({
        type: "message",
        seq: 3,
        role: "assistant",
        text: "hi there",
        timestamp: "2026-12-24T10:00:03Z",
      }),
    ].join("\n");

    const turns = parseTranscript(raw);
    expect(turns.map((t) => t.kind)).toEqual(["meta", "user", "assistant"]);
    expect(turns.map((t) => t.role)).toEqual([
      "system",
      "user",
      "assistant",
    ]);
    expect(turns[2].text).toBe("hi there");
  });
});
