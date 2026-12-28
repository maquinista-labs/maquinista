package db

// Migration 077 (MAQ-492): the worker/fixer/merger completion contracts must
// stop claiming the push replaces an in-guest proof. The migration uses
// exact-string replace(), so any drift in migration 052's source text would
// silently no-op; these assertions are the regression that catches it.

import (
	"context"
	"strings"
	"testing"
)

func TestMigration077_GuestToolchainSouls(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	wants := map[string][]string{
		"pipeline-worker": {
			"MAQ-492", "in-guest", "go test", "module-proxy egress",
			"predates MAQ-492",
		},
		"pipeline-fixer": {
			"MAQ-492", "in-guest", "Do not delegate a proof you can run",
			"predates MAQ-492",
		},
		"pipeline-merger": {
			"MAQ-492", "in-guest", "baked Go toolchain",
			"module-proxy egress", "predates MAQ-492",
		},
	}
	// The old MAQ-351/052 contract phrases. Any survivor means the replace()
	// target did not match and the leg is still told the push carries proofs.
	stale := []string{
		"push IS the proof hand-off",
		"delegated to the host gate",
		"the gate carries it",
	}
	for role, phrases := range wants {
		var truths string
		if err := pool.QueryRow(ctx,
			`SELECT core_truths FROM soul_templates WHERE id = $1`, role).Scan(&truths); err != nil {
			t.Fatalf("%s template lookup: %v", role, err)
		}
		for _, want := range phrases {
			if !strings.Contains(truths, want) {
				t.Errorf("%s core_truths missing %q after migration 077: %q", role, want, truths)
			}
		}
		for _, old := range stale {
			if strings.Contains(truths, old) {
				t.Errorf("%s core_truths still contains stale %q after migration 077: %q", role, old, truths)
			}
		}
	}
}
