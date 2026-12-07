package agentspawn

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/config"
)

func baseConfig() *config.Config {
	return &config.Config{
		DefaultRunner:   "claude",
		TmuxSessionName: "test",
		MaquinistaBin:   "maquinista",
	}
}

// TestResolveRunnerCmd_NilSoul verifies that hasSoul=false produces no
// --system-prompt flag.
func TestResolveRunnerCmd_NilSoul(t *testing.T) {
	cfg := baseConfig()
	cmd, _ := ResolveRunnerCmd(cfg, "agent-1", "/tmp", false, "")
	if strings.Contains(cmd, "--system-prompt") {
		t.Errorf("expected no --system-prompt, got %q", cmd)
	}
}

// TestResolveRunnerCmd_WithSoul verifies that hasSoul=true for a claude runner
// injects --system-prompt.
func TestResolveRunnerCmd_WithSoul(t *testing.T) {
	cfg := baseConfig()
	cmd, _ := ResolveRunnerCmd(cfg, "agent-1", "/tmp", true, "")
	if !strings.Contains(cmd, "--system-prompt") {
		t.Errorf("expected --system-prompt, got %q", cmd)
	}
}

// TestResolveRunnerCmd_Resume verifies that a non-empty resumeID produces a
// --resume flag and no --system-prompt.
func TestResolveRunnerCmd_Resume(t *testing.T) {
	cfg := baseConfig()
	cmd, _ := ResolveRunnerCmd(cfg, "agent-1", "/tmp", true, "sess-abc123")
	if !strings.Contains(cmd, "--resume") {
		t.Errorf("expected --resume, got %q", cmd)
	}
	if strings.Contains(cmd, "--system-prompt") {
		t.Errorf("expected no --system-prompt with resume, got %q", cmd)
	}
}

// TestSlugifyJobName covers the helper used by dispatchJobSpawn.
func TestSlugifyJobName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"daily digest", "daily-digest"},
		{"Weekly_Report", "weekly-report"},
		{"hello world 123!", "hello-world-123"},
		{"", "job"},
		{strings.Repeat("a", 30), strings.Repeat("a", 20)},
	}
	for _, tt := range tests {
		got := SlugifyJobName(tt.input)
		if got != tt.want {
			t.Errorf("SlugifyJobName(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// MAQ-41: pipeline roles are task-scoped — SpawnFresh must refuse to mint a
// row with an empty TaskID instead of silently inserting task_id=NULL (a
// binding no completion leg can see). The check fires before any pool/tmux
// work, so the rejection is exercisable as a plain unit test.
func TestSpawnFresh_PipelineRoleRequiresTaskID(t *testing.T) {
	cfg := baseConfig()
	for _, role := range []string{"implementor", "reviewer", "fixer", "merger"} {
		_, err := SpawnFresh(nil, nil, cfg, FreshParams{
			AgentID: role + "-abc",
			Role:    role,
			// TaskID deliberately empty.
		}, nil)
		if err == nil {
			t.Errorf("SpawnFresh(role=%q, TaskID=\"\") = nil error, want hard refusal", role)
			continue
		}
		if !strings.Contains(err.Error(), "task-scoped") || !strings.Contains(err.Error(), "TaskID is required") {
			t.Errorf("SpawnFresh(role=%q) error = %q, want the task-scoped refusal", role, err)
		}
	}
}

// Non-pipeline roles keep the legacy pool semantics: a NULL task_id is
// legal there (user/executor/hook rows are task-less by design).
func TestSpawnFresh_UserRoleAllowsEmptyTaskID(t *testing.T) {
	// The validation must NOT fire for role "" (defaulted to "user") — we
	// can't run the full spawn without tmux, but we can assert the guard
	// predicate directly so the defaulting stays covered.
	role := ""
	if role == "" {
		role = "user"
	}
	if pipelineTaskScopedRoles[role] {
		t.Fatalf("role %q must not be task-scoped", role)
	}
	for _, r := range []string{"user", "executor", "hook"} {
		if pipelineTaskScopedRoles[r] {
			t.Errorf("role %q must not be task-scoped", r)
		}
	}
}

// MAQ-94: the completion verbs are real scripts in a repo checkout's
// scripts/ dir. A spawned pipeline agent's cwd IS such a checkout, and the
// pane env must carry that dir on PATH (plus MAQUINISTA_DONE as the
// explicit absolute pointer) so the verb runs from the agent's FIRST shell
// — the 06/12 fixer stall (task e4202261, PR #83) was the done verb
// emitted as message text because the bare name resolved to nothing.
func TestResolveRunnerCmd_ScriptsDirOnPath(t *testing.T) {
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "scripts", "maquinista-done"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	_, env := ResolveRunnerCmd(baseConfig(), "agent-1", cwd, true, "")
	wantPath := filepath.Join(cwd, "scripts") + ":$PATH"
	if env["PATH"] != wantPath {
		t.Errorf("PATH = %q, want %q", env["PATH"], wantPath)
	}
	wantDone := filepath.Join(cwd, "scripts", "maquinista-done")
	if env["MAQUINISTA_DONE"] != wantDone {
		t.Errorf("MAQUINISTA_DONE = %q, want %q", env["MAQUINISTA_DONE"], wantDone)
	}
}

// MAQUINISTA_SCRIPTS_DIR (cfg.ScriptsDir) is the deployment-wide fallback:
// when the cwd carries no scripts/ dir, PATH still gets the configured dir
// so foreign-repo worktrees keep the verbs reachable (no MAQUINISTA_DONE —
// the pointer must only name a script that exists).
func TestResolveRunnerCmd_ScriptsDirFallback(t *testing.T) {
	cwd := t.TempDir() // no scripts/ subdir
	cfg := baseConfig()
	cfg.ScriptsDir = "/opt/maquinista/scripts"

	_, env := ResolveRunnerCmd(cfg, "agent-1", cwd, true, "")
	if env["PATH"] != "/opt/maquinista/scripts:$PATH" {
		t.Errorf("PATH = %q, want the configured scripts dir on PATH", env["PATH"])
	}
	if _, ok := env["MAQUINISTA_DONE"]; ok {
		t.Errorf("MAQUINISTA_DONE = %q, want unset (no script at <cwd>/scripts)", env["MAQUINISTA_DONE"])
	}
}

// No scripts dir and no configured fallback: env stays exactly as before —
// non-repo-checkout spawns must not grow a mangled PATH.
func TestResolveRunnerCmd_NoScriptsDirUnchanged(t *testing.T) {
	cwd := t.TempDir()
	_, env := ResolveRunnerCmd(baseConfig(), "agent-1", cwd, true, "")
	if _, ok := env["PATH"]; ok {
		t.Errorf("PATH = %q, want unset when no scripts dir exists", env["PATH"])
	}
	if _, ok := env["MAQUINISTA_DONE"]; ok {
		t.Errorf("MAQUINISTA_DONE = %q, want unset when no scripts dir exists", env["MAQUINISTA_DONE"])
	}
}

// ADR-0014 P1: the brisar-bridge REPL banner is the runner's readiness
// marker (it is not a TUI — no ❯, no "bypass permissions", no "Build ").
func TestRunnerReady_BridgeBanner(t *testing.T) {
	if !runnerReady("brisar-bridge ready (tenant=t1 agent=a1 brain=echo)") {
		t.Error("banner text must mark the bridge pane ready")
	}
	if runnerReady("brisar-bridge: AGENT_ID is not set") {
		t.Error("error output must not count as ready")
	}
}
