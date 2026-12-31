package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/gateway"
	"github.com/maquinista-labs/maquinista/internal/gh"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/transcriptcapture"
	"github.com/spf13/cobra"
)

// gatewayCmd — ADR-0015 v1 external-client HTTP gateway. Two faces:
//
//	maquinista gateway serve            run the HTTP gateway
//	maquinista gateway token add|list|revoke   per-client mqn_ tokens
var gatewayCmd = &cobra.Command{
	Use:   "gateway",
	Short: "HTTP gateway for external clients (ADR-0015)",
	Long: `Thin HTTP surface over the conveyor (agent_inbox/agent_outbox/a2a):
POST /inbox, GET /conversations/{id}[/events], POST /a2a/ask,
POST /decision and /webhooks registration. Auth is per-client mqn_
Bearer tokens with scopes; every request is audited into gateway_audit.
Zero business logic — decisions route into the maquinista's existing
transition arms (ADR-0013 decision 8).`,
}

var gatewayServeAddr string

var gatewayServeCmd = &cobra.Command{
	Use:   "serve",
	Short: "Run the gateway HTTP server",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigCh
			log.Println("gateway: shutdown")
			cancel()
		}()
		cfg := gatewayConfig(pool, gatewayServeAddr)
		cfg.OperatorActions = operatorActionDeps(pool, "dashboard", nil, "", nil)
		log.Printf("gateway: listening on %s", cfg.Addr)
		return gateway.Run(ctx, pool, cfg)
	},
}

var gatewayTokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Manage per-client gateway tokens (mqn_)",
}

var (
	gatewayTokenScopes string
	gatewayTokenAll    bool
)

var gatewayTokenAddCmd = &cobra.Command{
	Use:   "add <client-name>",
	Short: "Mint a token for a client (shown once)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		scopes := gateway.AllScopes
		if !gatewayTokenAll {
			scopes = nil
			for _, s := range splitComma(gatewayTokenScopes) {
				switch s {
				case gateway.ScopeInboxWrite, gateway.ScopeEventsRead,
					gateway.ScopeAskRun, gateway.ScopeWebhooksManage,
					gateway.ScopeDecisionsWrite,
					gateway.ScopeDashboardRead, gateway.ScopeDashboardAct,
					gateway.ScopeTasksRead, gateway.ScopeTasksAct:
					scopes = append(scopes, s)
				default:
					return fmt.Errorf("unknown scope %q (valid: %s, or --all)",
						s, joinComma(gateway.AllScopes))
				}
			}
			if len(scopes) == 0 {
				return fmt.Errorf("no scopes requested — pass --scopes or --all")
			}
		}
		token, id, err := gateway.CreateClient(cmd.Context(), pool, args[0], scopes)
		if err != nil {
			return err
		}
		fmt.Printf("client  %s\nid      %s\nscopes  %s\n\ntoken   %s\n\nGive the token to the client (MAQUINISTA_TOKEN). It is stored\nhashed only — this is the last time the plaintext is visible.\n",
			args[0], id, joinComma(scopes), token)
		return nil
	},
}

var gatewayTokenListCmd = &cobra.Command{
	Use:   "list",
	Short: "List gateway clients (tokens are never shown)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		rows, err := gateway.ListClients(cmd.Context(), pool)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Println("no gateway clients — add one with `gateway token add <name>`")
			return nil
		}
		for _, r := range rows {
			status := "active"
			if r.RevokedAt != nil {
				status = "revoked"
			}
			lastUsed := "never"
			if r.LastUsedAt != nil {
				lastUsed = r.LastUsedAt.Format("2006-01-02 15:04")
			}
			fmt.Printf("%s  %-20s %-8s scopes=%s last_used=%s\n",
				r.ID, r.Name, status, joinComma(r.Scopes), lastUsed)
		}
		return nil
	},
}

var gatewayTokenRevokeCmd = &cobra.Command{
	Use:   "revoke <client-name>",
	Short: "Revoke a client's token (effective immediately)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		ok, err := gateway.RevokeClient(cmd.Context(), pool, args[0])
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("client %q not found or already revoked", args[0])
		}
		fmt.Printf("revoked %s\n", args[0])
		return nil
	},
}

func splitComma(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func joinComma(list []string) string { return strings.Join(list, ",") }

// operatorActionDeps wires the shared MAQ-445 executor to the same
// provider + gh approve/force-approve arms the Telegram path uses. Every
// process that exposes the dashboard task actions (standalone gateway serve
// and the daemon's in-process gateway) calls this so gh-mode approve / force
// merge actually reaches the merge queue instead of failing with a nil runner.
func operatorActionDeps(pool *pgxpool.Pool, surface string, card pipeline.ApprovalCardPoster, sessionName string, killWindow func(string, string) error) pipeline.OperatorActionDeps {
	tCfg := pipeline.FromEnv()
	prov, err := pipeline.NewProvider(tCfg.Provider, tCfg.APIKey, pool)
	if err != nil {
		log.Printf("pipeline: %v", err)
		prov = nil
	}
	mergeCfg := func() pipeline.MergeConfig {
		mCfg := pipeline.MergeConfigFromEnv()
		mCfg.Gh = gh.New()
		mCfg.Card = card
		mCfg.SessionName = sessionName
		mCfg.KillWindow = killWindow
		return mCfg
	}
	approve := func(ctx context.Context, taskID, actor string, force bool) (bool, string, error) {
		note := fmt.Sprintf("approved via %s by %s", surface, actor)
		if force {
			note = fmt.Sprintf("operator confirmed force-merge via %s by %s", surface, actor)
		}
		out, err := pipeline.ApproveRefWithOptions(ctx, pool, mergeCfg(), prov, tCfg.TeamID, taskID, note,
			pipeline.ApproveOptions{
				Action: pipeline.ApproveAcceptHead,
				Actor:  actor,
				Force:  force,
			})
		if err != nil {
			return false, "", err
		}
		return out.Ran || out.Accepted || out.Reround || out.Forced, out.Status, nil
	}
	return pipeline.OperatorActionDeps{
		Approve: func(ctx context.Context, taskID, actor string) (bool, string, error) {
			return approve(ctx, taskID, actor, false)
		},
		ForceApprove: func(ctx context.Context, taskID, actor string) (bool, string, error) {
			return approve(ctx, taskID, actor, true)
		},
	}
}

// runGatewayInProcess starts the gateway inside a running daemon
// (orchestrator) when MAQUINISTA_GATEWAY_LISTEN is set. Empty ⇒ the
// gateway is not started — it stays an explicit, opt-in surface
// (ADR-0015: "a new always-on surface to run and protect").
func runGatewayInProcess(ctx context.Context, p *pgxpool.Pool, addr string, deps pipeline.OperatorActionDeps) {
	if addr == "" || p == nil {
		return
	}
	go func() {
		cfg := gatewayConfig(p, addr)
		cfg.OperatorActions = deps
		log.Printf("gateway: listening on %s", cfg.Addr)
		if err := gateway.Run(ctx, p, cfg); err != nil && ctx.Err() == nil {
			log.Printf("gateway: %v", err)
		}
	}()
}

// gatewayConfig layers the process environment over the defaults. The
// identity secret is a separate shared key: the router signs the verified
// operator identity with it, so holding an mqn_ token alone cannot forge an
// audit identity.
//
// The sandbox provider is optional: gateway serve is a useful surface even
// when .env is incomplete. Without it, dashRespawn still flips the row to
// provisioning but cannot tear down a live VM leg first (MAQ-463); the log
// line names the degraded path.
func gatewayConfig(pool *pgxpool.Pool, addr string) gateway.Config {
	cfg := gateway.DefaultConfig(addr)
	cfg.IdentitySecret = strings.TrimSpace(os.Getenv("MAQUINISTA_GATEWAY_IDENTITY_SECRET"))
	mainCfg, err := config.Load()
	if err != nil {
		log.Printf("gateway: config load failed, respawn will skip substrate teardown: %v", err)
		return cfg
	}
	// ADR-0032: stop/archive transitions capture the host-side transcript
	// before the leg is torn down. Flag-off makes the hook a no-op.
	cfg.TranscriptCapture = func(ctx context.Context, agentID, reason string) error {
		return transcriptcapture.CaptureAgent(ctx, mainCfg, pool, agentID, reason)
	}
	prov, perr := sandboxProvider(mainCfg, pool)
	if perr != nil {
		log.Printf("gateway: sandbox provider unavailable, respawn will skip substrate teardown: %v", perr)
		return cfg
	}
	cfg.KillLeg = func(agentID, windowID string) error {
		return teardownAgentLeg(prov, mainCfg.TmuxSessionName, agentID, windowID)
	}
	return cfg
}

func init() {
	gatewayCmd.AddCommand(gatewayServeCmd, gatewayTokenCmd)
	gatewayTokenCmd.AddCommand(gatewayTokenAddCmd, gatewayTokenListCmd, gatewayTokenRevokeCmd)
	gatewayServeCmd.Flags().StringVar(&gatewayServeAddr, "addr", ":8901", "listen address")
	gatewayTokenAddCmd.Flags().StringVar(&gatewayTokenScopes, "scopes",
		"inbox:write,events:read,ask:run", "comma-separated scopes")
	gatewayTokenAddCmd.Flags().BoolVar(&gatewayTokenAll, "all", false, "grant all scopes (incl. webhooks:manage, decisions:write and dashboard:read/act)")
	rootCmd.AddCommand(gatewayCmd)
}
