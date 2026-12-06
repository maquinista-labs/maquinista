// Package brisar is the tenant-brain seam of the brisar-bridge runner
// (ADR-0014 §runner contract, phase P1).
//
// The bridge is the only new moving part Brisar integration adds to the
// maquinista: a CLI that receives the turn, calls the tenant brain, and
// writes a synthetic transcript. Everything upstream (sidecar → tmux →
// monitor → agent_outbox → relay) is runner-agnostic and stays untouched.
//
// Contract facts this package encodes:
//
//   - The brain is Brisar's published snapshot, reached over HTTP. The
//     20-msg history window is Brisar-side: the bridge sends the turn and
//     the identity triple (tenant, agent, conversation), never history —
//     "history comes from Brisar each turn, never from the guest"
//     (ADR-0014 migration gates). A bridge-local memory would create the
//     second copy the identity invariant forbids.
//   - The brain is text-only (ADR-0014, decided 01/12): no DM send, no
//     button press, no publish. Effects stay in Brisar, executed from the
//     returned text. The bridge therefore returns text and nothing else.
//   - Until the P3 microVM lands, an unisolated (tmux) brain runs
//     INTERNAL tenants only — external tenants wait for the microVM
//     (P3 gate). The guard lives here, inside the bridge, and flips
//     naturally when the guest profile sets BRISAR_SANDBOX_ISOLATED=1.
//
// Secrets doctrine (ADR-0011): the tenant token authenticates the API
// call and is never logged, never rendered into the transcript.
package brisar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TurnRequest is one turn handed to the tenant brain.
type TurnRequest struct {
	TenantID string // meta.tenant_id carrier (P2 stamps it on every envelope event)
	AgentID  string // maquinista agents.id — maps the tenant persona (account ig/wa)
	Text     string // the turn prompt, verbatim (envelope parsing is the relay's job)
}

// Usage is the token accounting the brain may report. Zero values are
// normal — Brisar's API may omit usage; turn_cost attribution is P2.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// TurnReply is the brain's text-only answer.
type TurnReply struct {
	Text  string
	Model string // optional, for the transcript + cost rows
	Usage Usage  // optional
}

// Brain is the seam between the bridge and a tenant brain implementation.
// Implementations must be safe for concurrent use.
type Brain interface {
	Reply(ctx context.Context, req TurnRequest) (TurnReply, error)
}

// Config is the bridge's resolved runtime configuration (env-sourced).
type Config struct {
	APIURL    string // Brisar brain endpoint base (empty with the echo brain)
	APIToken  string // bearer token; never logged, never in transcripts
	TenantID  string // BRISAR_TENANT_ID
	TenantKnd string // internal | external (BRISAR_TENANT_KIND; empty = internal)
	AgentID   string // AGENT_ID injected by the spawner
	TransDir  string // transcript root
	Window    int    // Brisar-side history window hint (default 20; advisory)
	Timeout   time.Duration
	Brain     string // http | echo
	Isolated  bool   // BRISAR_SANDBOX_ISOLATED=1 — set by the P3 guest profile
}

// Defaults for env-unset knobs.
const (
	DefaultTranscriptDir = "~/.brisar-bridge/transcripts"
	DefaultWindow        = 20
	DefaultTimeout       = 120 * time.Second
	DefaultBrain         = "http"
)

// ConfigFromEnv resolves the bridge configuration from the process env.
// Missing tenant/agent identity is NOT an error here — the CLI decides
// what is fatal for its mode (REPL needs both; --check only reports).
func ConfigFromEnv(get func(string) string) Config {
	cfg := Config{
		APIURL:    strings.TrimRight(strings.TrimSpace(get("BRISAR_API_URL")), "/"),
		APIToken:  strings.TrimSpace(get("BRISAR_API_TOKEN")),
		TenantID:  strings.TrimSpace(get("BRISAR_TENANT_ID")),
		TenantKnd: strings.ToLower(strings.TrimSpace(get("BRISAR_TENANT_KIND"))),
		AgentID:   strings.TrimSpace(get("AGENT_ID")),
		TransDir:  expandHome(strings.TrimSpace(get("BRISAR_TRANSCRIPT_DIR"))),
		Brain:     strings.ToLower(strings.TrimSpace(get("BRISAR_BRAIN"))),
		Isolated:  get("BRISAR_SANDBOX_ISOLATED") == "1",
	}
	if cfg.TransDir == "" {
		cfg.TransDir = DefaultTranscriptDir
	}
	if cfg.Brain == "" {
		cfg.Brain = DefaultBrain
	}
	cfg.Window = DefaultWindow
	if w, err := strconv.Atoi(strings.TrimSpace(get("BRISAR_WINDOW"))); err == nil && w > 0 {
		cfg.Window = w
	}
	cfg.Timeout = DefaultTimeout
	if d, err := time.ParseDuration(strings.TrimSpace(get("BRISAR_BRAIN_TIMEOUT"))); err == nil && d > 0 {
		cfg.Timeout = d
	}
	if cfg.TenantKnd == "" {
		cfg.TenantKnd = "internal"
	}
	return cfg
}

// ConfigFromOSEnv is ConfigFromEnv over os.Getenv.
func ConfigFromOSEnv() Config { return ConfigFromEnv(os.Getenv) }

// ErrExternalTenantUnisolated is returned when the P3 gate trips: an
// external tenant brain asked to run on an unisolated backend. The error
// text names the rule (refusal doctrine: name the rule, never mumble).
var ErrExternalTenantUnisolated = fmt.Errorf(
	"brisar-bridge: external tenant refused on an unisolated backend " +
		"(ADR-0014 P3 gate: until the microVM brain lands, tmux brains run internal tenants only; " +
		"external tenants wait for BRISAR_SANDBOX_ISOLATED=1 inside the guest)")

// CheckIsolation enforces the P3 gate: external tenants require the
// isolated backend (BRISAR_SANDBOX_ISOLATED=1, set by the firecracker
// guest profile — internal/sandbox/runner). Internal tenants always pass.
func CheckIsolation(cfg Config) error {
	if cfg.TenantKnd != "external" || cfg.Isolated {
		return nil
	}
	return ErrExternalTenantUnisolated
}

// httpBrain calls the Brisar brain API over HTTPS.
//
// Request contract (P1, documented here because it is the seam Brisar's
// backend implements): POST <APIURL>/v1/turn with a JSON body
//
//	{"tenant_id":…, "agent_id":…, "text":…, "window":20}
//
// and response
//
//	{"reply":…, "model":…, "usage":{"input_tokens":…, "output_tokens":…}}
//
// History is NOT sent: Brisar resolves the persona's published snapshot
// and its own 20-msg window per tenant+agent. The bridge never stores
// conversation state (identity invariant: no second copy).
type httpBrain struct {
	url    string
	token  string
	window int
	cli    *http.Client
}

// NewHTTPBrain builds the production brain client.
func NewHTTPBrain(apiURL, token string, window int, timeout time.Duration) Brain {
	return &httpBrain{
		url:    apiURL,
		token:  token,
		window: window,
		cli:    &http.Client{Timeout: timeout},
	}
}

func (h *httpBrain) Reply(ctx context.Context, req TurnRequest) (TurnReply, error) {
	body, err := json.Marshal(map[string]any{
		"tenant_id": req.TenantID,
		"agent_id":  req.AgentID,
		"text":      req.Text,
		"window":    h.window,
	})
	if err != nil {
		return TurnReply{}, fmt.Errorf("brisar: marshal turn: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url+"/v1/turn", bytes.NewReader(body))
	if err != nil {
		return TurnReply{}, fmt.Errorf("brisar: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if h.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.cli.Do(httpReq)
	if err != nil {
		return TurnReply{}, fmt.Errorf("brisar: brain call: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return TurnReply{}, fmt.Errorf("brisar: read brain response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// Body may carry the API's own error text — include a bounded cut,
		// never the auth header (secrets doctrine).
		cut := string(raw)
		if len(cut) > 300 {
			cut = cut[:300]
		}
		return TurnReply{}, fmt.Errorf("brisar: brain returned %s: %s", resp.Status, strings.TrimSpace(cut))
	}
	var out struct {
		Reply string `json:"reply"`
		Model string `json:"model"`
		Usage Usage  `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return TurnReply{}, fmt.Errorf("brisar: decode brain response: %w", err)
	}
	return TurnReply{Text: out.Reply, Model: out.Model, Usage: out.Usage}, nil
}

// EchoBrain is the dev seam: a deterministic text-only brain for wiring
// tests and the first live exercise before the real endpoint exists.
// It echoes the turn, naming the identity it saw, so the operator can
// verify attribution end-to-end (who spoke, which tenant) without a
// Brisar backend. Optional delay simulates brain latency for the P0
// latency-CSV shape.
type EchoBrain struct {
	Delay time.Duration
	Seq   func() int64 // turn counter for deterministic-ish suffixes; nil = none
}

// NewEchoBrain builds the echo brain, honoring BRISAR_ECHO_DELAY_MS.
func NewEchoBrain() Brain {
	d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("BRISAR_ECHO_DELAY_MS")) + "ms")
	if err != nil || d < 0 {
		d = 0
	}
	return &EchoBrain{Delay: d}
}

func (e *EchoBrain) Reply(ctx context.Context, req TurnRequest) (TurnReply, error) {
	if e.Delay > 0 {
		select {
		case <-ctx.Done():
			return TurnReply{}, ctx.Err()
		case <-time.After(e.Delay):
		}
	}
	suffix := ""
	if e.Seq != nil {
		suffix = fmt.Sprintf(" (#%d)", e.Seq())
	}
	text := fmt.Sprintf("[echo brain] tenant=%s agent=%s recebi: %s%s",
		req.TenantID, req.AgentID, req.Text, suffix)
	return TurnReply{Text: text, Model: "brisar-echo"}, nil
}

// BrainFromConfig picks the brain implementation for cfg.Brain.
func BrainFromConfig(cfg Config) (Brain, error) {
	switch cfg.Brain {
	case "echo":
		return NewEchoBrain(), nil
	case "http", "":
		if cfg.APIURL == "" {
			return nil, fmt.Errorf("brisar-bridge: BRISAR_API_URL is not set (brain=http needs the Brisar endpoint; brain=echo for the dev seam)")
		}
		return NewHTTPBrain(cfg.APIURL, cfg.APIToken, cfg.Window, cfg.Timeout), nil
	default:
		return nil, fmt.Errorf("brisar-bridge: unknown brain %q (http|echo)", cfg.Brain)
	}
}

// expandHome expands a leading ~ the way the other transcript roots do
// (PI_CODING_AGENT_DIR rebasing in internal/monitor/source_pi.go).
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}
