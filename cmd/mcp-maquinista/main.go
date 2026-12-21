// mcp-maquinista — thin MCP stdio shim over the maquinista gateway
// (ADR-0015 Option B, shape (a)). Hermes (or any MCP client) gets
// typed tools (mq_ask_agent, mq_send_message, mq_conversation_get,
// mq_conversation_events, mq_decide_task) that are 1:1 wrappers over the
// gateway's REST surface; maquinista stays protocol-pure.
//
// Configuration comes from the environment, never flags, so nothing
// sensitive shows in process listings or shell history:
//
//	MAQUINISTA_URL    gateway base URL (default http://127.0.0.1:8901)
//	MAQUINISTA_TOKEN  mqn_… bearer token (required; kept in memory only)
//
// The token is never printed — not at startup, not on errors. Tool
// failures surface as MCP isError results so the model can react
// without the session dying.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/maquinista-labs/maquinista/internal/mcpshim"
)

func main() {
	baseURL := strings.TrimSpace(os.Getenv("MAQUINISTA_URL"))
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8901"
	}
	token := os.Getenv("MAQUINISTA_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "mcp-maquinista: MAQUINISTA_TOKEN is not set — obtain one with `maquinista gateway token add <name>`")
		os.Exit(2)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	go func() {
		<-sigCh
		cancel()
	}()

	client := mcpshim.NewClient(baseURL, token, 5*time.Minute)
	if err := mcpshim.Run(ctx, client, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "mcp-maquinista:", err)
		os.Exit(1)
	}
}
