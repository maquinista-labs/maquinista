package brisar

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

// The serve loop implements the runner contract verb: `brisar-bridge
// --serve`. Two shapes share this file's core:
//
//   - REPL (the pane process): one turn per stdin line. The sidecar
//     drives the inbox text into the pane via tmux send-keys + Enter;
//     the bridge reads the line, calls the brain, prints the reply, and
//     appends the synthetic transcript turn. Exit 0 on stdin EOF.
//   - One-shot (scripting/tests): the prompt rides argv; one turn, print
//     the reply, exit 0.
//
// The reply goes to stdout and NOTHING else does — pane scrapers and
// shell callers must be able to slice the answer cleanly. Diagnostics go
// to stderr.

// Banner is printed once when the REPL starts. The exact string is load
// bearing: agentspawn.WaitForReady matches "brisar-bridge ready" as the
// pane's readiness marker (the ❯/"bypass permissions" markers belong to
// the TUI runners and never appear here).
func Banner(cfg Config) string {
	return fmt.Sprintf("brisar-bridge ready (tenant=%s agent=%s brain=%s)",
		cfg.TenantID, cfg.AgentID, cfg.Brain)
}

// Turn drives one prompt through the brain + transcript. Returns the
// reply text that was printed. On brain failure the error is returned;
// the REPL records the honest refusal line before surfacing it.
func Turn(ctx context.Context, brain Brain, w *TranscriptWriter, prompt string) (string, error) {
	if err := w.Start(); err != nil {
		return "", err
	}
	if err := w.RecordSystem("brisar-bridge synthetic turn (ADR-0014 P1; persona = Brisar published snapshot)"); err != nil {
		return "", err
	}
	if err := w.RecordUser(prompt); err != nil {
		return "", err
	}

	start := time.Now()
	rep, err := brain.Reply(ctx, TurnRequest{TenantID: w.tenantID, AgentID: w.agentID, Text: prompt})
	brainMS := time.Since(start).Milliseconds()
	if err != nil {
		// Honest refusal: the turn closes with a line that names the rule,
		// so the outbox sees a close instead of a freeze (failure doctrine:
		// every path has a way back — the way back is visible text).
		text := "[brisar-bridge] brain call failed: " + err.Error()
		_ = w.RecordAssistant(text, TurnReply{}, brainMS, true)
		return "", err
	}
	if err := w.RecordAssistant(rep.Text, rep, brainMS, false); err != nil {
		return "", err
	}
	return rep.Text, nil
}

// RunREPL reads prompts from in, one turn per line, until EOF. Empty
// lines are skipped (send-keys sometimes lands a bare Enter). Returns
// the number of turns driven.
func RunREPL(ctx context.Context, brain Brain, w *TranscriptWriter, in io.Reader, out, errw io.Writer) (int, error) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<20) // 1MB — claude/pi sources use the same bound
	turns := 0
	for sc.Scan() {
		if ctx.Err() != nil {
			return turns, ctx.Err()
		}
		prompt := strings.TrimSpace(sc.Text())
		if prompt == "" {
			continue
		}
		reply, err := Turn(ctx, brain, w, prompt)
		if err != nil {
			// The refusal line is already in the transcript; surface the
			// failure on stderr and keep serving — a transient brain
			// outage must not take the pane down (queue holds via the
			// inbox table, never the notification).
			fmt.Fprintln(errw, "brisar-bridge:", err)
			fmt.Fprintln(out, "[brisar-bridge] brain call failed; see stderr — the turn closed with a refusal entry")
			continue
		}
		fmt.Fprintln(out, reply)
		turns++
	}
	if err := sc.Err(); err != nil {
		return turns, fmt.Errorf("brisar-bridge: stdin: %w", err)
	}
	return turns, nil
}
