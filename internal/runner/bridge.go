package runner

import (
	"fmt"
	"os/exec"

	"github.com/maquinista-labs/maquinista/internal/monitor"
)

// BridgeRunner implements AgentRunner for the brisar-bridge CLI
// (ADR-0014 P1 — Brisar tenant personas as maquinista agents).
//
// The bridge is NOT a TUI: its pane process is `brisar-bridge --serve`, a
// REPL that reads one turn per line (the sidecar's send-keys drive) and
// prints the reply. The persona never rides the command line — it lives
// in Brisar's published snapshot and is fetched by the brain call per
// turn (identity invariant: there is no second copy of the persona).
// That is why LaunchCommand deliberately has no --system-prompt arm and
// why the soul-injection switch in agentspawn.ResolveRunnerCmd (claude
// family only) is already correct for this runner.
//
// Session semantics: the bridge is sessionless. The synthetic transcript
// is rotated per pane epoch by the bridge itself, so reconcile keeps no
// resume id (agents.session_id is backfilled by the BridgeSource purely
// for bookkeeping). History lives Brisar-side, keyed by tenant+agent.
type BridgeRunner struct{}

func init() {
	Register("brisar-bridge", &BridgeRunner{})
}

func (b *BridgeRunner) Name() string { return "brisar-bridge" }

// LaunchCommand is the pane process. Banner "brisar-bridge ready" is the
// readiness marker (see agentspawn.runnerReady).
func (b *BridgeRunner) LaunchCommand(cfg Config) string {
	return "brisar-bridge --serve"
}

// InteractiveCommand runs a single turn through the brain — the
// bridge's native one-shot shape, no prompt-escaping theater beyond
// double quotes (the prompt is a tenant's social message, not shell code;
// embedded quotes are escaped, newlines are the caller's problem and
// arrive as separate lines in a pane).
func (b *BridgeRunner) InteractiveCommand(prompt string, cfg Config) string {
	return fmt.Sprintf("brisar-bridge --serve %q", prompt)
}

// PlannerCommand reuses the one-shot turn with the file contents — the
// bridge has no planner mode; persona work belongs to Brisar's editor.
func (b *BridgeRunner) PlannerCommand(systemPromptPath string, cfg Config) string {
	return b.InteractiveCommand(fmt.Sprintf("$(cat %s)", systemPromptPath), cfg)
}

func (b *BridgeRunner) DetectInstallation() bool {
	_, err := exec.LookPath("brisar-bridge")
	return err == nil
}

// EnvOverrides returns nothing: the bridge reads its BRISAR_* config from
// the daemon environment (tmux panes inherit it), and AGENT_ID /
// RUNNER_TYPE / DATABASE_URL are injected by the spawner. The tenant
// token is an operator secret — never our business to copy around.
func (b *BridgeRunner) EnvOverrides() map[string]string { return map[string]string{} }

// HasSessionHook is false: no hook writes session_map rows. The
// BridgeSource backfills agents.session_id from the transcript header —
// the same hookless path as pi/opencode, but deterministic (the
// transcript path derives from agents.id, no mtime races).
func (b *BridgeRunner) HasSessionHook() bool { return false }

// MonitorProfile is empty: the pane shows plain REPL text — no spinner
// runes, no chrome separators, no interactive screens. Nil runes/patterns
// make every helper "never match", so panes flow through unparsed (the
// exact shape PiProfile started with; see OC-06 for the rationale).
func (b *BridgeRunner) MonitorProfile() monitor.MonitorProfile { return monitor.MonitorProfile{} }
