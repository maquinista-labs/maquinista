package soul

import (
	"context"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestMigration016_DefaultTemplateSeeded(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	ctx := context.Background()
	tpl, err := LoadDefaultTemplate(ctx, pool)
	if err != nil {
		t.Fatalf("default template not seeded: %v", err)
	}
	if tpl.ID != "default" || !tpl.IsDefault {
		t.Errorf("got %+v, want id=default is_default=true", tpl)
	}
	if tpl.Name == "" || tpl.Role == "" || tpl.Goal == "" {
		t.Error("default template missing required fields")
	}
}

func TestCreateFromTemplate_ClonesDefault(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()

	// Need an agents row first — foreign key.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('a1', 's', 'w1')
	`); err != nil {
		t.Fatal(err)
	}

	if err := CreateFromTemplate(ctx, pool, "a1", "", Overrides{}); err != nil {
		t.Fatalf("create from default: %v", err)
	}

	got, err := Load(ctx, pool, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if got.TemplateID != "default" {
		t.Errorf("template_id = %q, want default", got.TemplateID)
	}
	if got.Name == "" || got.Role == "" {
		t.Error("identity fields empty after clone")
	}
	if got.MaxIter == 0 {
		t.Error("max_iter not cloned from template default")
	}
}

func TestCreateFromTemplate_AppliesOverrides(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()

	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('a2', 's', 'w2')
	`); err != nil {
		t.Fatal(err)
	}

	name := "Alice"
	vibe := "Upbeat and fast."
	if err := CreateFromTemplate(ctx, pool, "a2", "", Overrides{
		Name: &name,
		Vibe: &vibe,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := Load(ctx, pool, "a2")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != name {
		t.Errorf("name = %q, want %q", got.Name, name)
	}
	if got.Vibe != vibe {
		t.Errorf("vibe = %q, want %q", got.Vibe, vibe)
	}
	// Overrides didn't touch role/goal — those stay from template.
	if got.Role == "" || got.Goal == "" {
		t.Error("role/goal should come from template when not overridden")
	}
}

func TestCreateFromTemplate_NoDefault_FallsBackToAgentID(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()

	// Operator deleted the default template. Scope the delete to the default
	// row: migrations 064+ clone templates into agent_souls (the seeded
	// coordinator), and those clones reference their template, so deleting the
	// whole catalog would be an FK violation rather than the intended state.
	if _, err := pool.Exec(ctx, `DELETE FROM soul_templates WHERE is_default`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('a3', 's', 'w3')
	`); err != nil {
		t.Fatal(err)
	}

	if err := CreateFromTemplate(ctx, pool, "a3", "", Overrides{}); err != nil {
		t.Fatalf("should fall through to empty soul, got err: %v", err)
	}

	got, err := Load(ctx, pool, "a3")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "a3" {
		t.Errorf("fallback name = %q, want agent id", got.Name)
	}
	if got.TemplateID != "" {
		t.Errorf("template_id should be empty when no template used, got %q", got.TemplateID)
	}
}

func TestUpsert_IncrementsVersion(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()

	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('a4', 's', 'w4')
	`); err != nil {
		t.Fatal(err)
	}

	if err := CreateFromTemplate(ctx, pool, "a4", "", Overrides{}); err != nil {
		t.Fatal(err)
	}
	s1, _ := Load(ctx, pool, "a4")

	// Second upsert with a different vibe → version bumps.
	s2 := *s1
	s2.Vibe = "changed"
	if err := Upsert(ctx, pool, s2); err != nil {
		t.Fatal(err)
	}
	reloaded, _ := Load(ctx, pool, "a4")
	if reloaded.Version <= s1.Version {
		t.Errorf("version = %d, want > %d", reloaded.Version, s1.Version)
	}
	if reloaded.Vibe != "changed" {
		t.Errorf("vibe = %q, want changed", reloaded.Vibe)
	}
}

func TestRender_ContainsRoleGoalAndSections(t *testing.T) {
	s := Soul{
		Name:       "Alice",
		Role:       "Reviewer",
		Goal:       "Keep the diff mergeable.",
		Tagline:    "Guardian of main.",
		CoreTruths: "- Be specific.",
		Boundaries: "- No force pushes.",
		Vibe:       "Terse.",
	}
	rendered := Render(s, 0)

	for _, want := range []string{"Alice", "Reviewer", "Keep the diff mergeable", "## Core truths", "## Boundaries", "## Vibe"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered output missing %q:\n%s", want, rendered)
		}
	}
}

func TestRender_EmptySectionsSkipped(t *testing.T) {
	s := Soul{
		Name: "Minimal",
		Role: "Agent",
		Goal: "Do the thing.",
	}
	rendered := Render(s, 0)

	for _, shouldNotAppear := range []string{"## Core truths", "## Boundaries", "## Vibe", "## Continuity"} {
		if strings.Contains(rendered, shouldNotAppear) {
			t.Errorf("empty section %q should be skipped:\n%s", shouldNotAppear, rendered)
		}
	}
}

func TestRender_TruncatesWithHeadTail(t *testing.T) {
	big := strings.Repeat("x", 200)
	s := Soul{
		Name:       "Long",
		Role:       "Dumper",
		Goal:       "Emit a lot.",
		CoreTruths: big,
	}
	rendered := Render(s, 120)
	if len(rendered) > 140 {
		// 120 target + marker slack.
		t.Errorf("truncated output longer than expected: %d bytes", len(rendered))
	}
	if !strings.Contains(rendered, "truncated") {
		t.Errorf("missing truncation marker in:\n%s", rendered)
	}
}

// MAQ-292: the optional VM shape is part of the agent spec and follows the
// same clone lifecycle as the rest of the soul — template -> agent_souls.
func TestCreateFromTemplate_ClonesVMSizing(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()

	if _, err := pool.Exec(ctx, `
		INSERT INTO soul_templates (id, name, role, goal, vcpus, mem_mib)
		VALUES ('light', 'Light', 'Reviewer', 'Review lightly.', 1, 256)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window) VALUES ('sized1', 's', 'w')
	`); err != nil {
		t.Fatal(err)
	}
	if err := CreateFromTemplate(ctx, pool, "sized1", "light", Overrides{}); err != nil {
		t.Fatalf("create from template: %v", err)
	}
	got, err := Load(ctx, pool, "sized1")
	if err != nil {
		t.Fatal(err)
	}
	if got.VCPUs != 1 || got.MemMib != 256 {
		t.Errorf("clone size = %d vCPU / %d MiB, want 1 / 256", got.VCPUs, got.MemMib)
	}

	vcpus, mem := 4, 1024
	if err := CreateFromTemplate(ctx, pool, "sized1", "light", Overrides{VCPUs: &vcpus, MemMib: &mem}); err != nil {
		t.Fatalf("override: %v", err)
	}
	got, err = Load(ctx, pool, "sized1")
	if err != nil {
		t.Fatal(err)
	}
	if got.VCPUs != 4 || got.MemMib != 1024 {
		t.Errorf("override size = %d vCPU / %d MiB, want 4 / 1024", got.VCPUs, got.MemMib)
	}
}
