package runner

import "fmt"

// DefaultRunnerName is the runner new agents start with when
// MAQUINISTA_DEFAULT_RUNNER is unset. pi is the house default (barceloneta
// runs it since 30/09/2026); claude remains the fallback for installs where
// the pi binary is absent.
const DefaultRunnerName = "pi"

// fallbackOrder is the degrade path used when the preferred runner cannot be
// honoured: the built-in default first (so a claude-configured install still
// lands on pi when pi is what is installed), then the historical defaults.
var fallbackOrder = []string{DefaultRunnerName, "claude", "opencode", "openclaude"}

// ResolveDefault picks the runner new agents start with.
//
// preferred is the configured name (config.DefaultRunner) and explicit reports
// whether the operator set it. A name the registry does not know, or the
// built-in default being unavailable on this install, degrades to the first
// INSTALLED candidate in fallbackOrder — starting a pane whose binary is
// missing produces an agent that never boots, which is worse than a loud
// substitution. An explicit operator choice is always honoured verbatim.
//
// The returned note is non-empty when a substitution (or a dead end) should be
// logged; the runner may be nil only in the dead-end case.
func ResolveDefault(preferred string, explicit bool) (AgentRunner, string) {
	return resolveDefault(
		preferred,
		explicit,
		Get,
		func(r AgentRunner) bool { return r.DetectInstallation() },
	)
}

// resolveDefault is the testable core: get and installed are injected so unit
// tests never depend on which binaries the host happens to have.
func resolveDefault(
	preferred string,
	explicit bool,
	get func(string) (AgentRunner, error),
	installed func(AgentRunner) bool,
) (AgentRunner, string) {
	if r, err := get(preferred); err == nil {
		if explicit || installed(r) {
			return r, ""
		}
		if alt, name := firstInstalled(get, installed, preferred); alt != nil {
			return alt, fmt.Sprintf("default runner %q is not installed; falling back to %s", preferred, name)
		}
		// Nothing at all is installed: keep the configured runner so the
		// failure surfaces at spawn with its own message.
		return r, ""
	}

	if alt, name := firstInstalled(get, installed, preferred); alt != nil {
		return alt, fmt.Sprintf("unknown default runner %q; falling back to %s", preferred, name)
	}
	return nil, fmt.Sprintf("unknown default runner %q and no installed fallback", preferred)
}

func firstInstalled(
	get func(string) (AgentRunner, error),
	installed func(AgentRunner) bool,
	skip string,
) (AgentRunner, string) {
	for _, name := range fallbackOrder {
		if name == skip {
			continue
		}
		r, err := get(name)
		if err != nil {
			continue
		}
		if installed(r) {
			return r, name
		}
	}
	return nil, ""
}
