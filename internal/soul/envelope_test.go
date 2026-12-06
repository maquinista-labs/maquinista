package soul

import (
	"os"
	"strings"
	"testing"
)

// a2aEnvelopeAnchors are the stable substrings of the canonical envelope
// section seeded by migration 046 (ADR-0018 D1 / R-01b). The three rules
// live in the SQL seed; these anchors let Go tests assert the contract
// without duplicating the full text:
//
//	R1  exactly one envelope per reply, `[@agent_id: …]` form
//	R1b the final turn of a chain carries none
//	R2  a self-mention is dropped
//	R3  a reply without an envelope kills the chain
var a2aEnvelopeAnchors = []string{
	"exactly one envelope",
	"[@agent_id:",
	"except the final turn",
	"self-mention is dropped",
	"without an envelope kills the chain",
}

func assertEnvelopeAnchors(t *testing.T, where, text string) {
	t.Helper()
	for _, anchor := range a2aEnvelopeAnchors {
		if !strings.Contains(text, anchor) {
			t.Errorf("%s: envelope section missing rule anchor %q", where, anchor)
		}
	}
}

// --- unit: Render ---

func TestRender_A2AEnvelopeSection(t *testing.T) {
	s := Soul{
		Name:        "Mqn",
		Role:        "agent",
		Goal:        "Ship.",
		Boundaries:  "- be safe",
		A2AEnvelope: "- exactly one envelope per reply",
		Vibe:        "calm",
	}
	out := Render(s, 0)

	for _, want := range []string{"## A2A envelope", "- exactly one envelope per reply"} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q:\n%s", want, out)
		}
	}

	// The section sits with the discipline blocks: after Boundaries,
	// before Vibe.
	iB := strings.Index(out, "## Boundaries")
	iE := strings.Index(out, "## A2A envelope")
	iV := strings.Index(out, "## Vibe")
	if iB < 0 || iE < 0 || iV < 0 || !(iB < iE && iE < iV) {
		t.Errorf("A2A envelope section out of order (boundaries=%d envelope=%d vibe=%d)", iB, iE, iV)
	}
}

func TestRender_A2AEnvelopeOmittedWhenEmpty(t *testing.T) {
	out := Render(Soul{Name: "Mqn", Role: "agent", Goal: "Ship."}, 0)
	if strings.Contains(out, "A2A envelope") {
		t.Errorf("empty envelope must not render a section:\n%s", out)
	}
}

// --- integration: migration 046 seed ---

// AC1: the default template (and the whole catalog) carries the section.
func TestMigration046_A2AEnvelopeSeeded(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	rows, err := pool.Query(ctx, `SELECT id, a2a_envelope FROM soul_templates ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id, env string
		if err := rows.Scan(&id, &env); err != nil {
			t.Fatal(err)
		}
		if env == "" {
			t.Errorf("template %s: empty a2a_envelope after migration", id)
			continue
		}
		assertEnvelopeAnchors(t, "template "+id, env)
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no soul_templates rows found")
	}

	tpl := mustLoadTemplate(t, ctx, pool, "default")
	assertEnvelopeAnchors(t, "default template (via LoadTemplate)", tpl.A2AEnvelope)
}

// AC1 + AC3: a fresh instantiation from the default template renders the
// three rules — the realistic spawn path (spawn_topic_agent clones the
// default template).
func TestMigration046_A2AEnvelopeInRenderedClone(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	out := renderPipelineTemplate(t, ctx, pool, "default", "a2e-clone")
	if !strings.Contains(out, "## A2A envelope") {
		t.Errorf("rendered soul missing the envelope section:\n%s", out)
	}
	assertEnvelopeAnchors(t, "rendered soul", out)
}

// AC2 (re-issue): existing agent_souls rows — the live P0 walk fleet
// included — are backfilled by re-applying migration 046.
func TestMigration046_A2AEnvelopeBackfillsExistingSouls(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	// A pre-046-style live agent: soul row with the column emptied.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('legacy-walker', 's', 'w')
	`); err != nil {
		t.Fatal(err)
	}
	if err := Upsert(ctx, pool, Soul{
		AgentID: "legacy-walker", Name: "Legacy", Role: "Agent",
		Goal: "G", Extras: map[string]string{}, MaxIter: 25,
		RespectContext: true, Version: 1,
		A2AEnvelope: "", // pre-046 souls carry nothing
	}); err != nil {
		t.Fatal(err)
	}

	sql, err := os.ReadFile("../db/migrations/046_a2a_envelope_soul.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("re-apply: %v", err)
	}

	s, err := Load(ctx, pool, "legacy-walker")
	if err != nil {
		t.Fatal(err)
	}
	assertEnvelopeAnchors(t, "backfilled soul", s.A2AEnvelope)
}

// Idempotency + custom preservation: re-applying the migration is a
// no-op, and rows already carrying a custom section are never touched.
func TestMigration046_A2AEnvelopeIdempotent(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	// A live agent whose operator customized the section.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('a2e-custom', 's', 'w')
	`); err != nil {
		t.Fatal(err)
	}
	if err := CreateFromTemplate(ctx, pool, "a2e-custom", "", Overrides{}); err != nil {
		t.Fatal(err)
	}

	// Operator-customized rows survive re-apply.
	if _, err := pool.Exec(ctx, `
		UPDATE soul_templates SET a2a_envelope = 'custom-template-rule'
		WHERE id = 'default';
		UPDATE agent_souls SET a2a_envelope = 'custom-agent-rule'
		WHERE agent_id = 'a2e-custom';
	`); err != nil {
		t.Fatal(err)
	}

	sql, err := os.ReadFile("../db/migrations/046_a2a_envelope_soul.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("re-apply #%d: %v", i+1, err)
		}
	}

	var tplEnv, agentEnv string
	if err := pool.QueryRow(ctx,
		`SELECT a2a_envelope FROM soul_templates WHERE id='default'`,
	).Scan(&tplEnv); err != nil {
		t.Fatal(err)
	}
	if tplEnv != "custom-template-rule" {
		t.Errorf("custom template section clobbered: %q", tplEnv)
	}
	if err := pool.QueryRow(ctx,
		`SELECT a2a_envelope FROM agent_souls WHERE agent_id='a2e-custom'`,
	).Scan(&agentEnv); err != nil {
		t.Fatal(err)
	}
	if agentEnv != "custom-agent-rule" {
		t.Errorf("custom agent section clobbered: %q", agentEnv)
	}

	var empty int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM soul_templates WHERE a2a_envelope=''`,
	).Scan(&empty); err != nil {
		t.Fatal(err)
	}
	if empty != 0 {
		t.Errorf("%d templates left with an empty envelope after re-apply", empty)
	}
}
