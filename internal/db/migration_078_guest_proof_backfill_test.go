package db

// Migration 078 (MAQ-492 review fix): fresh DBs get the MAQ-494 block
// appended by 077_named_proof_protocols.sql with the stale sandbox→host-gate
// wording (it sorts after 077_guest_toolchain_souls.sql), and template fixes
// never reach agent_souls clones spawned before the fix. replace() is a
// silent no-op on needle mismatch, so these assertions pin both rewrites.

import (
	"context"
	"strings"
	"testing"
)

func TestMigration078_StaleHostGateWordingRewritten(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	stale := []string{
		"(b) Go code change in a sandbox VM — `PROOF: host-gate",
		"`PROOF: host-gate branch=<branch> sha=<pushed-commit>` in a sandbox VM",
		"(b) resolution inside a sandbox VM — `PROOF: host-gate",
	}
	for _, role := range []string{"pipeline-worker", "pipeline-fixer", "pipeline-merger"} {
		var truths string
		if err := pool.QueryRow(ctx,
			`SELECT core_truths FROM soul_templates WHERE id = $1`, role).Scan(&truths); err != nil {
			t.Fatalf("%s template lookup: %v", role, err)
		}
		for _, old := range stale {
			if strings.Contains(truths, old) {
				t.Errorf("%s core_truths still directs sandbox legs to host-gate after 078: %q", role, old)
			}
		}
		if !strings.Contains(truths, "predates MAQ-492") {
			t.Errorf("%s core_truths lost the explicit host-gate fallback after 078", role)
		}
	}
}

func TestMigration078_CloneBackfill(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	// A clone spawned before 077/078: pre-077 MAQ-304 wording plus the stale
	// MAQ-494 sandbox→host-gate line, in one core_truths blob.
	const cloneOld = "pre-existing truth\n" +
		"- Every commit passes check_commit.py; every named proof in checks.md runs green at HEAD before completion is signaled. Run proofs where the toolchain lives: locally in a full checkout; in a sandbox VM the push IS the proof hand-off and the host CI/merge gate executes them on the pushed tree — say which carries them.\n" +
		"(b) Go code change in a sandbox VM — `PROOF: host-gate branch=<branch> sha=<pushed-commit>`: the push is the hand-off and the host pre-review/merge gate runs build+vet+test on origin/<branch>;\n" +
		"tail"
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, tmux_session, tmux_window) VALUES ('maq492-clone-test', 'sess', 'win') ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM agents WHERE id = 'maq492-clone-test'`) })
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_souls (agent_id, template_id, name, role, goal, core_truths)
		 VALUES ('maq492-clone-test', 'pipeline-worker', 'clone', 'implementor', 'goal', $1)
		 ON CONFLICT (agent_id) DO UPDATE SET core_truths = EXCLUDED.core_truths`, cloneOld); err != nil {
		t.Fatalf("seed clone: %v", err)
	}

	// Re-run migration 078 exactly the way RunMigrations applies a file
	// (tx.Exec over the whole file — idempotent via replace no-op).
	sqlBytes, err := migrationsFS.ReadFile("migrations/078_guest_proof_backfill.sql")
	if err != nil {
		t.Fatalf("read migration 078: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
		tx.Rollback(ctx)
		t.Fatalf("re-run 078: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit 078: %v", err)
	}

	var truths string
	if err := pool.QueryRow(ctx,
		`SELECT core_truths FROM agent_souls WHERE agent_id = 'maq492-clone-test'`).Scan(&truths); err != nil {
		t.Fatalf("clone lookup: %v", err)
	}
	for _, old := range []string{
		"push IS the proof hand-off",
		"(b) Go code change in a sandbox VM — `PROOF: host-gate",
	} {
		if strings.Contains(truths, old) {
			t.Errorf("clone still carries stale wording after 078 backfill: %q", old)
		}
	}
	for _, want := range []string{
		"predates MAQ-492",
		"in the substrate you work in",
		"Never substitute a structural or improvised check for a named proof",
		"pre-existing truth",
		"tail",
	} {
		if !strings.Contains(truths, want) {
			t.Errorf("clone backfill lost or missed %q: %q", want, truths)
		}
	}
}
