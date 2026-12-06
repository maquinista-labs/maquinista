import { describe, expect, it } from "vitest";

import { CANONICAL_A2A_ENVELOPE } from "./soul-envelope";

// Anchors mirror internal/soul/envelope_test.go (ADR-0018 D1 / R-01b):
// stable substrings of the canonical section seeded by migration 046.
// R1 exactly one envelope per reply, `[@agent_id: …]` form; R1b the
// final turn of a chain carries none; R2 a self-mention is dropped;
// R3 a reply without an envelope kills the chain.
const a2aEnvelopeAnchors = [
  "exactly one envelope",
  "[@agent_id:",
  "except the final turn",
  "self-mention is dropped",
  "without an envelope kills the chain",
];

describe("CANONICAL_A2A_ENVELOPE", () => {
  it("carries every D1 rule anchor", () => {
    for (const anchor of a2aEnvelopeAnchors) {
      expect(CANONICAL_A2A_ENVELOPE).toContain(anchor);
    }
  });
});
