package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

type Config struct {
	// Telegram settings
	TelegramBotToken string
	AllowedUsers     []int64
	AllowedGroups    []int64
	QueueTopicID     int64
	ApprovalsTopicID int64

	// UserRepos maps a Telegram user id to the repo roots they may drive
	// (MAQ-45, ADR-0009 F0). Parsed from USER_REPOS as comma-separated
	// <userID>:<repoRoot> pairs; a user may appear in several pairs to
	// grant multiple repos. Users without an entry are unrestricted — the
	// pre-MAQ-45 single-operator behavior. Consulted by the routing
	// ladder before any spawn or owner-binding write.
	UserRepos map[int64][]string

	// Directories and sessions
	MaquinistaDir   string
	SandboxDir      string
	TmuxSessionName string
	SandboxBackend  string

	// P4 firecracker backend: guest image assets + per-VM runtime state.
	// Empty ⇒ defaults under $HOME (sandbox-assets / sandbox-run) — never
	// /tmp (plan gate 8: VM state must survive tmpfiles cleanup).
	SandboxAssetsDir string
	SandboxRunDir    string
	// WorkspaceTmpDir is the root for throwaway pipeline trees (merge-gate
	// clone, merge-up worktree) — ADR-0022 L2. Empty ⇒ MAQUINISTA_WORKSPACE_TMP_DIR
	// → os.TempDir(). Created 0700 at Load.
	WorkspaceTmpDir string

	// Agent settings
	ClaudeCommand string

	// Monitor
	MonitorPollInterval float64

	// Telegram long-poll timeout in seconds (MAQUINISTA_TELEGRAM_POLL,
	// default 30). P4 E2E: tests drop this to ~5s so ctrl messages posted
	// to the control topic surface without waiting out a full 30s poll.
	TelegramPollSec int

	// Master switch for the bot's getUpdates loop (MAQUINISTA_TELEGRAM_POLLING,
	// default on; "0"/"false"/"off"/"no" disables). Off = dispatcher-only mode:
	// relay + dispatcher keep delivering to Telegram, but no poller runs, so a
	// second isolated daemon (P4 E2E) may share the same bot token's poll with
	// production without 409-conflicting it.
	TelegramPolling bool

	// CLI binary path (for bridge)
	MaquinistaBin string

	// Database
	DatabaseURL string

	// Scripts
	ScriptsDir string

	// Project defaults
	DefaultProject    string
	PlannerPromptPath string

	// Default agent runner — valid values listed by runner.Names(). Unset in
	// the environment it reads "pi" (the house default); startup then degrades
	// to an installed runner via runner.ResolveDefault.
	DefaultRunner string

	// DefaultRunnerExplicit is true when MAQUINISTA_DEFAULT_RUNNER was set, i.e.
	// the operator chose this runner and resolution must not substitute another.
	DefaultRunnerExplicit bool

	// DefaultAgent is the agent id auto-spawned by `maquinista start` when
	// no agent with that id is already registered. The spawned tmux window
	// exports AGENT_ID=<DefaultAgent> so the SessionStart hook upserts the
	// agents row. Configured via MAQUINISTA_DEFAULT_AGENT; defaults to
	// "maquinista" if unset. Override on the command line with --agent.
	DefaultAgent string

	// DefaultAgentCWD is the directory the auto-spawned default agent
	// starts in. Configured via MAQUINISTA_DEFAULT_CWD; defaults to the
	// user's home dir when unset. Override with --agent-cwd.
	DefaultAgentCWD string

	// Feature flags (see plans/archive/maquinista-v2-implementation.md §"Feature flags").
	// MailboxOutbound enables shadow-mode writes from the monitor into
	// agent_outbox — the existing Telegram path continues to run so traffic
	// is unaffected. Toggled by MAILBOX_OUTBOUND=1.
	MailboxOutbound bool

	// MailboxInboundTopics is the set of Telegram thread_ids for which
	// inbound user messages route through agent_inbox instead of calling
	// tmux.SendKeysWithDelay directly. Value "*" enables the flag for every
	// topic. Empty list leaves the legacy path untouched.
	// Configured via MAILBOX_INBOUND_TOPICS (comma-separated, or "*").
	MailboxInboundTopics []string

	// MailboxDispatcher flips the Telegram dispatcher from shadow mode (DB
	// rows flow but SendMessage is skipped) to live mode. Shadow mode is
	// the default during the task-1.7 ↔ task-1.8 rollout so channel_deliveries
	// accumulate without double-sending alongside the legacy Telegram path.
	// Configured via MAILBOX_DISPATCHER=1.
	MailboxDispatcher bool

	// MaxAgentsPerUser caps how many live (running/working/idle/spawning)
	// agents a single user may own at once. Enforced at tier-3 spawn time:
	// a spawn that would push the user past the cap is rejected with a
	// readable message. Reuse of an already-live topic agent is never
	// blocked. Cheap runaway guard until real quotas — not a billing or
	// metering system. Configured via MAQUINISTA_MAX_AGENTS_PER_USER;
	// defaults to 2.
	MaxAgentsPerUser int

	// GatewayListen is the address the ADR-0015 external-client HTTP
	// gateway binds when running inside the orchestrator daemon (see
	// internal/gateway). Empty (the default) means the gateway does not
	// start — it is an explicit, opt-in surface. Configure via
	// MAQUINISTA_GATEWAY_LISTEN (e.g. "127.0.0.1:8901"); tokens are
	// managed with `maquinista gateway token add|list|revoke`.
	GatewayListen string

	// Dashboard is the configuration for `maquinista dashboard`. See
	// plans/active/dashboard.md.
	Dashboard DashboardConfig
}

// DashboardConfig configures the supervised Next.js dashboard. All
// fields are optional; sane defaults are applied at Load time.
type DashboardConfig struct {
	// Listen is the host:port the dashboard binds to. Default
	// "127.0.0.1:8900"; set MAQUINISTA_DASHBOARD_LISTEN to override.
	Listen string
	// AuthMode selects one of "none", "password", or "telegram".
	// Default "password" (requires login); set
	// MAQUINISTA_DASHBOARD_AUTH=none to disable the auth gate for
	// loopback-only deployments. Unknown values fall back to "password".
	AuthMode string
	// ThemeDefault is one of "system", "dark", "light". Default
	// "system"; MAQUINISTA_DASHBOARD_THEME to override.
	ThemeDefault string
	// NodeBin is the Node executable used to run the Next.js
	// standalone server. Default "node"; override with
	// MAQUINISTA_DASHBOARD_NODE_BIN for operators who keep Node
	// outside $PATH (e.g. asdf / nvm shims).
	NodeBin string
	// AutoTunnel starts a cloudflared Quick Tunnel at orchestrator boot
	// with no TTL. The URL is logged to stdout and sent as a Telegram
	// message. Set MAQUINISTA_DASHBOARD_AUTO_TUNNEL=1 to enable.
	AutoTunnel bool
}

// MailboxInboundEnabled reports whether the mailbox.inbound flag is active
// for the given Telegram thread_id. Uses string comparison so callers can
// pass either the numeric thread_id or its string representation consistently
// with the rest of the mailbox code.
func (c *Config) MailboxInboundEnabled(threadID string) bool {
	for _, t := range c.MailboxInboundTopics {
		if t == "*" || t == threadID {
			return true
		}
	}
	return false
}

func Load(envFile ...string) (*Config, error) {
	for _, f := range envFile {
		_ = godotenv.Load(f)
	}
	_ = godotenv.Load() // default .env, ignore if missing

	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}

	usersStr := os.Getenv("ALLOWED_USERS")
	if usersStr == "" {
		return nil, fmt.Errorf("ALLOWED_USERS is required")
	}
	users, err := parseIntList(usersStr)
	if err != nil {
		return nil, fmt.Errorf("invalid ALLOWED_USERS: %w", err)
	}

	var groups []int64
	if g := os.Getenv("ALLOWED_GROUPS"); g != "" {
		groups, err = parseIntList(g)
		if err != nil {
			return nil, fmt.Errorf("invalid ALLOWED_GROUPS: %w", err)
		}
	}

	userRepos, err := parseUserRepos(os.Getenv("USER_REPOS"))
	if err != nil {
		return nil, fmt.Errorf("invalid USER_REPOS: %w", err)
	}

	dir := os.Getenv("MAQUINISTA_DIR")
	if dir == "" {
		dir = "~/.maquinista"
	}
	dir = expandHome(dir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("creating maquinista dir: %w", err)
	}

	sandboxDir := os.Getenv("MAQUINISTA_SANDBOX_DIR")
	if sandboxDir == "" {
		sandboxDir = filepath.Join(dir, "sandbox")
	}
	sandboxDir = expandHome(sandboxDir)

	sessionName := os.Getenv("TMUX_SESSION_NAME")
	if sessionName == "" {
		sessionName = "maquinista"
	}

	claudeCmd := os.Getenv("CLAUDE_COMMAND")
	if claudeCmd == "" {
		claudeCmd = "claude"
	}

	maquinistaBin := os.Getenv("MAQUINISTA_BIN")
	if maquinistaBin == "" {
		// Try to discover the maquinista binary path from the running executable
		if exe, err := os.Executable(); err == nil {
			maquinistaBin = exe
		} else {
			maquinistaBin = "maquinista"
		}
	}

	pollInterval := 2.0
	if p := os.Getenv("MONITOR_POLL_INTERVAL"); p != "" {
		pollInterval, err = strconv.ParseFloat(p, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid MONITOR_POLL_INTERVAL: %w", err)
		}
	}

	telegramPollSec := 30
	if v := os.Getenv("MAQUINISTA_TELEGRAM_POLL"); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil || n < 1 {
			return nil, fmt.Errorf("invalid MAQUINISTA_TELEGRAM_POLL %q: want seconds >= 1", v)
		}
		telegramPollSec = n
	}

	// MAQUINISTA_TELEGRAM_POLLING: master switch for the bot's getUpdates
	// loop. Default on; the falsy spellings disable ONLY the poller (relay +
	// dispatcher keep running) so an isolated daemon can share one bot token
	// with a polling daemon (P4 orchestrator E2E). Unknown values fail loudly.
	telegramPolling := true
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("MAQUINISTA_TELEGRAM_POLLING"))); v {
	case "", "1", "true", "on", "yes":
		// polling stays on
	case "0", "false", "off", "no":
		telegramPolling = false
	default:
		return nil, fmt.Errorf("invalid MAQUINISTA_TELEGRAM_POLLING %q: want on/off (or 1/0/true/false/yes/no)", v)
	}

	scriptsDir := os.Getenv("MAQUINISTA_SCRIPTS_DIR")

	var queueTopicID int64
	if q := os.Getenv("MAQUINISTA_QUEUE_TOPIC_ID"); q != "" {
		queueTopicID, _ = strconv.ParseInt(q, 10, 64)
	}

	var approvalsTopicID int64
	if a := os.Getenv("MAQUINISTA_APPROVALS_TOPIC_ID"); a != "" {
		approvalsTopicID, _ = strconv.ParseInt(a, 10, 64)
	}

	defaultProject := os.Getenv("MAQUINISTA_DEFAULT_PROJECT")

	plannerPromptPath := os.Getenv("MAQUINISTA_PLANNER_PROMPT")

	defaultRunner := os.Getenv("MAQUINISTA_DEFAULT_RUNNER")
	// An empty value means "no operator choice": pi is the house default (see
	// runner.DefaultRunnerName — not imported here, config sits below runner in
	// the dependency order). Startup degrades to an installed runner when the pi
	// binary is absent (runner.ResolveDefault); DefaultRunnerExplicit records the
	// distinction so resolution never substitutes a runner the operator asked for.
	defaultRunnerExplicit := defaultRunner != ""
	if defaultRunner == "" {
		defaultRunner = "pi"
	}

	defaultAgent := strings.TrimSpace(os.Getenv("MAQUINISTA_DEFAULT_AGENT"))
	if defaultAgent == "" {
		defaultAgent = "maquinista"
	}

	defaultAgentCWD := strings.TrimSpace(os.Getenv("MAQUINISTA_DEFAULT_CWD"))
	if defaultAgentCWD != "" {
		defaultAgentCWD = expandHome(defaultAgentCWD)
	}

	// Sandbox execution substrate (P1 seam, plan rev 2). Only "tmux"
	// exists today; empty keeps it the silent default. Unknown values
	// surface as sandbox.ErrBackendUnknown at the resolution site, which
	// falls back to tmux.
	sandboxBackend := strings.TrimSpace(os.Getenv("MAQUINISTA_SANDBOX_BACKEND"))
	if sandboxBackend == "" {
		sandboxBackend = "tmux"
	}
	// P4: firecracker backend dirs. Defaults live under $HOME; explicit env
	// overrides are tilde-expanded like the other path settings.
	sandboxAssetsDir := expandHome(strings.TrimSpace(os.Getenv("MAQUINISTA_SANDBOX_ASSETS_DIR")))
	if sandboxAssetsDir == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return nil, fmt.Errorf("resolve sandbox assets dir: %w", herr)
		}
		sandboxAssetsDir = filepath.Join(home, "sandbox-assets")
	}
	sandboxRunDir := expandHome(strings.TrimSpace(os.Getenv("MAQUINISTA_SANDBOX_RUN_DIR")))
	if sandboxRunDir == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return nil, fmt.Errorf("resolve sandbox run dir: %w", herr)
		}
		sandboxRunDir = filepath.Join(home, "sandbox-run")
	}

	// ADR-0022 L2: throwaway-tree root. Same resolution as the pipeline's
	// ResolveWorkspaceTmpRoot (per-repo override rides the registry, not
	// this field): env → os.TempDir(). Created here so the daemon never
	// starts into a gate that cannot materialize its tree.
	workspaceTmpDir := expandHome(strings.TrimSpace(os.Getenv("MAQUINISTA_WORKSPACE_TMP_DIR")))
	if workspaceTmpDir == "" {
		workspaceTmpDir = os.TempDir()
	}
	if err := os.MkdirAll(workspaceTmpDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating workspace tmp dir %s: %w", workspaceTmpDir, err)
	}

	maxAgentsPerUser := 2
	if v := strings.TrimSpace(os.Getenv("MAQUINISTA_MAX_AGENTS_PER_USER")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid MAQUINISTA_MAX_AGENTS_PER_USER %q: must be an integer >= 1", v)
		}
		maxAgentsPerUser = n
	}

	return &Config{
		TelegramBotToken:      token,
		AllowedUsers:          users,
		AllowedGroups:         groups,
		UserRepos:             userRepos,
		MaquinistaDir:         dir,
		SandboxDir:            sandboxDir,
		TmuxSessionName:       sessionName,
		SandboxBackend:        sandboxBackend,
		SandboxAssetsDir:      sandboxAssetsDir,
		SandboxRunDir:         sandboxRunDir,
		WorkspaceTmpDir:       workspaceTmpDir,
		ClaudeCommand:         claudeCmd,
		MaquinistaBin:         maquinistaBin,
		MonitorPollInterval:   pollInterval,
		TelegramPollSec:       telegramPollSec,
		TelegramPolling:       telegramPolling,
		DatabaseURL:           os.Getenv("DATABASE_URL"),
		ScriptsDir:            scriptsDir,
		QueueTopicID:          queueTopicID,
		ApprovalsTopicID:      approvalsTopicID,
		DefaultProject:        defaultProject,
		PlannerPromptPath:     plannerPromptPath,
		DefaultRunner:         defaultRunner,
		DefaultRunnerExplicit: defaultRunnerExplicit,
		DefaultAgent:          defaultAgent,
		DefaultAgentCWD:       defaultAgentCWD,
		MailboxOutbound:       parseBoolEnv(os.Getenv("MAILBOX_OUTBOUND")),
		MailboxInboundTopics:  parseTopicList(os.Getenv("MAILBOX_INBOUND_TOPICS")),
		MailboxDispatcher:     parseBoolEnv(os.Getenv("MAILBOX_DISPATCHER")),
		MaxAgentsPerUser:      maxAgentsPerUser,
		GatewayListen:         strings.TrimSpace(os.Getenv("MAQUINISTA_GATEWAY_LISTEN")),
		Dashboard:             loadDashboardConfig(),
	}, nil
}

// loadDashboardConfig reads dashboard-related env vars with defaults.
// Separated from Load so tests can exercise it without Telegram /
// ALLOWED_USERS plumbing.
func loadDashboardConfig() DashboardConfig {
	cfg := DashboardConfig{
		Listen:       strings.TrimSpace(os.Getenv("MAQUINISTA_DASHBOARD_LISTEN")),
		AuthMode:     strings.ToLower(strings.TrimSpace(os.Getenv("MAQUINISTA_DASHBOARD_AUTH"))),
		ThemeDefault: strings.ToLower(strings.TrimSpace(os.Getenv("MAQUINISTA_DASHBOARD_THEME"))),
		NodeBin:      strings.TrimSpace(os.Getenv("MAQUINISTA_DASHBOARD_NODE_BIN")),
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8900"
	}
	switch cfg.AuthMode {
	case "none":
		// explicit opt-out
	case "", "password":
		cfg.AuthMode = "password"
	case "telegram":
		// pass through
	default:
		cfg.AuthMode = "password"
	}
	switch cfg.ThemeDefault {
	case "", "system":
		cfg.ThemeDefault = "system"
	case "dark", "light":
		// pass through
	default:
		cfg.ThemeDefault = "system"
	}
	if cfg.NodeBin == "" {
		cfg.NodeBin = "node"
	}
	autoTunnelEnv := strings.TrimSpace(os.Getenv("MAQUINISTA_DASHBOARD_AUTO_TUNNEL"))
	if autoTunnelEnv == "" {
		cfg.AutoTunnel = true // on by default; set =0 to disable
	} else {
		cfg.AutoTunnel = parseBoolEnv(autoTunnelEnv)
	}
	return cfg
}

func parseTopicList(v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseBoolEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// parseUserRepos parses USER_REPOS: comma-separated <userID>:<repoRoot>
// pairs. A user may appear in several pairs — the repos accumulate in
// order. Repo roots are ~-expanded and filepath.Clean'ed so config values
// compare equal to the paths carried by agents.workspace_repo_root.
// Empty input returns a nil map (every user unrestricted).
func parseUserRepos(v string) (map[int64][]string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	out := make(map[int64][]string)
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		colon := strings.Index(part, ":")
		if colon < 0 {
			return nil, fmt.Errorf("parsing %q: want <userID>:<repoRoot>", part)
		}
		id, err := strconv.ParseInt(strings.TrimSpace(part[:colon]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parsing %q: bad user id: %w", part, err)
		}
		repo := expandHome(strings.TrimSpace(part[colon+1:]))
		if repo == "" {
			return nil, fmt.Errorf("parsing %q: empty repo path", part)
		}
		out[id] = append(out[id], filepath.Clean(repo))
	}
	return out, nil
}

// ReposFor returns the repo roots userID is restricted to. restricted is
// false when the user has no USER_REPOS entry — they may reach any repo,
// the pre-MAQ-45 single-operator behavior.
func (c *Config) ReposFor(userID int64) (repos []string, restricted bool) {
	repos, ok := c.UserRepos[userID]
	if !ok || len(repos) == 0 {
		return nil, false
	}
	return repos, true
}

// MayAccessRepo reports whether userID may route to an agent rooted at
// repoRoot. Unrestricted users (no USER_REPOS entry) always may.
// Restricted users must match an entry exactly after path normalization;
// an unresolvable repoRoot (empty) denies — the check fails closed.
func (c *Config) MayAccessRepo(userID int64, repoRoot string) bool {
	repos, restricted := c.ReposFor(userID)
	if !restricted {
		return true
	}
	repoRoot = filepath.Clean(strings.TrimSpace(repoRoot))
	if repoRoot == "." {
		return false
	}
	for _, r := range repos {
		if r == repoRoot {
			return true
		}
	}
	return false
}

func (c *Config) IsAllowedUser(userID int64) bool {
	for _, id := range c.AllowedUsers {
		if id == userID {
			return true
		}
	}
	return false
}

func (c *Config) IsAllowedGroup(groupID int64) bool {
	if len(c.AllowedGroups) == 0 {
		return true
	}
	for _, id := range c.AllowedGroups {
		if id == groupID {
			return true
		}
	}
	return false
}

func parseIntList(s string) ([]int64, error) {
	var result []int64
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parsing %q: %w", part, err)
		}
		result = append(result, n)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("empty list")
	}
	return result, nil
}

func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return filepath.Join(home, path[2:])
	}
	return path
}
