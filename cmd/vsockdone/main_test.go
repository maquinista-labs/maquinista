package main

import (
	"testing"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

// parseArgs is the wrapper's whole contract surface: the host script's argv
// shape (<task-id> "<summary>" + flags) must map onto a valid envelope.
// These tests pin the mapping; the wire itself is box-proven (MAQ-303 run
// log) and the protocol package pins the parse/validation side.

func TestParseArgs_Done(t *testing.T) {
	env, err := parseArgs([]string{"task-abc", "all tests green"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if env.Type != protocol.EnvelopeDone || env.Task != "task-abc" || env.Proof != "all tests green" {
		t.Fatalf("envelope = %+v", env)
	}
	if env.Seq != 1 {
		t.Fatalf("default seq = %d, want 1", env.Seq)
	}
}

func TestParseArgs_Flags(t *testing.T) {
	env, err := parseArgs([]string{"--pr", "https://x/pull/1", "--seq", "4", "task-abc", "shipped"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if env.PR != "https://x/pull/1" || env.Seq != 4 || env.Task != "task-abc" || env.Proof != "shipped" {
		t.Fatalf("envelope = %+v", env)
	}
}

func TestParseArgs_PRCreate(t *testing.T) {
	env, err := parseArgs([]string{"--pr-create", "--title", "T", "--body", "B", "task-abc"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if env.Type != protocol.EnvelopePRCreate || env.Title != "T" || env.Body != "B" || env.Proof != "" {
		t.Fatalf("envelope = %+v", env)
	}
	if env.Seq != 2 {
		t.Fatalf("pr_create default seq = %d, want 2 (done keeps 1 — the natural pr_create→done sequence must not collide on the dedupe key)", env.Seq)
	}
}

func TestParseArgs_Rejections(t *testing.T) {
	cases := [][]string{
		{},                      // no args
		{"task"},                // hmm — one positional is legal (proof optional)... see below
		{"--pr"},                // dangling flag
		{"--seq", "0", "t"},     // seq must be positive
		{"--seq", "x", "t"},     // non-numeric seq
		{"--bogus", "t"},        // unknown flag
		{"t", "proof", "extra"}, // too many positionals
		{"--pr-create"},         // missing task
	}
	for i, args := range cases {
		// The single-positional case IS legal (proof-less pr_create), so
		// skip it here — it is covered by TestParseArgs_PRCreate.
		if i == 1 {
			continue
		}
		if _, err := parseArgs(args); err == nil {
			t.Errorf("case %d %v: parseArgs accepted", i, args)
		}
	}
}

func TestParseArgs_SinglePositionalPRCreateValid(t *testing.T) {
	// pr_create without proof is the one legal one-positional form.
	if _, err := parseArgs([]string{"--pr-create", "task-abc"}); err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
}

func TestParseArgs_ValidationRidesProtocol(t *testing.T) {
	// The envelope must pass protocol.ParseDoneEnvelope — a wrapper that
	// built an invalid envelope would only learn so host-side. Feed the
	// built envelope back through the parse (parseArgs does this
	// internally; assert the result directly).
	env, err := parseArgs([]string{"task-abc", "proof"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if _, err := protocol.ParseDoneEnvelope(mustJSON(env)); err != nil {
		t.Fatalf("built envelope failed host parse: %v", err)
	}
}
