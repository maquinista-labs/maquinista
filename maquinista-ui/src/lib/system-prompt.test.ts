import { describe, expect, it } from "vitest";

import { decodeSystemPromptEnvelope } from "./system-prompt";

describe("decodeSystemPromptEnvelope", () => {
  it("decodes an escaped task envelope into prose + raw", () => {
    // The gateway serializes the envelope with Go's HTML escaping, so the
    // chat tab receives literal \u0026 / \u003c sequences inside the string.
    const raw =
      `{"type":"task","task_id":"T1","prompt":"Use \\u0026 only when \\u003cb\\u003e needs it."}`;

    const envelope = decodeSystemPromptEnvelope(raw);
    expect(envelope).not.toBeNull();
    expect(envelope?.type).toBe("task");
    expect(envelope?.prompt).toBe("Use & only when <b> needs it.");
    expect(envelope?.raw).toBe(raw);
    expect(envelope?.payload.task_id).toBe("T1");
  });

  it("recognizes every prompt-bearing envelope type", () => {
    for (const type of ["task", "review", "fix", "merge", "nudge"]) {
      const got = decodeSystemPromptEnvelope(
        JSON.stringify({ type, prompt: "do the work" }),
      );
      expect(got?.type).toBe(type);
      expect(got?.prompt).toBe("do the work");
    }
  });

  it("leaves ordinary conversation turns alone", () => {
    expect(decodeSystemPromptEnvelope("you there?")).toBeNull();
    expect(decodeSystemPromptEnvelope("")).toBeNull();
    expect(decodeSystemPromptEnvelope(null)).toBeNull();
    // Already-unwrapped text envelopes are rendered by the existing path.
    expect(
      decodeSystemPromptEnvelope(`{"type":"text","text":"hello"}`),
    ).toBeNull();
    // JSON-shaped user chatter without a prompt is not a prompt envelope.
    expect(
      decodeSystemPromptEnvelope(`{"type":"task","task_id":"T1"}`),
    ).toBeNull();
    expect(
      decodeSystemPromptEnvelope(`{"prompt":"not a known type"}`),
    ).toBeNull();
  });

  it("does not decode malformed or truncated JSON", () => {
    expect(
      decodeSystemPromptEnvelope(`{"type":"task","prompt":"cut off`),
    ).toBeNull();
    expect(decodeSystemPromptEnvelope(`["task","prompt"]`)).toBeNull();
  });
});
