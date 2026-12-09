package tmux

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Window represents a tmux window.
type Window struct {
	ID   string // e.g. "@12"
	Name string
	CWD  string
}

// SessionExists checks if a tmux session with the EXACT name exists.
//
// tmux resolves -t targets with fnmatch(3): `has-session -t maquinista`
// also matches `maquinista-e2e`. A deployment whose configured name is a
// prefix of another live session (production `maquinista` vs the e2e
// harness's `maquinista-e2e` on the shared default socket) would adopt
// the foreign session: EnsureSession never created the real one and every
// spawned pane landed inside it (07/12 incident MAQ-270 — production
// panes homed in the e2e session, one `kill-session` away from a
// cross-deployment massacre via runOrchestratorStop). Existence is
// therefore compared exactly; targeting by the configured name stays
// safe because tmux prefers the exact match once it exists.
func SessionExists(name string) bool {
	out, err := exec.Command("tmux", "list-sessions", "-F", "#{session_name}").Output()
	if err != nil {
		return false // no server or no sessions at all
	}
	for _, s := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(s) == name {
			return true
		}
	}
	return false
}

// InitWindowName is the name given to the placeholder window created by EnsureSession.
const InitWindowName = "_init"

// EnsureSession creates a tmux session if it doesn't exist.
// The initial placeholder window is named "_init" so the window picker can skip it.
func EnsureSession(name string) error {
	if SessionExists(name) {
		return nil
	}
	cmd := exec.Command("tmux", "new-session", "-d", "-s", name, "-n", InitWindowName)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("creating session %s: %s: %w", name, string(out), err)
	}
	return nil
}

// ListWindows returns all windows in a session.
func ListWindows(session string) ([]Window, error) {
	cmd := exec.Command("tmux", "list-windows", "-t", session,
		"-F", "#{window_id}\t#{window_name}\t#{pane_current_path}")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing windows in %s: %w", session, err)
	}

	var windows []Window
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		windows = append(windows, Window{
			ID:   parts[0],
			Name: parts[1],
			CWD:  parts[2],
		})
	}
	return windows, nil
}

// NewWindow creates a new window, sets env vars, and starts the Claude command.
// Returns the window ID. Env injection is load-bearing and loud: a dropped
// export means the runner starts without AGENT_ID/DATABASE_URL, the hook
// never fires, and the row becomes a live black hole the doctor can only
// mourn (MAQ-286) — so a failed export kills the fresh window and fails
// the spawn, which DispatchOne reverts to a clean task retry.
func NewWindow(session, name, dir, claudeCmd string, env map[string]string) (string, error) {
	args := []string{"new-window", "-t", session, "-n", name, "-c", dir, "-P", "-F", "#{window_id}"}
	cmd := exec.Command("tmux", args...)
	cmdEnv := os.Environ()
	for k, v := range env {
		cmdEnv = append(cmdEnv, k+"="+v)
	}
	cmd.Env = cmdEnv

	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("creating window %s in %s: %w", name, session, err)
	}
	windowID := strings.TrimSpace(string(out))

	// Set environment variables inside the tmux window. Errors are fatal:
	// the runner launched below depends on these exports, and a silently
	// skipped one produced the MAQ-286 unregistered-session incident
	// (live row, empty session_id, zero outbox — visible only to the
	// doctor). Fail the spawn instead; the caller requeues the task.
	target := session + ":" + windowID
	for k, v := range env {
		expanded := os.ExpandEnv(v)
		setEnvCmd := exec.Command("tmux", "set-environment", "-t", target, k, expanded)
		if out, err := setEnvCmd.CombinedOutput(); err != nil {
			killWindowQuietly(target)
			return "", fmt.Errorf("set-environment %s in %s: %s: %w", k, target, strings.TrimSpace(string(out)), err)
		}
		setCmd := exec.Command("tmux", "send-keys", "-t", target,
			fmt.Sprintf("export %s=%q", k, expanded), "Enter")
		if err := setCmd.Run(); err != nil {
			killWindowQuietly(target)
			return "", fmt.Errorf("send export %s to %s: %w", k, target, err)
		}
	}

	// Start Claude (or other agent command)
	if claudeCmd != "" {
		time.Sleep(200 * time.Millisecond)
		startCmd := exec.Command("tmux", "send-keys", "-t", target, claudeCmd, "Enter")
		if err := startCmd.Run(); err != nil {
			return windowID, fmt.Errorf("starting command in %s: %w", windowID, err)
		}
	}

	return windowID, nil
}

// killWindowQuietly removes a half-provisioned window during spawn failure
// cleanup: a bare shell pane without its env must not linger — the doctor
// would read it as an unregistered black hole. Best effort by design; the
// original injection error is the one that matters.
func killWindowQuietly(target string) {
	_ = exec.Command("tmux", "kill-window", "-t", target).Run()
}

// NewWindowWithDir creates a new window starting in the given directory.
// Simpler variant that doesn't start a command or return a window ID.
func NewWindowWithDir(session, name, dir string, env map[string]string) error {
	args := []string{"new-window", "-t", session, "-n", name, "-c", dir}
	cmd := exec.Command("tmux", args...)

	cmdEnv := os.Environ()
	for k, v := range env {
		cmdEnv = append(cmdEnv, k+"="+v)
	}
	cmd.Env = cmdEnv

	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("creating window %s:%s in %s: %s: %w", session, name, dir, string(out), err)
	}

	target := session + ":" + name
	for k, v := range env {
		expanded := os.ExpandEnv(v)
		setEnvCmd := exec.Command("tmux", "set-environment", "-t", target, k, expanded)
		_ = setEnvCmd.Run()
		setCmd := exec.Command("tmux", "send-keys", "-t", target,
			fmt.Sprintf("export %s=%q", k, expanded), "Enter")
		_ = setCmd.Run()
	}

	return nil
}

// WindowExists checks if a window exists in the given session.
func WindowExists(session, window string) bool {
	target := session + ":" + window
	return exec.Command("tmux", "select-window", "-t", target).Run() == nil
}

// WindowNameExists reports whether a window whose NAME equals name exists
// in the session (MAQ-38). Window ids (@N) are reused across tmux server
// restarts, so id-based lookups cannot answer "does a pane for this agent
// exist" — names can: every maquinista pane is created with -n <agentID>
// and agent ids are never reused (the mint checks the agents table). The
// freeze arms use this to tell a frozen worker from a spawn failure, and
// to refuse killing a stale window binding that a younger pane now owns.
func WindowNameExists(session, name string) bool {
	windows, err := ListWindows(session)
	if err != nil {
		return false
	}
	for _, w := range windows {
		if w.Name == name {
			return true
		}
	}
	return false
}

// SendKeys sends literal text to a tmux window (no implicit Enter).
func SendKeys(session, windowID, keys string) error {
	target := session + ":" + windowID
	cmd := exec.Command("tmux", "send-keys", "-t", target, "-l", keys)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("send-keys to %s: %s: %w", target, string(out), err)
	}
	return nil
}

// SendEnter sends the Enter key to a tmux window.
func SendEnter(session, windowID string) error {
	target := session + ":" + windowID
	cmd := exec.Command("tmux", "send-keys", "-t", target, "Enter")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("send-enter to %s: %s: %w", target, string(out), err)
	}
	return nil
}

// SendKeysWithDelay sends text, waits delayMs, then sends Enter.
func SendKeysWithDelay(session, windowID, text string, delayMs int) error {
	if err := SendKeys(session, windowID, text); err != nil {
		return err
	}
	time.Sleep(time.Duration(delayMs) * time.Millisecond)
	return SendEnter(session, windowID)
}

// SendSpecialKey sends a named key (e.g., "Escape", "Up", "Down") to a tmux window.
func SendSpecialKey(session, windowID, key string) error {
	target := session + ":" + windowID
	cmd := exec.Command("tmux", "send-keys", "-t", target, key)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("send-key %s to %s: %s: %w", key, target, string(out), err)
	}
	return nil
}

// CapturePane captures visible pane content.
// If withAnsi is true, includes ANSI escape codes (-e flag) for screenshot rendering.
func CapturePane(session, windowID string, withAnsi bool) (string, error) {
	target := session + ":" + windowID
	args := []string{"capture-pane", "-t", target, "-p"}
	if withAnsi {
		args = append(args, "-e")
	}
	cmd := exec.Command("tmux", args...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("capturing pane %s: %w", target, err)
	}
	return string(out), nil
}

// CapturePaneLines captures the last N lines from a tmux pane.
func CapturePaneLines(session, window string, lines int) (string, error) {
	target := session + ":" + window
	start := fmt.Sprintf("-%d", lines)
	cmd := exec.Command("tmux", "capture-pane", "-t", target, "-p", "-S", start)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("capturing pane %s: %w", target, err)
	}
	return strings.TrimRight(string(out), "\n"), nil
}

// PaneCurrentCommand reports the pane's foreground command basename
// (tmux's #{pane_current_command}) — the liveness probe behind
// agentspawn's smart readiness (MAQ-299): a pane whose foreground process
// IS the runner is alive even when its TUI text never matched a marker.
func PaneCurrentCommand(session, windowID string) (string, error) {
	return DisplayMessage(session+":"+windowID, "#{pane_current_command}")
}

// IsWindowDead checks if a tmux error indicates the target window/session no longer exists.
func IsWindowDead(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "no such") ||
		strings.Contains(msg, "can't find")
}

// CleanupInitWindow kills the placeholder _init window if it still exists.
func CleanupInitWindow(session string) {
	windows, err := ListWindows(session)
	if err != nil {
		return
	}
	for _, w := range windows {
		if w.Name == InitWindowName {
			_ = KillWindow(session, w.ID)
			return
		}
	}
}

// KillSession kills an entire tmux session and all its windows.
// The `=` prefix disables tmux's fnmatch session matching: a kill is
// destructive and irreversible, so it must never glob onto a session
// whose name merely starts with the requested one (MAQ-270).
func KillSession(session string) error {
	cmd := exec.Command("tmux", "kill-session", "-t", "="+session)
	if out, err := cmd.CombinedOutput(); err != nil {
		wrapped := fmt.Errorf("killing session %s: %s: %w", session, string(out), err)
		if IsWindowDead(wrapped) {
			return nil // session didn't exist
		}
		return wrapped
	}
	return nil
}

// KillWindow kills a tmux window. Returns nil if window doesn't exist.
func KillWindow(session, windowID string) error {
	target := session + ":" + windowID
	cmd := exec.Command("tmux", "kill-window", "-t", target)
	if out, err := cmd.CombinedOutput(); err != nil {
		wrapped := fmt.Errorf("killing window %s: %s: %w", target, string(out), err)
		if IsWindowDead(wrapped) {
			return nil
		}
		return wrapped
	}
	return nil
}

// WaitForReady polls the pane until Claude Code's TUI chrome separator is visible.
func WaitForReady(session, windowID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		text, err := CapturePane(session, windowID, false)
		if err == nil && HasChromeSeparator(text) {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

// HasChromeSeparator reports whether the pane text carries the TUI chrome
// separator ('─'/'━' full-width lines). Exported for agentspawn's
// runnerReady (MAQ-299) so both readiness implementations agree on the
// same marker — pi draws the same separators as Claude (PI-00 probe).
func HasChromeSeparator(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		count := 0
		for _, r := range trimmed {
			if r == '─' || r == '━' {
				count++
			}
		}
		if count >= 20 {
			return true
		}
	}
	return false
}

// DisplayMessage runs tmux display-message and returns the output.
func DisplayMessage(paneID, format string) (string, error) {
	cmd := exec.Command("tmux", "display-message", "-t", paneID, "-p", format)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("display-message for %s: %w", paneID, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// GetWindowID returns the tmux internal window ID (e.g. "@5") for a window
// identified by session and name. Used to build session_map keys for runners
// that lack a SessionStart hook.
func GetWindowID(session, windowName string) (string, error) {
	target := session + ":" + windowName
	return DisplayMessage(target, "#{window_id}")
}

// RenameWindow renames a tmux window.
func RenameWindow(session, windowID, newName string) error {
	target := session + ":" + windowID
	cmd := exec.Command("tmux", "rename-window", "-t", target, newName)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("renaming window %s: %s: %w", target, string(out), err)
	}
	return nil
}

// AttachSession attaches to a tmux session, optionally selecting a window.
// This replaces the current process.
func AttachSession(session, window string) error {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return fmt.Errorf("tmux not found: %w", err)
	}

	if window != "" {
		target := session + ":" + window
		exec.Command("tmux", "select-window", "-t", target).Run()
	}

	args := []string{"tmux", "attach-session", "-t", session}
	return syscall.Exec(tmuxBin, args, os.Environ())
}

// SwitchWindow switches to a window when already inside tmux.
func SwitchWindow(session, window string) error {
	target := session + ":" + window
	cmd := exec.Command("tmux", "select-window", "-t", target)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("switching to window %s: %s: %w", target, string(out), err)
	}
	return nil
}

// InsideTmux returns true if the current process is running inside tmux.
func InsideTmux() bool {
	return os.Getenv("TMUX") != ""
}

// AttachOrSwitch attaches to a session/window or switches if already in tmux.
func AttachOrSwitch(session, window string) error {
	if InsideTmux() {
		return SwitchWindow(session, window)
	}
	return AttachSession(session, window)
}
