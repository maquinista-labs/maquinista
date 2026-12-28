// Package runner holds the runner profiles for sandbox sessions (plan:
// plans/draft/sandbox-deployment.md, P4).
//
// A Profile is the static description of an agent runner inside a microVM:
// what to launch, which static env it needs, and (when the runner writes a
// JSONL transcript) which guest glob the transcript follow channel watches.
// It is deliberately data-only and dependency-free — the firecracker
// provider consumes it host-side (default Spawn command + transcript
// mirror) and the guest agent's follow handler consumes the glob.
//
// It is NOT the host-side runner registry (internal/runner), which builds
// shell command lines with souls, resume flags and model overrides for the
// tmux path. The two serve different substrates: a VM guest gets a
// self-contained profile; the host tmux path keeps its dynamic resolution.
package runner

import (
	"fmt"
	"sort"
	"strings"
)

// Profile describes how to launch a runner inside a guest and where it
// writes its transcript.
//
// TranscriptGlob is a guest-side glob (poll-watched by the guest agent's
// follow channel). Runners create transcripts lazily and rotate them per
// session, so the glob — not a fixed path — is the contract; "~/" is
// expanded by the guest against the runner user's home. An empty glob means
// the runner has no file transcript to mirror (opencode keeps its
// conversation in SQLite, which the monitor parses directly).
type Profile struct {
	Name           string
	Binary         string
	Args           []string
	Env            map[string]string
	TranscriptGlob string
}

// profiles is the static profile table. Args must be plain flag words:
// Command() joins them with spaces without shell quoting.
var profiles = map[string]Profile{
	"claude": {
		Name:           "claude",
		Binary:         "claude",
		Args:           []string{"--dangerously-skip-permissions"},
		Env:            map[string]string{"IS_SANDBOX": "1"},
		TranscriptGlob: "~/.claude/projects/*/*.jsonl",
	},
	"pi": {
		// pi stores one JSONL per session under $PI_CODING_AGENT_DIR/sessions
		// (default ~/.pi/agent/sessions — internal/monitor/source_pi.go);
		// the guest sets no PI_CODING_AGENT_DIR, so the default applies.
		//
		// Provider/auth (P4-7 — pi, Otavio 03/12: pi instead of
		// claude/anthropic): mkrootfs.sh bakes the openrouter provider
		// (models.json provider openrouter + zai fallback; settings.json
		// defaultProvider openrouter, defaultModel
		// deepseek/deepseek-v4.1-flash-1017 — the 11/12 switch off
		// nvidia/nemotron-3.5-lightning:free, which OpenRouter 429s on the
		// free daily quota). The keys here are PLACEHOLDERS: pi sends them
		// as the Authorization header and the egress proxy replaces them
		// host-side (rule credential_ref ZAI / OPENROUTER →
		// MAQUINISTA_EGRESS_CRED_*), so no real key ever enters the VM.
		// Spawn merges Env into the guest env caller-wins.
		//
		// MAQ-515 approval policy (the YOLO posture, matching claude's
		// --dangerously-skip-permissions): pi has no built-in approval
		// prompt/flag — its TUI approvals come from extensions via
		// ctx.ui.confirm/select, and an unanswered one wedges the leg until
		// the watchdog freezes it. --no-extensions disables extension
		// discovery (including any repo .pi/settings.json packages), so no
		// approval gate can block the guest. The one extension we still
		// need, MAQ-495's read-discipline, is loaded explicitly; explicit
		// -e paths work with --no-extensions (verified pi 0.73.1 --help).
		Name:   "pi",
		Binary: "pi",
		Args: []string{
			"--no-extensions",
			"--extension", "/root/.pi/agent/extensions/read-discipline.ts",
		},
		Env: map[string]string{
			"ZAI_API_KEY":        "sandbox-egress-placeholder",
			"OPENROUTER_API_KEY": "sandbox-egress-placeholder",
		},
		TranscriptGlob: "~/.pi/agent/sessions/*/*.jsonl",
	},
	"opencode": {
		// opencode has no JSONL transcript: its conversation lives in
		// ~/.local/share/opencode/opencode.db (SQLite —
		// internal/monitor/source_opencode.go), so there is nothing for the
		// follow channel to stream yet. Mirroring opencode needs a guest-side
		// export or a different channel; not built in P4.
		Name:   "opencode",
		Binary: "opencode",
	},
	"generic": {
		// Bare interactive shell: a VM session with no runner profile —
		// debugging, hand proofs, anything the operator drives by keys.
		Name:   "generic",
		Binary: "sh",
		Args:   []string{"-i"},
	},
	"brisar-bridge": {
		// ADR-0014 P1/P3: the Brisar tenant-brain bridge. The tmux path
		// (P1) never consults this table — the host command line comes
		// from internal/runner's BridgeRunner. The profile exists for the
		// P3 microVM ladder: the guest IS the isolation, so the profile
		// sets BRISAR_SANDBOX_ISOLATED=1, which is exactly the flip that
		// unlocks external tenants (the bridge refuses them unisolated —
		// internal/brisar.ErrExternalTenantUnisolated). The rootfs bakes
		// the binary when P3 lands (mkrootfs.sh); until then a VM spawn of
		// this runner fails visibly at guest boot instead of silently
		// running an external tenant on tmux.
		Name:           "brisar-bridge",
		Binary:         "brisar-bridge",
		Args:           []string{"--serve"},
		Env:            map[string]string{"BRISAR_SANDBOX_ISOLATED": "1"},
		TranscriptGlob: "~/.brisar-bridge/transcripts/*.jsonl",
	},
}

// Lookup returns the profile for name, or an error for a runner without a
// sandbox profile (unknown names, or a missing RUNNER_TYPE env).
func Lookup(name string) (Profile, error) {
	p, ok := profiles[name]
	if !ok {
		return Profile{}, fmt.Errorf("sandbox/runner: unknown runner %q (known: %s)", name, strings.Join(Names(), ", "))
	}
	return p, nil
}

// Names lists the profiled runners, sorted.
func Names() []string {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Command renders the profile as the shell line the guest runs: binary plus
// static args, space-joined. Profile args are trusted static flag words —
// no shell quoting is applied (dynamic values like souls and resume ids
// belong to the caller's env/args, not to this table).
func (p Profile) Command() string {
	if len(p.Args) == 0 {
		return p.Binary
	}
	return p.Binary + " " + strings.Join(p.Args, " ")
}
