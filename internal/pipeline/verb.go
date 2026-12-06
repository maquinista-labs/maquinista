package pipeline

// Completion-verb reachability (MAQ-94). The pipeline's completion route is
// a real script — scripts/maquinista-done inside the task's repo-checkout
// worktree — but prompts and nudges historically named the BARE command
// name. When the agent's shell could not resolve it (PATH missing the
// worktree's scripts/ dir), the verb was emitted as message text and the
// round stalled until a nudge or a human noticed (the 06/12 fixer stall on
// task e4202261, PR #83).
//
// Two independent legs fix it without touching the verb protocol
// (ADR-0008 stays):
//
//   - Spawn-side (internal/agentspawn): the pane env carries the worktree's
//     scripts/ dir on PATH, so the bare form runs from the first shell.
//   - Prompt-side (this file): every prompt/nudge that names the verb
//     resolves the ABSOLUTE path from the task's worktree and names that,
//     so even a PATH mishap cannot stall a round. When the worktree is
//     empty or the script is absent (foreign repos under ADR-0016), the
//     bare name is the honest fallback — runnability there is the spawn
//     leg's job (MAQUINISTA_SCRIPTS_DIR).

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// DoneScriptRel is the completion verb's location inside a repo checkout.
const DoneScriptRel = "scripts/maquinista-done"

// TaskDoneScript returns the absolute path of the completion-verb script in
// the given worktree, or "" when the worktree is empty or the script is
// absent (a foreign repo checkout — the prompt then falls back to the bare
// verb name). The existence check is the honesty guard: an absolute path
// pointing at nothing would send the agent hunting, the exact failure this
// exists to prevent.
func TaskDoneScript(worktree string) string {
	wt := strings.TrimSpace(worktree)
	if wt == "" {
		return ""
	}
	p := filepath.Join(wt, filepath.FromSlash(DoneScriptRel))
	if st, err := os.Stat(p); err != nil || st.IsDir() {
		return ""
	}
	return p
}

// taskDoneScript resolves the completion-verb path for a task row from its
// worktree_path. Best effort by contract: any read failure or empty path
// returns "" and callers render the bare verb name.
func taskDoneScript(ctx context.Context, q queryRow, taskID string) string {
	var wt *string
	if err := q.QueryRow(ctx,
		`SELECT worktree_path FROM tasks WHERE id = $1`, taskID).Scan(&wt); err != nil {
		return ""
	}
	if wt == nil {
		return ""
	}
	return TaskDoneScript(*wt)
}

// doneVerb returns the completion-verb invocation a prompt should name for
// the task: the absolute script path when the worktree carries it, the bare
// command name otherwise (which the spawn-side PATH injection makes
// runnable in the agent's shell).
func doneVerb(ctx context.Context, q queryRow, taskID string) string {
	if p := taskDoneScript(ctx, q, taskID); p != "" {
		return p
	}
	return "maquinista-done"
}
