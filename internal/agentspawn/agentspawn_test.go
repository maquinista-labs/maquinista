package agentspawn

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/monitor"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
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
	cmd, _ := ResolveRunnerCmd(cfg, "agent-1", "/tmp", false, "", "")
	if strings.Contains(cmd, "--system-prompt") {
		t.Errorf("expected no --system-prompt, got %q", cmd)
	}
}

// TestResolveRunnerCmd_WithSoul verifies that hasSoul=true for a claude runner
// injects --system-prompt.
func TestResolveRunnerCmd_WithSoul(t *testing.T) {
	cfg := baseConfig()
	cmd, _ := ResolveRunnerCmd(cfg, "agent-1", "/tmp", true, "", "")
	if !strings.Contains(cmd, "--system-prompt") {
		t.Errorf("expected --system-prompt, got %q", cmd)
	}
}

// TestResolveRunnerCmd_Resume verifies that a non-empty resumeID produces a
// --resume flag and no --system-prompt.
func TestResolveRunnerCmd_Resume(t *testing.T) {
	cfg := baseConfig()
	cmd, _ := ResolveRunnerCmd(cfg, "agent-1", "/tmp", true, "sess-abc123", "")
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

// MAQ-277 regression (07/12 incident): a firecracker FLEET must never strip
// DATABASE_URL from tmux-TARGET spawns — every host-bound pane's runner hook
// needs the DB to register agents.session_id, and the old deployment-level
// gate silently produced hookless panes under a firecracker config (watchdog
// churn, 21 doctor cards). The decision now keys on the target substrate
// (main's TestResolveRunnerCmd_DatabaseURLByTargetBackend pins the full
// target matrix); this sweeps every fleet-backend value at a fixed tmux
// target so no fleet setting can reintroduce the deployment-level gate, and
// pins the no-config case: an empty cfg.DatabaseURL must leave no key at
// all (not an empty string the hook might treat as set). Guest isolation is
// enforced twice over: the firecracker target never receives the URL here,
// and the provider redacts daemon secrets at the vsock crossing regardless
// of what the caller built (sandbox/firecracker
// TestSpawnRedactsDaemonSecretsFromGuestEnv).
func TestResolveRunnerCmd_DatabaseURLKeysOnTargetNotFleet(t *testing.T) {
	for _, fleet := range []string{"", "tmux", "firecracker"} {
		cfg := baseConfig()
		cfg.DatabaseURL = "postgres://maquinista:secret@localhost:5434/maquinistadb"
		cfg.SandboxBackend = fleet
		_, env := ResolveRunnerCmd(cfg, "agent-1", t.TempDir(), false, "", "tmux")
		if env["DATABASE_URL"] != cfg.DatabaseURL {
			t.Errorf("fleet=%q: tmux target lost DATABASE_URL: %q", fleet, env["DATABASE_URL"])
		}
	}

	// No URL configured — no key at all, whichever target is declared.
	cfg := baseConfig()
	for _, backend := range []string{"", "tmux", "firecracker"} {
		_, env := ResolveRunnerCmd(cfg, "agent-1", t.TempDir(), false, "", backend)
		if v, ok := env["DATABASE_URL"]; ok {
			t.Errorf("backend=%q: DATABASE_URL present with empty cfg.DatabaseURL: %q", backend, v)
		}
	}
}

// MAQ-492: a guest has the baked Go toolchain but no module cache. The
// firecracker target must carry the public proxy settings so `go build`/
// `go test` can resolve dependencies; tmux panes keep their host Go config.
func TestResolveRunnerCmd_GuestToolchainEnv(t *testing.T) {
	cfg := baseConfig()
	_, guest := ResolveRunnerCmd(cfg, "agent-1", t.TempDir(), false, "", "firecracker")
	for k, want := range map[string]string{
		"GOPROXY":     "https://proxy.golang.org",
		"GOSUMDB":     "sum.golang.org",
		"GOTOOLCHAIN": "auto",
		"GOMODCACHE":  "/root/go/pkg/mod",
	} {
		if got := guest[k]; got != want {
			t.Errorf("guest %s = %q, want %q", k, got, want)
		}
	}
	_, host := ResolveRunnerCmd(cfg, "agent-1", t.TempDir(), false, "", "tmux")
	for _, k := range []string{"GOPROXY", "GOSUMDB", "GOTOOLCHAIN", "GOMODCACHE"} {
		if v, ok := host[k]; ok {
			t.Errorf("tmux target unexpectedly carries %s=%q (host Go config must stay untouched)", k, v)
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

	_, env := ResolveRunnerCmd(baseConfig(), "agent-1", cwd, true, "", "")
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

	_, env := ResolveRunnerCmd(cfg, "agent-1", cwd, true, "", "")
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
	_, env := ResolveRunnerCmd(baseConfig(), "agent-1", cwd, true, "", "")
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

// --- MAQ-289: provider-aware SpawnFresh (ADR-0021) -----------------------

// fakeBackend is a minimal sandbox.Provider recording which shape SpawnFresh
// would route through. Only Backend/Spawn matter for the seam tests; the
// rest answer the interface shape.
type fakeBackend struct{ name string }

func (f *fakeBackend) Backend() string            { return f.name }
func (f *fakeBackend) EnsureSession(string) error { return nil }
func (f *fakeBackend) Spawn(session, id, dir, cmd string, env map[string]string) (sandbox.Instance, error) {
	return nil, nil
}
func (f *fakeBackend) Attach(session, id string) (sandbox.Instance, error) { return nil, nil }

// Default-deny pin (ADR-0021) with the first cutover: reviewer is
// guest-capable since MAQ-301 (pre-boot stage-in of the task worktree is
// the unblock condition 4 it needed; VERDICT is parsed host-side from the
// transcript mirror). Every other pipeline role still needs a host resource
// the guest cannot reach (RW worktree + credentialed push for
// implementor/fixer, credentialed gh for merger) and stays pinned.
func TestBackendFor_HostBoundPin(t *testing.T) {
	fc := &fakeBackend{name: "firecracker"}
	tmuxProv := &fakeBackend{name: "tmux"}
	// MAQ-304 cutover: implementor/fixer/merger JOINED the guest-capable set
	// (unblocks 1–4 landed); the pin survives for healer (scheduler role,
	// repo checkout + gh + DB verbs), bare users and unknown roles.
	for _, role := range []string{"healer", "arbiter", "user", "", "never-heard-of-it"} {
		if got := backendFor(role, fc); got != nil {
			t.Errorf("backendFor(%q, firecracker) routed to a provider — role must stay host-bound (ADR-0021)", role)
		}
	}
	for _, role := range []string{"reviewer", "implementor", "fixer", "merger"} {
		if got := backendFor(role, fc); got == nil {
			t.Errorf("backendFor(%q, firecracker) stayed host-bound — guest-capable since the P5 cutover, must route to the provider", role)
		}
	}
	if got := backendFor("reviewer", tmuxProv); got != nil {
		t.Error("a tmux provider must resolve to the tmux-native path (nil)")
	}
	if got := backendFor("reviewer", nil); got != nil {
		t.Error("a nil provider must resolve to the tmux-native path (nil)")
	}
}

// A guest-capable role rides the provider — the cutover is a map entry, not
// a call-site change.
func TestBackendFor_GuestCapableRoleRoutes(t *testing.T) {
	fc := &fakeBackend{name: "firecracker"}
	GuestCapableRoles["future-guest-role"] = true
	defer delete(GuestCapableRoles, "future-guest-role")
	got := backendFor("future-guest-role", fc)
	if got == nil {
		t.Fatal("guest-capable role under a firecracker backend must route to the provider")
	}
	if got.Backend() != "firecracker" {
		t.Errorf("routed backend = %q, want firecracker", got.Backend())
	}
}

// Guest env grooming: host-shaped fields are poison inside a VM (the guest
// PTY replaces the child environment entirely) — PATH carries a tmux-only
// $PATH literal, MAQUINISTA_DONE points at a host script, DATABASE_URL is
// the credential guests must never hold. RUNNER_TYPE must carry the RESOLVED
// runner (role-soul override), and the model override rides along.
func TestGuestEnvFrom(t *testing.T) {
	env := map[string]string{
		"AGENT_ID":            "impl-1",
		"RUNNER_TYPE":         "claude",
		"DATABASE_URL":        "postgres://secret",
		"PATH":                "/repo/scripts:$PATH",
		"MAQUINISTA_DONE":     "/repo/scripts/maquinista-done",
		"MAQUINISTA_PI_MODEL": "",
	}
	genv := guestEnvFrom(env, "pi", "glm-5.3-flash")
	for _, k := range []string{"DATABASE_URL", "PATH", "MAQUINISTA_DONE"} {
		if _, ok := genv[k]; ok {
			t.Errorf("guest env carries %q — host-shaped values must never enter the VM", k)
		}
	}
	if genv["RUNNER_TYPE"] != "pi" {
		t.Errorf("RUNNER_TYPE = %q, want the resolved profile name", genv["RUNNER_TYPE"])
	}
	if genv["AGENT_ID"] != "impl-1" {
		t.Error("AGENT_ID must survive grooming")
	}
	if genv["MAQUINISTA_PI_MODEL"] != "glm-5.3-flash" {
		t.Errorf("MAQUINISTA_PI_MODEL = %q, want the override", genv["MAQUINISTA_PI_MODEL"])
	}
	// The caller's map is never mutated.
	if env["DATABASE_URL"] != "postgres://secret" {
		t.Error("guestEnvFrom must not mutate its input")
	}
}

// The DATABASE_URL question keys off the TARGET substrate, not the fleet
// backend: host-bound roles minted as tmux panes under a firecracker fleet
// still need the DB (the mixed fleet is a supported steady state, MAQ-288).
func TestResolveRunnerCmd_DatabaseURLByTargetBackend(t *testing.T) {
	cfg := baseConfig()
	cfg.DatabaseURL = "postgres://secret"
	cfg.SandboxBackend = "firecracker"

	if _, env := ResolveRunnerCmd(cfg, "a", "/tmp", true, "", "tmux"); env["DATABASE_URL"] == "" {
		t.Error("tmux target under a firecracker fleet lost DATABASE_URL")
	}
	if _, env := ResolveRunnerCmd(cfg, "a", "/tmp", true, "", "firecracker"); env["DATABASE_URL"] != "" {
		t.Error("firecracker target must never receive DATABASE_URL")
	}
	// Legacy behavior: empty backend falls back to the fleet setting.
	if _, env := ResolveRunnerCmd(cfg, "a", "/tmp", true, "", ""); env["DATABASE_URL"] != "" {
		t.Error("empty backend must keep the legacy fleet-backend decision")
	}
	cfg.SandboxBackend = "tmux"
	if _, env := ResolveRunnerCmd(cfg, "a", "/tmp", true, "", ""); env["DATABASE_URL"] == "" {
		t.Error("tmux fleet must keep carrying DATABASE_URL")
	}
}

// --- MAQ-299: smart readiness (no fake deaths, no -rN churn) -------------

// stubPaneCommand swaps the pane-process probe seam and restores it on
// cleanup; it models #{pane_current_command} without a tmux server.
func stubPaneCommand(t *testing.T, f func(session, windowID string) (string, error)) {
	t.Helper()
	old := probePaneCommand
	probePaneCommand = f
	t.Cleanup(func() { probePaneCommand = old })
}

// stubPiSession swaps the pi session-store probe seam.
func stubPiSession(t *testing.T, f func(cwd string, since time.Time) bool) {
	t.Helper()
	old := probePiSession
	probePiSession = f
	t.Cleanup(func() { probePiSession = old })
}

// THE regression: a pi pane alive-after-15s — TUI up, footer drawn, but no
// text marker agentspawn ever knew — must be declared READY (no
// ErrRunnerNotReady), because the old code path is what spawned the
// -r4/-r5/-r7/-r8 rounds. The pane process probe rescues it.
func TestWaitForReady_AlivePaneAfter15s_NotDead(t *testing.T) {
	// No tmux server here: capture errors, text markers unreachable — the
	// probe must carry the verdict on its own.
	stubPaneCommand(t, func(session, windowID string) (string, error) {
		return "pi", nil
	})
	stubPiSession(t, func(cwd string, since time.Time) bool { return false })

	err := WaitForReady("nosuchsession", "w1", "pi", "/tmp/x", 300*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForReady = %v, want ready (live pane must not be declared dead)", err)
	}
}

// The session-store signal alone also rescues a pane: pi writes its
// transcript ~1s after boot, before any marker the text layer knows.
func TestWaitForReady_PiSessionStoreRescues(t *testing.T) {
	stubPaneCommand(t, func(session, windowID string) (string, error) {
		return "", errors.New("pane gone") // process probe unavailable
	})
	stubPiSession(t, func(cwd string, since time.Time) bool { return true })

	err := WaitForReady("nosuchsession", "w1", "pi", "/tmp/x", 300*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForReady = %v, want ready (session store grew)", err)
	}
}

// A genuinely dead pane — shell in the foreground (runner exited), no
// session growth, no markers — times out with ErrRunnerNotReady so the
// caller can retry-then-park instead of requeueing.
func TestWaitForReady_DeadPane_NotReady(t *testing.T) {
	stubPaneCommand(t, func(session, windowID string) (string, error) {
		return "bash", nil
	})
	stubPiSession(t, func(cwd string, since time.Time) bool { return false })

	err := WaitForReady("nosuchsession", "w1", "pi", "/tmp/x", 250*time.Millisecond)
	if !errors.Is(err, ErrRunnerNotReady) {
		t.Fatalf("WaitForReady = %v, want ErrRunnerNotReady", err)
	}
	if !strings.Contains(err.Error(), "last pane snippet") {
		t.Errorf("error %v lost the diagnostic snippet", err)
	}
}

// Unknown runner (empty type) must not let an arbitrary pane command pass
// as alive: the probe is attribution-gated.
func TestWaitForReady_UnknownRunnerNoProcessProbe(t *testing.T) {
	stubPaneCommand(t, func(session, windowID string) (string, error) {
		return "pi", nil // alive, but we cannot attribute it to any runner
	})
	stubPiSession(t, func(cwd string, since time.Time) bool { return false })

	err := WaitForReady("nosuchsession", "w1", "", "/tmp/x", 250*time.Millisecond)
	if !errors.Is(err, ErrRunnerNotReady) {
		t.Fatalf("WaitForReady(runner=\"\") = %v, want ErrRunnerNotReady (unattributable probe must not count)", err)
	}
}

func TestRunnerAliveCommand(t *testing.T) {
	cases := []struct {
		runner, cmd string
		want        bool
	}{
		{"pi", "pi", true},
		{"pi", " pi ", true},
		{"pi", "node", true}, // pi is a node script; the exec'd identity
		{"claude", "claude", true},
		{"pi", "bash", false}, // runner exited, shell owns the pane
		{"pi", "", false},
		{"pi", "vim", false},
		{"", "pi", false}, // conservative: unattributable
	}
	for _, c := range cases {
		if got := runnerAliveCommand(c.runner, c.cmd); got != c.want {
			t.Errorf("runnerAliveCommand(%q, %q) = %v, want %v", c.runner, c.cmd, got, c.want)
		}
	}
}

// pi's footer alone ("0.0%/200k (auto) ... glm-5.3-flash - medium") is NOT
// a marker — the probe layer owns that case — but the chrome separators
// pi draws like Claude (PI-00) do count.
func TestRunnerReady_PiChrome(t *testing.T) {
	footer := "0.0%/200k (auto)                              glm-5.3-flash - medium"
	if runnerReady(footer) {
		t.Error("bare pi footer must not be a text marker (the process probe owns it)")
	}
	drawn := strings.Repeat("─", 40) + "\n" + footer
	if !runnerReady(drawn) {
		t.Error("pi TUI chrome separators must count as ready")
	}
}

// piSessionCreated against a fake PI_CODING_AGENT_DIR store.
func TestPiSessionCreated(t *testing.T) {
	cwd := "/tmp/bench-pi"
	root := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", root)
	slug := monitor.SlugifyCWD(cwd) // e.g. --tmp-bench-pi--
	if err := os.MkdirAll(filepath.Join(root, "sessions", slug), 0o755); err != nil {
		t.Fatal(err)
	}

	fresh := filepath.Join(root, "sessions", slug, "20261207_abc.jsonl")
	if err := os.WriteFile(fresh, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !piSessionCreated(cwd, time.Now().Add(-time.Minute)) {
		t.Error("fresh session file must count as created")
	}
	if piSessionCreated(cwd, time.Now().Add(time.Minute)) {
		t.Error("a file older than `since` must not count")
	}
	if piSessionCreated("/tmp/never-spawned", time.Now().Add(-time.Hour)) {
		t.Error("missing cwd dir must read as no session")
	}

	// Non-jsonl noise never counts.
	stale := filepath.Join(root, "sessions", slug, "notes.txt")
	if err := os.WriteFile(stale, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if piSessionCreated(cwd, time.Now().Add(time.Minute)) {
		t.Error("non-jsonl files must not count as session creation")
	}
}

// TestGuestModelRules_BareDeepseekSeedsOpenRouter locks the 11/12 regression:
// the box sets MAQUINISTA_PI_MODEL=deepseek/deepseek-v4.1-flash-1017, so
// ensure_agent derives the prefix "deepseek". That prefix is an alias for the
// OpenRouter endpoint (same host, same key), and with no entry in
// guestModelRules every guest spawn was refused ("no egress rule for model
// provider") and ensure_agent re-spawned in a tight loop.
func TestGuestModelRules_BareDeepseekSeedsOpenRouter(t *testing.T) {
	if got := modelProvider("deepseek/deepseek-v4.1-flash-1017"); got != "deepseek" {
		t.Fatalf("modelProvider = %q, want deepseek", got)
	}
	rule, ok := guestModelRules["deepseek"]
	if !ok {
		t.Fatal("guestModelRules has no deepseek entry: a bare deepseek/<model> override refuses every guest spawn")
	}
	if rule.host != "openrouter.ai" {
		t.Errorf("deepseek egress host = %q, want openrouter.ai (pi routes deepseek/ through the openrouter client)", rule.host)
	}
	if rule.credRef != "openrouter" {
		t.Errorf("deepseek credRef = %q, want openrouter (same OPENROUTER_API_KEY the proxy injects)", rule.credRef)
	}
	// The baked default must keep working — the guest launches bare `pi`.
	if def, ok := guestModelRules["openrouter"]; !ok || def.host != "openrouter.ai" {
		t.Fatalf("baked openrouter default rule missing or wrong host: %+v ok=%v", def, ok)
	}
}

// TestGuestModelRules_UnknownProviderStaysDenied guards the default-deny
// contract: adding the deepseek alias must not turn unknown prefixes into a
// silent openrouter fallback (a guest booting unable to speak is worse than a
// refused spawn).
func TestGuestModelRules_UnknownProviderStaysDenied(t *testing.T) {
	if _, ok := guestModelRules["anthropic"]; ok {
		t.Error("anthropic unexpectedly has an egress rule")
	}
	if got := modelProvider("anthropic/claude-sonnet-4"); got != "anthropic" {
		t.Fatalf("modelProvider = %q, want anthropic", got)
	}
}

// MAQ-501: the role egress profile seeds pi.dev universally and api.github.com
// (credentialed, ref github) for the merger only. Reviewer carries no role
// extras (model host + universal pi.dev only); implementor/fixer keep the Go
// module-proxy trio.
func TestGuestEgressProfile_RoleMatrix(t *testing.T) {
	hasRule := func(rules []guestEgressRule, host, credRef string) bool {
		for _, r := range rules {
			if r.host == host && r.credRef == credRef {
				return true
			}
		}
		return false
	}
	if !hasRule(guestUniversalEgressRules, "pi.dev", "") {
		t.Error("universal guest seed is missing anonymous pi.dev")
	}

	merger := guestEgressProfile["merger"]
	if !hasRule(merger, "api.github.com", "github") {
		t.Error("merger profile is missing credentialed api.github.com (ref github)")
	}
	for _, host := range guestModuleProxyHosts {
		if !hasRule(merger, host, "") {
			t.Errorf("merger profile lost anonymous Go proxy host %q", host)
		}
	}
	for _, role := range []string{"implementor", "fixer"} {
		for _, host := range guestModuleProxyHosts {
			if !hasRule(guestEgressProfile[role], host, "") {
				t.Errorf("%s profile lost anonymous Go proxy host %q", role, host)
			}
		}
		if hasRule(guestEgressProfile[role], "api.github.com", "github") {
			t.Errorf("%s profile unexpectedly carries api.github.com (merger-only)", role)
		}
	}
	if len(guestEgressProfile["reviewer"]) != 0 {
		t.Errorf("reviewer profile = %+v, want no role extras (model host only)", guestEgressProfile["reviewer"])
	}
	if len(guestEgressProfile["not-a-role"]) != 0 {
		t.Error("unknown role must not inherit any profile rules (default-deny)")
	}
}
