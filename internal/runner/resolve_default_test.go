package runner

import (
	"errors"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/monitor"
)

// probeRunner is a registry stand-in: only the two methods resolveDefault
// consults are meaningful, the rest satisfy the AgentRunner interface.
type probeRunner struct {
	name      string
	installed bool
}

func (p *probeRunner) Name() string                             { return p.name }
func (p *probeRunner) LaunchCommand(Config) string              { return "" }
func (p *probeRunner) InteractiveCommand(string, Config) string { return "" }
func (p *probeRunner) PlannerCommand(string, Config) string     { return "" }
func (p *probeRunner) DetectInstallation() bool                 { return p.installed }
func (p *probeRunner) EnvOverrides() map[string]string          { return nil }
func (p *probeRunner) HasSessionHook() bool                     { return false }
func (p *probeRunner) MonitorProfile() monitor.MonitorProfile   { return monitor.MonitorProfile{} }

// registry builds a get() over a fixed set of runners; unknown names error like
// runner.Get does.
func registry(runners ...*probeRunner) func(string) (AgentRunner, error) {
	return func(name string) (AgentRunner, error) {
		for _, r := range runners {
			if r.name == name {
				return r, nil
			}
		}
		return nil, errors.New("unknown runner: " + name)
	}
}

func TestResolveDefault_ExplicitChoiceIsHonoured(t *testing.T) {
	// An operator who names claude gets claude even though pi is the built-in
	// default and claude is not installed — the substitution path must not
	// second-guess an explicit setting.
	pi := &probeRunner{name: "pi", installed: true}
	claude := &probeRunner{name: "claude", installed: false}

	got, note := resolveDefault("claude", true, registry(pi, claude), installedProbe)
	if got == nil || got.Name() != "claude" || note != "" {
		t.Fatalf("explicit claude: got %v note %q, want claude with empty note", got, note)
	}
}

func TestResolveDefault_ImplicitPiWhenInstalled(t *testing.T) {
	pi := &probeRunner{name: "pi", installed: true}
	claude := &probeRunner{name: "claude", installed: true}

	got, note := resolveDefault("pi", false, registry(pi, claude), installedProbe)
	if got == nil || got.Name() != "pi" || note != "" {
		t.Fatalf("implicit pi: got %v note %q, want pi with empty note", got, note)
	}
}

func TestResolveDefault_ImplicitPiMissingFallsBackToClaude(t *testing.T) {
	// The fresh-install case: built-in default pi, no pi binary on the box.
	pi := &probeRunner{name: "pi", installed: false}
	claude := &probeRunner{name: "claude", installed: true}

	got, note := resolveDefault("pi", false, registry(pi, claude), installedProbe)
	if got == nil || got.Name() != "claude" {
		t.Fatalf("missing pi: got %v, want claude", got)
	}
	if note == "" {
		t.Fatal("missing pi: want a substitution note to log, got empty")
	}
}

func TestResolveDefault_ExplicitMissingBinaryIsNotSubstituted(t *testing.T) {
	// Explicit pi, no pi binary: keep pi so the operator sees the real failure
	// at spawn instead of silently getting another harness.
	pi := &probeRunner{name: "pi", installed: false}
	claude := &probeRunner{name: "claude", installed: true}

	got, note := resolveDefault("pi", true, registry(pi, claude), installedProbe)
	if got == nil || got.Name() != "pi" || note != "" {
		t.Fatalf("explicit pi: got %v note %q, want pi with empty note", got, note)
	}
}

func TestResolveDefault_UnknownNameFallsBackToInstalled(t *testing.T) {
	pi := &probeRunner{name: "pi", installed: false}
	claude := &probeRunner{name: "claude", installed: true}

	got, note := resolveDefault("gpt-harness", true, registry(pi, claude), installedProbe)
	if got == nil || got.Name() != "claude" {
		t.Fatalf("unknown name: got %v, want claude", got)
	}
	if note == "" {
		t.Fatal("unknown name: want a substitution note to log, got empty")
	}
}

func TestResolveDefault_NothingInstalled(t *testing.T) {
	// Unknown name and no candidate installed: nothing to choose, and the
	// caller logs the dead end instead of panicking on a nil runner.
	got, note := resolveDefault("gpt-harness", false, registry(&probeRunner{name: "pi"}), installedProbe)
	if got != nil {
		t.Fatalf("dead end: got %v, want nil runner", got)
	}
	if note == "" {
		t.Fatal("dead end: want a diagnostic note, got empty")
	}
}

func installedProbe(r AgentRunner) bool { return r.DetectInstallation() }
