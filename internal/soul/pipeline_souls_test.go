package soul

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// pipelineTemplateIDs is the exact template set EX-02 seeds, plus the
// pipeline-healer template migration 048 added (MAQ-221 heal queue).
var pipelineTemplateIDs = []string{
	"pipeline-worker",
	"pipeline-reviewer",
	"pipeline-arbiter",
	"pipeline-fixer",
	"pipeline-merger",
	"pipeline-healer",
}

// legacyTemplateIDs are the pre-existing templates EX-02 must not touch.
var legacyTemplateIDs = []string{"coder", "coordinator", "default", "planner"}

func newPipelinePool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return context.Background(), pool
}

func mustLoadTemplate(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) *Template {
	t.Helper()
	tpl, err := LoadTemplate(ctx, pool, id)
	if err != nil {
		t.Fatalf("load template %s: %v", id, err)
	}
	return tpl
}

// renderPipelineTemplate inserts an agents row, clones the template for it,
// loads the clone back and renders it uncapped — the realistic spawn path.
func renderPipelineTemplate(t *testing.T, ctx context.Context, pool *pgxpool.Pool, templateID, agentID string) string {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ($1, 's', 'w')
	`, agentID); err != nil {
		t.Fatalf("seed agent %s: %v", agentID, err)
	}
	if err := CreateFromTemplate(ctx, pool, agentID, templateID, Overrides{}); err != nil {
		t.Fatalf("clone %s: %v", templateID, err)
	}
	s, err := Load(ctx, pool, agentID)
	if err != nil {
		t.Fatalf("load clone %s: %v", agentID, err)
	}
	return Render(*s, 0)
}

// --- S1: seed migration ---

func TestMigration035_Seed(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	for _, id := range pipelineTemplateIDs {
		tpl := mustLoadTemplate(t, ctx, pool, id)
		if tpl.IsDefault {
			t.Errorf("%s: is_default = true, want false", id)
		}
		if tpl.Role == "" || tpl.Goal == "" || tpl.CoreTruths == "" || tpl.Boundaries == "" {
			t.Errorf("%s: empty contract fields (role/goal/core_truths/boundaries)", id)
		}
	}

	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM soul_templates WHERE id LIKE 'pipeline-%'`,
	).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(pipelineTemplateIDs) {
		t.Errorf("pipeline templates = %d, want %d", n, len(pipelineTemplateIDs))
	}
}

func TestMigration035_Idempotent(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	snapshot := func() ([]string, int) {
		rows, err := pool.Query(ctx, `
			SELECT id || '|' || name || '|' || role || '|' || goal
			FROM soul_templates WHERE id = ANY($1) ORDER BY id
		`, legacyTemplateIDs)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		var total int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM soul_templates`).Scan(&total); err != nil {
			t.Fatal(err)
		}
		return got, total
	}

	before, totalBefore := snapshot()

	sql, err := os.ReadFile("../db/migrations/035_seed_pipeline_souls.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("re-apply: %v", err)
	}

	after, totalAfter := snapshot()
	if totalAfter != totalBefore {
		t.Errorf("row count after re-apply = %d, want %d", totalAfter, totalBefore)
	}
	if len(before) != len(after) {
		t.Fatalf("legacy snapshot size changed: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Errorf("legacy template %d changed on re-apply:\nbefore %q\nafter  %q", i, before[i], after[i])
		}
	}
}

func TestPipelineTemplateClone(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	tpl := mustLoadTemplate(t, ctx, pool, "pipeline-worker")

	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('pw-clone', 's', 'w')
	`); err != nil {
		t.Fatal(err)
	}
	if err := CreateFromTemplate(ctx, pool, "pw-clone", "pipeline-worker", Overrides{}); err != nil {
		t.Fatalf("clone: %v", err)
	}

	got, err := Load(ctx, pool, "pw-clone")
	if err != nil {
		t.Fatal(err)
	}
	if got.TemplateID != "pipeline-worker" {
		t.Errorf("template_id = %q, want pipeline-worker", got.TemplateID)
	}
	if got.Role != tpl.Role || got.Goal != tpl.Goal ||
		got.CoreTruths != tpl.CoreTruths || got.Boundaries != tpl.Boundaries {
		t.Error("clone does not carry template contract fields verbatim")
	}
	if got.Extras["default_runner"] != tpl.Extras["default_runner"] ||
		got.Extras["reasoning_class"] != tpl.Extras["reasoning_class"] {
		t.Errorf("extras not cloned: got %v, want %v", got.Extras, tpl.Extras)
	}
}

// --- S2: worker contract ---

func TestPipelineWorkerContract(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	tpl := mustLoadTemplate(t, ctx, pool, "pipeline-worker")
	out := renderPipelineTemplate(t, ctx, pool, "pipeline-worker", "pw-rend")

	// AC 4: spec-first rule with the validators and the spec path.
	for _, want := range []string{
		"validate_plan.py",
		"validate_checks.py",
		".specs/features/",
		"before any implementation code",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("worker prompt missing spec-first element %q", want)
		}
	}

	// AC 5: task tools + completion binding.
	for _, want := range []string{
		"maquinista-done",
		"maquinista-observe",
		"maquinista-handoff",
		"check_commit.py",
		"runs green at HEAD",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("worker prompt missing completion element %q", want)
		}
	}

	// AC 6: boundaries — no out-of-task scope, no checks.md gaming.
	if !strings.Contains(tpl.Boundaries, "scope") {
		t.Error("worker boundaries missing scope restriction")
	}
	if !strings.Contains(tpl.Boundaries, "checks.md") {
		t.Error("worker boundaries missing checks.md no-gaming rule")
	}
}

// --- S3: reviewer + arbiter contract ---

func TestPipelineReviewerContract(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	tpl := mustLoadTemplate(t, ctx, pool, "pipeline-reviewer")
	out := renderPipelineTemplate(t, ctx, pool, "pipeline-reviewer", "pr-rend")

	// AC 7: review materials + no summary-trusting.
	for _, want := range []string{
		"plan.md",
		"checks.md",
		"verification.md",
		"full diff",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("reviewer prompt missing review material %q", want)
		}
	}
	if !strings.Contains(tpl.Boundaries, "builder summary") {
		t.Error("reviewer boundaries missing builder-summary prohibition")
	}
	if !strings.Contains(tpl.CoreTruths, "PROOF-contract input") ||
		!strings.Contains(tpl.Boundaries, "supplied PROOF line") {
		t.Error("reviewer soul missing the actionable proof-contract gate (MAQ-494 / migration 078)")
	}

	// AC 8: verdict vocabulary.
	for _, want := range []string{
		"VERDICT: approve",
		"VERDICT: request_changes",
		"VERDICT: needs_human",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("reviewer prompt missing verdict line %q", want)
		}
	}
}

func TestPipelineArbiterContract(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	tpl := mustLoadTemplate(t, ctx, pool, "pipeline-arbiter")
	out := renderPipelineTemplate(t, ctx, pool, "pipeline-arbiter", "pa-rend")

	// AC 9: adjudication of contested/repeated request_changes, file:line evidence.
	if !strings.Contains(tpl.Goal, "request_changes") {
		t.Error("arbiter goal missing request_changes adjudication")
	}
	if !strings.Contains(tpl.Goal, "file:line") {
		t.Error("arbiter goal missing file:line evidence rule")
	}
	if !strings.Contains(out, "contested") {
		t.Error("arbiter prompt missing contested-review scope")
	}

	// AC 8: same verdict vocabulary.
	for _, want := range []string{
		"VERDICT: approve",
		"VERDICT: request_changes",
		"VERDICT: needs_human",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("arbiter prompt missing verdict line %q", want)
		}
	}
}

// --- S4: fixer + merger contract ---

func TestPipelineFixerContract(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	tpl := mustLoadTemplate(t, ctx, pool, "pipeline-fixer")
	out := renderPipelineTemplate(t, ctx, pool, "pipeline-fixer", "pf-rend")

	// AC 10: same worktree/PR, numbered findings, no scope creep,
	// no spec-obligation edits.
	if !strings.Contains(tpl.Goal, "worktree") || !strings.Contains(tpl.Goal, "PR") {
		t.Error("fixer goal missing same-worktree/PR scoping")
	}
	if !strings.Contains(out, "findings") {
		t.Error("fixer prompt missing findings list discipline")
	}
	if !strings.Contains(tpl.Boundaries, "scope") {
		t.Error("fixer boundaries missing no-scope-expansion rule")
	}
	if !strings.Contains(tpl.Boundaries, "checks.md") {
		t.Error("fixer boundaries missing spec-obligation no-edit rule")
	}
}

func TestPipelineMergerContract(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	tpl := mustLoadTemplate(t, ctx, pool, "pipeline-merger")
	out := renderPipelineTemplate(t, ctx, pool, "pipeline-merger", "pm-rend")

	// AC 11 (as pivoted by MAQ-15, migration 038): the gh merge mode drives
	// the mechanical merge in Go; the merger role is the rebase-CONFLICT
	// resolver. Frozen contract: keep both sides, prove green, one verdict.
	for _, want := range []string{
		"VERDICT: merged",
		"VERDICT: needs_human",
		"go build",
		"go test",
		"both sides",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("merger prompt missing conflict-contract element %q", want)
		}
	}

	// The merge itself stays with the queue — never merge (MAQ-15). Since
	// MAQ-304 the RESOLUTION travels by push: the guest merger's write-back
	// is the rebased-branch push through the task remote, so the queue's
	// fetch → rebase → lease push sees it. Pin the amended rule, not 038's
	// blanket push prohibition.
	if !strings.Contains(tpl.Goal, "never merge") || !strings.Contains(tpl.Goal, "push the resolved branch") {
		t.Error("merger goal missing the amended never-merge/push-the-resolution rule (MAQ-304)")
	}
	if !strings.Contains(tpl.Boundaries, "rebase --abort") {
		t.Error("merger boundaries missing the semantic-conflict abort rule")
	}
	// MAQ-491: the guest has no GitHub credential — the host posts the
	// proposal from the session's final reply, and the soul must say so.
	if !strings.Contains(tpl.Goal, "HOST posts") || !strings.Contains(tpl.Boundaries, "Never post PR comments") {
		t.Error("merger soul missing the host-owned merge-proposal contract")
	}
}

// --- S5: dispatch hints ---

func TestPipelineDispatchExtras(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	wantReasoning := map[string]string{
		"pipeline-worker":   "standard",
		"pipeline-fixer":    "standard",
		"pipeline-merger":   "standard",
		"pipeline-reviewer": "high",
		"pipeline-arbiter":  "high",
		"pipeline-healer":   "standard",
	}

	for _, id := range pipelineTemplateIDs {
		tpl := mustLoadTemplate(t, ctx, pool, id)
		if got := tpl.Extras["default_runner"]; got != "pi" {
			t.Errorf("%s: default_runner = %q, want pi", id, got)
		}
		if got := tpl.Extras["reasoning_class"]; got != wantReasoning[id] {
			t.Errorf("%s: reasoning_class = %q, want %q", id, got, wantReasoning[id])
		}
	}
}

// MAQ-495: every role soul carries the shared read discipline, and
// re-applying the migration must not stack the block twice.
func TestMigration077_ReadDiscipline(t *testing.T) {
	ctx, pool := newPipelinePool(t)

	sql, err := os.ReadFile("../db/migrations/077_read_discipline.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("re-apply migration 077 (pass %d): %v", i+1, err)
		}
	}

	for _, id := range pipelineTemplateIDs {
		tpl := mustLoadTemplate(t, ctx, pool, id)
		if got := strings.Count(tpl.CoreTruths, "Read discipline (MAQ-495)"); got != 1 {
			t.Errorf("%s: read-discipline block count = %d, want 1", id, got)
		}
		for _, want := range []string{"rg -n", "sed -n", "find /", "ls /usr/bin", "--help"} {
			if !strings.Contains(tpl.CoreTruths, want) {
				t.Errorf("%s: read discipline missing %q", id, want)
			}
		}
	}
}
