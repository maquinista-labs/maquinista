// Canonical A2A envelope section (ADR-0018 D1 / R-01b): the three rules
// from ADR-0014 as restated by D1 — exactly one envelope per reply
// except the final turn, self-mention dropped, chain dies on a missing
// envelope. Keep in sync with internal/db/migrations/046_a2a_envelope_soul.sql,
// which seeds soul_templates.a2a_envelope and backfills agent_souls with
// this exact text. Templates created via the dashboard must be born with
// it so the catalog-wide seed invariant holds going forward.
export const CANONICAL_A2A_ENVELOPE = [
  "- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.",
  "- A self-mention is dropped by the relay; never envelope yourself.",
  "- A reply without an envelope kills the chain: the peer receives nothing to answer.",
].join("\n");
