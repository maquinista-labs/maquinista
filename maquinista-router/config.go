// Configuration for the thin UI edge (ADR-0020).
//
// Every value comes from the environment: the router holds no database
// credentials and mounts no state. The operator list is a mounted secret,
// not a DB read — that is the whole point of the slice.
package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	defaultListen              = ":8080"
	defaultAuthMode            = "password"
	defaultSessionTTL          = 12 * time.Hour
	defaultAPILimitPerMin      = 600
	defaultMutationLimitPerMin = 120
	defaultLoginLimitPerMin    = 60
	defaultPBKDF2Iter          = 600_000
)

// Operator is one password credential. Hash/salt/iter use the exact layout of
// operator_credentials (migration 026), so a secret can be generated from the
// existing table without a new hashing scheme:
//
//	pbkdf2-sha256(password, salt-as-UTF8-bytes, iter, 32)
type Operator struct {
	Username string `json:"username"`
	Salt     string `json:"salt"`
	Hash     string `json:"hash"`
	Iter     int    `json:"iter"`
	// Password is accepted only as a development/emergency fallback. Prefer
	// Hash+Salt: a plaintext password in an env var is readable by anything
	// that can inspect the process environment.
	Password string `json:"password"`
}

type Config struct {
	Listen        string
	Upstream      *url.URL
	UpstreamToken string
	// EngineWatch is the MAQ-524 watchdog over the gateway's public /healthz
	// (the same tunnel origin as Upstream). Disabled unless a complete
	// Telegram alert target is configured.
	EngineWatch   EngineWatchSettings
	AuthMode      string
	Operators     map[string]Operator
	SessionSecret string
	SessionTTL    time.Duration
	CookieSecure  bool
	// IdentitySecret is shared with the gateway and HMAC-signs the verified
	// operator identity forwarded upstream. Without it the router forwards no
	// identity header at all.
	IdentitySecret         string
	APILimitPerMinute      int
	MutationLimitPerMinute int
	LoginLimitPerMinute    int
	// TrustedProxies are the ingress/load-balancer networks whose
	// X-Forwarded-For chain the router may believe. Empty means trust the
	// direct peer only (never a client-supplied forwarding header).
	TrustedProxies []*net.IPNet
}

// LoadConfig parses the process environment. It fails closed on an invalid
// upstream URL or a password mode without credentials: a router that cannot
// authenticate or proxy is not a healthy edge.
func LoadConfig() (*Config, error) {
	cfg := &Config{
		Listen:                 firstNonEmpty(os.Getenv("ROUTER_LISTEN"), os.Getenv("MAQUINISTA_ROUTER_ADDR"), defaultListen),
		UpstreamToken:          strings.TrimSpace(os.Getenv("ROUTER_UPSTREAM_TOKEN")),
		AuthMode:               strings.ToLower(strings.TrimSpace(os.Getenv("ROUTER_AUTH_MODE"))),
		SessionSecret:          strings.TrimSpace(os.Getenv("ROUTER_SESSION_SECRET")),
		IdentitySecret:         strings.TrimSpace(os.Getenv("ROUTER_IDENTITY_SECRET")),
		SessionTTL:             defaultSessionTTL,
		CookieSecure:           envBool("ROUTER_COOKIE_SECURE", true),
		APILimitPerMinute:      envInt("ROUTER_RATE_LIMIT_PER_MIN", defaultAPILimitPerMin),
		MutationLimitPerMinute: envInt("ROUTER_MUTATION_RATE_LIMIT_PER_MIN", defaultMutationLimitPerMin),
		LoginLimitPerMinute:    envInt("ROUTER_LOGIN_RATE_LIMIT_PER_MIN", defaultLoginLimitPerMin),
	}

	if cfg.AuthMode == "" {
		cfg.AuthMode = defaultAuthMode
	}
	if cfg.AuthMode != "none" && cfg.AuthMode != "password" && cfg.AuthMode != "identity" {
		return nil, fmt.Errorf("ROUTER_AUTH_MODE=%q (want none, password or identity)", cfg.AuthMode)
	}

	rawUpstream := strings.TrimSpace(os.Getenv("ROUTER_UPSTREAM_URL"))
	if rawUpstream == "" {
		return nil, fmt.Errorf("ROUTER_UPSTREAM_URL is required (gateway public origin)")
	}
	u, err := url.Parse(rawUpstream)
	if err != nil {
		return nil, fmt.Errorf("ROUTER_UPSTREAM_URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("ROUTER_UPSTREAM_URL=%q (want http or https)", rawUpstream)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("ROUTER_UPSTREAM_URL=%q (missing host)", rawUpstream)
	}
	cfg.Upstream = u

	watch, err := loadEngineWatchSettings(u)
	if err != nil {
		return nil, err
	}
	cfg.EngineWatch = watch

	proxies, err := parseTrustedProxies(strings.TrimSpace(os.Getenv("ROUTER_TRUSTED_PROXIES")))
	if err != nil {
		return nil, err
	}
	cfg.TrustedProxies = proxies

	ops, err := loadOperators()
	if err != nil {
		return nil, err
	}
	cfg.Operators = ops

	if cfg.AuthMode == "password" || cfg.AuthMode == "identity" {
		if len(cfg.Operators) == 0 {
			return nil, fmt.Errorf("ROUTER_AUTH_MODE=%s requires ROUTER_OPERATORS (or ROUTER_OPERATOR_USERNAME + ROUTER_OPERATOR_PASSWORD/HASH/SALT)", cfg.AuthMode)
		}
		if cfg.SessionSecret == "" {
			secret, err := randomHex(32)
			if err != nil {
				return nil, fmt.Errorf("generating session secret: %w", err)
			}
			cfg.SessionSecret = secret
			log.Printf("maquinista-router: WARNING ROUTER_SESSION_SECRET unset; using a per-process random secret (set it for stable sessions across restarts)")
		}
	}
	if cfg.AuthMode == "identity" && cfg.IdentitySecret == "" {
		return nil, fmt.Errorf("ROUTER_AUTH_MODE=identity requires ROUTER_IDENTITY_SECRET (shared with the gateway identity secret)")
	}

	return cfg, nil
}

// parseTrustedProxies accepts a comma-separated list of CIDRs (bare IPs are
// treated as /32 or /128). The list is explicit: an unset value trusts no
// forwarding header, so a public client cannot choose its own rate-limit key.
func parseTrustedProxies(raw string) ([]*net.IPNet, error) {
	if raw == "" {
		return nil, nil
	}
	var out []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, n, err := net.ParseCIDR(part); err == nil {
			out = append(out, n)
			continue
		}
		ip := net.ParseIP(part)
		if ip == nil {
			return nil, fmt.Errorf("ROUTER_TRUSTED_PROXIES: %q is not an IP or CIDR", part)
		}
		bits := 128
		if ip.To4() != nil {
			bits = 32
		}
		out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	return out, nil
}

// loadOperators supports three shapes, in order:
//  1. ROUTER_OPERATORS      — JSON array of Operator objects (or a single object)
//  2. ROUTER_OPERATORS_FILE — path to the same JSON (for a mounted secret)
//  3. ROUTER_OPERATOR_*     — one operator, fields matching operator_credentials
func loadOperators() (map[string]Operator, error) {
	raw := strings.TrimSpace(os.Getenv("ROUTER_OPERATORS"))
	if raw == "" {
		path := strings.TrimSpace(os.Getenv("ROUTER_OPERATORS_FILE"))
		if path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("reading ROUTER_OPERATORS_FILE: %w", err)
			}
			raw = strings.TrimSpace(string(b))
		}
	}

	var list []Operator
	if raw != "" {
		if strings.HasPrefix(raw, "[") {
			if err := json.Unmarshal([]byte(raw), &list); err != nil {
				return nil, fmt.Errorf("ROUTER_OPERATORS JSON: %w", err)
			}
		} else {
			var one Operator
			if err := json.Unmarshal([]byte(raw), &one); err != nil {
				return nil, fmt.Errorf("ROUTER_OPERATORS JSON: %w", err)
			}
			list = []Operator{one}
		}
	}

	if username := strings.TrimSpace(os.Getenv("ROUTER_OPERATOR_USERNAME")); username != "" {
		one := Operator{
			Username: username,
			Salt:     strings.TrimSpace(os.Getenv("ROUTER_OPERATOR_SALT")),
			Hash:     strings.TrimSpace(os.Getenv("ROUTER_OPERATOR_PASSWORD_HASH")),
			Iter:     envInt("ROUTER_OPERATOR_ITER", defaultPBKDF2Iter),
			Password: os.Getenv("ROUTER_OPERATOR_PASSWORD"),
		}
		list = append(list, one)
	}

	out := make(map[string]Operator, len(list))
	for _, op := range list {
		op.Username = strings.TrimSpace(op.Username)
		if op.Username == "" {
			return nil, fmt.Errorf("ROUTER_OPERATORS entry has empty username")
		}
		if op.Username != "" && strings.ContainsAny(op.Username, "\r\n") {
			return nil, fmt.Errorf("ROUTER_OPERATORS username %q contains a newline", op.Username)
		}
		if op.Iter <= 0 {
			op.Iter = defaultPBKDF2Iter
		}
		if op.Hash == "" && op.Password == "" {
			return nil, fmt.Errorf("ROUTER_OPERATORS entry %q has neither hash nor password", op.Username)
		}
		if op.Hash != "" && op.Salt == "" {
			return nil, fmt.Errorf("ROUTER_OPERATORS entry %q has a hash but no salt", op.Username)
		}
		if _, dup := out[op.Username]; dup {
			return nil, fmt.Errorf("ROUTER_OPERATORS has duplicate username %q", op.Username)
		}
		out[op.Username] = op
	}
	return out, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func envBool(name string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func envInt(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := parseInt(raw)
	if err != nil || n <= 0 {
		log.Printf("maquinista-router: ignoring invalid %s=%q; using %d", name, raw, def)
		return def
	}
	return n
}

func parseInt(s string) (int, error) {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not an integer")
		}
		n = n*10 + int(c-'0')
		if n > 1_000_000_000 {
			return 0, fmt.Errorf("too large")
		}
	}
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	return n, nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hexEncode(b), nil
}
