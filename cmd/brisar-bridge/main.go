// brisar-bridge — the Brisar tenant-brain runner (ADR-0014 P1).
//
// The bridge is the only new moving part the Brisar integration adds to
// the maquinista conveyor. It lives in a tmux pane like any other runner
// (runner_type='brisar-bridge'), receives the turn, calls the tenant
// brain (the published snapshot via Brisar's API), prints the reply, and
// writes a synthetic system/user/assistant transcript per turn so the
// monitor and outbox extraction work unmodified.
//
// Modes:
//
//	brisar-bridge --serve            REPL: one turn per stdin line (the pane process)
//	brisar-bridge --serve "prompt"   one-shot: single turn, print reply, exit 0
//	brisar-bridge --check            resolve config, run the P3 isolation guard, report
//
// Environment:
//
//	BRISAR_API_URL            Brisar brain endpoint (brain=http; POST <url>/v1/turn)
//	BRISAR_API_TOKEN          tenant bearer token — never logged, never in transcripts
//	BRISAR_TENANT_ID          tenant id (rides meta.tenant_id; P2 stamps every event)
//	BRISAR_TENANT_KIND        internal | external (P3 gate: external needs the microVM)
//	BRISAR_TRANSCRIPT_DIR     transcript root (default ~/.brisar-bridge/transcripts)
//	BRISAR_WINDOW             Brisar-side history window hint (default 20)
//	BRISAR_BRAIN_TIMEOUT      per-call timeout (default 120s)
//	BRISAR_BRAIN              http | echo (echo = deterministic dev seam)
//	BRISAR_ECHO_DELAY_MS      echo-brain latency simulation
//	BRISAR_SANDBOX_ISOLATED   1 inside the P3 guest — flips the external-tenant gate
//	AGENT_ID                  injected by the spawner; maps the tenant persona
//
// The binary is stdlib-only on purpose: it is the candidate guest binary
// for the P3 microVM, which builds CGO_ENABLED=0 against an Alpine rootfs.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/maquinista-labs/maquinista/internal/brisar"
)

const version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	args := os.Args[1:]
	serve := false
	var prompt string
	var hasPrompt bool
	check := false
	showVersion := false
	for _, a := range args {
		switch {
		case a == "--serve":
			serve = true
		case a == "--check":
			check = true
		case a == "--version" || a == "-v":
			showVersion = true
		case a == "-h" || a == "--help":
			fmt.Print(usage)
			return 0
		default:
			if !hasPrompt {
				prompt = a
				hasPrompt = true
			}
		}
	}
	if showVersion {
		fmt.Println("brisar-bridge", version)
		return 0
	}

	cfg := brisar.ConfigFromOSEnv()
	if check {
		return runCheck(cfg)
	}
	if !serve {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}

	// Identity is not optional: the bridge maps agent→persona through
	// AGENT_ID and stamps tenant on every request.
	if cfg.AgentID == "" {
		fmt.Fprintln(os.Stderr, "brisar-bridge: AGENT_ID is not set (the spawner injects it; export it for hand runs)")
		return 2
	}
	if cfg.TenantID == "" {
		fmt.Fprintln(os.Stderr, "brisar-bridge: BRISAR_TENANT_ID is not set (P2 will carry it on every envelope event; today it rides the API call)")
		return 2
	}

	// P3 gate: external tenants wait for the microVM. Enforced here,
	// inside the bridge, so no spawn path can route around it.
	if err := brisar.CheckIsolation(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}

	brain, err := brisar.BrainFromConfig(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	w, err := brisar.NewTranscriptWriter(cfg.TransDir, cfg.AgentID, cfg.TenantID)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if hasPrompt {
		// One-shot: prompt from argv, reply to stdout, exit 0 on success.
		reply, err := brisar.Turn(ctx, brain, w, prompt)
		if err != nil {
			fmt.Fprintln(os.Stderr, "brisar-bridge:", err)
			return 1
		}
		fmt.Println(reply)
		return 0
	}

	// REPL: the pane process. Banner first — agentspawn.WaitForReady
	// matches "brisar-bridge ready".
	fmt.Fprintln(os.Stderr, brisar.Banner(cfg))
	_, err = brisar.RunREPL(ctx, brain, w, os.Stdin, os.Stdout, os.Stderr)
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// runCheck resolves and prints the configuration (token masked), runs the
// P3 isolation guard, and reports whether the brain is constructible.
// Exit 0 = ready to serve.
func runCheck(cfg brisar.Config) int {
	token := "none"
	if cfg.APIToken != "" {
		token = fmt.Sprintf("set (%d chars)", len(cfg.APIToken))
	}
	fmt.Printf("brisar-bridge check\n")
	fmt.Printf("  brain:           %s\n", cfg.Brain)
	fmt.Printf("  api url:         %s\n", orNone(cfg.APIURL))
	fmt.Printf("  api token:       %s\n", token)
	fmt.Printf("  tenant:          %s (%s)\n", orNone(cfg.TenantID), cfg.TenantKnd)
	fmt.Printf("  agent:           %s\n", orNone(cfg.AgentID))
	fmt.Printf("  transcript dir:  %s\n", cfg.TransDir)
	fmt.Printf("  window:          %d (Brisar-side)\n", cfg.Window)
	fmt.Printf("  timeout:         %s\n", cfg.Timeout)
	fmt.Printf("  isolated:        %v\n", cfg.Isolated)

	if err := brisar.CheckIsolation(cfg); err != nil {
		fmt.Printf("  p3 gate:         TRIPPED (%v)\n", err)
		return 3
	}
	fmt.Printf("  p3 gate:         pass\n")
	if _, err := brisar.BrainFromConfig(cfg); err != nil {
		fmt.Printf("  brain:           NOT READY (%v)\n", err)
		return 2
	}
	fmt.Printf("  brain:           ready\n")
	return 0
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

const usage = `brisar-bridge — Brisar tenant-brain runner (ADR-0014 P1)

Usage:
  brisar-bridge --serve            REPL: one turn per stdin line (pane process)
  brisar-bridge --serve "prompt"   one-shot turn, reply on stdout, exit 0
  brisar-bridge --check            resolve config + P3 gate, report readiness

Environment: BRISAR_API_URL, BRISAR_API_TOKEN, BRISAR_TENANT_ID,
BRISAR_TENANT_KIND (internal|external), BRISAR_TRANSCRIPT_DIR,
BRISAR_WINDOW, BRISAR_BRAIN_TIMEOUT, BRISAR_BRAIN (http|echo),
BRISAR_ECHO_DELAY_MS, BRISAR_SANDBOX_ISOLATED, AGENT_ID.
`
