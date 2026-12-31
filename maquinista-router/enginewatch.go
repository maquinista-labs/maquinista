// Engine-path watchdog (MAQ-524).
//
// The router is the one component that sits outside the engine and already
// knows the gateway's public tunnel origin. Probing that origin's /healthz on
// a timer therefore exercises the whole operator path (router host -> tunnel
// -> gateway) without depending on any process on the engine host. The 2026-12-29
// outage was silent for hours because nothing outside the engine noticed the
// gateway was gone; this watchdog is that listener.
//
// Two consecutive failures open one episode and send exactly one Telegram
// alert ("engine unreachable since HH:MM"). The next successful probe sends
// exactly one recovery note and closes the episode. Further failures inside a
// closed episode never re-alert; a later outage after a recovery is a fresh
// episode. A failed Telegram send leaves the episode unannounced and the next
// tick retries it, so a transient alert-channel error cannot swallow the alarm.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultEngineWatchInterval = 60 * time.Second
	defaultEngineWatchFailures = 2
	defaultEngineWatchTimeout  = 10 * time.Second
	telegramAPIBase            = "https://api.telegram.org"
)

// EngineWatchSettings is the environment-derived watchdog configuration.
// Telegram credentials are optional: when either is missing the watchdog is
// disabled (the router keeps working as a pure edge). An explicitly configured
// URL with no alert target would be a monitor that cannot speak, so a partial
// Telegram pair is a config error rather than a silent no-op.
type EngineWatchSettings struct {
	URL             string
	Interval        time.Duration
	Failures        int
	TelegramToken   string
	TelegramChatID  int64
	TelegramTopicID int
}

// Enabled reports whether a complete Telegram alert target is configured.
func (s EngineWatchSettings) Enabled() bool {
	return s.TelegramToken != "" && s.TelegramChatID != 0
}

type engineWatchdog struct {
	cfg     EngineWatchSettings
	client  *http.Client
	now     func() time.Time
	notify  func(context.Context, string) error
	alerted bool

	consecutive  int
	firstFailure time.Time
}

func newEngineWatchdog(cfg EngineWatchSettings) *engineWatchdog {
	timeout := defaultEngineWatchTimeout
	if cfg.Interval > 0 && cfg.Interval/2 < timeout {
		timeout = cfg.Interval / 2
	}
	if timeout <= 0 {
		timeout = time.Second
	}
	w := &engineWatchdog{
		cfg:    cfg,
		client: &http.Client{Timeout: timeout},
		now:    time.Now,
	}
	w.notify = (&telegramAlerter{
		token:  cfg.TelegramToken,
		chatID: cfg.TelegramChatID,
		topic:  cfg.TelegramTopicID,
		client: w.client,
	}).send
	return w
}

// Run probes immediately, then at the configured interval until ctx ends.
func (w *engineWatchdog) Run(ctx context.Context) {
	w.check(ctx)
	interval := w.cfg.Interval
	if interval <= 0 {
		interval = defaultEngineWatchInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.check(ctx)
		}
	}
}

// check runs one probe and advances the episode state. It is deliberately
// single-threaded: only Run calls it, so no lock is needed.
func (w *engineWatchdog) check(ctx context.Context) {
	err := w.probe(ctx)
	now := w.now()

	if err != nil {
		if w.consecutive == 0 {
			w.firstFailure = now
		}
		w.consecutive++
		threshold := w.cfg.Failures
		if threshold <= 0 {
			threshold = defaultEngineWatchFailures
		}
		log.Printf("maquinista-router: engine watchdog: probe %d/%d failed: %v", w.consecutive, threshold, err)

		if !w.alerted && w.consecutive >= threshold {
			text := fmt.Sprintf("🚨 Engine unreachable since %s — %d consecutive health probes to the gateway failed. The dashboard path through the tunnel is down; the engine unit should self-heal, but check it if this persists.",
				w.firstFailure.Format("15:04"), w.consecutive)
			if notifyErr := w.notify(ctx, text); notifyErr != nil {
				log.Printf("maquinista-router: engine watchdog: alert send failed (will retry): %v", notifyErr)
				return
			}
			w.alerted = true
			log.Printf("maquinista-router: engine watchdog: ALERT sent (unreachable since %s)", w.firstFailure.Format("15:04"))
		}
		return
	}

	if w.alerted {
		text := fmt.Sprintf("✅ Engine reachable again at %s — recovered after being unreachable since %s.",
			now.Format("15:04"), w.firstFailure.Format("15:04"))
		if notifyErr := w.notify(ctx, text); notifyErr != nil {
			log.Printf("maquinista-router: engine watchdog: recovery send failed (will retry): %v", notifyErr)
			return
		}
		log.Printf("maquinista-router: engine watchdog: recovery sent (unreachable since %s)", w.firstFailure.Format("15:04"))
	} else if w.consecutive > 0 {
		log.Printf("maquinista-router: engine watchdog: probe recovered before the alert was delivered (threshold not reached or last alert send failed)")
	}
	w.alerted = false
	w.consecutive = 0
	w.firstFailure = time.Time{}
}

func (w *engineWatchdog) probe(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.cfg.URL, nil)
	if err != nil {
		return err
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Keep the probe cheap; an unexpected body never matters to liveness.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("health endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

type telegramAlerter struct {
	token  string
	chatID int64
	topic  int
	client *http.Client
	api    string // test override; empty means the public Bot API
}

func (a *telegramAlerter) send(ctx context.Context, text string) error {
	base := a.api
	if base == "" {
		base = telegramAPIBase
	}
	payload := map[string]any{
		"chat_id": a.chatID,
		"text":    text,
	}
	if a.topic != 0 {
		payload["message_thread_id"] = a.topic
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		base+"/bot"+a.token+"/sendMessage", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		// The token lives in the request URL, and net/http's *url.Error carries
		// the full URL. Never let it reach the watchdog logs.
		msg := err.Error()
		if a.token != "" {
			msg = strings.ReplaceAll(msg, a.token, "<redacted>")
			msg = strings.ReplaceAll(msg, url.PathEscape(a.token), "<redacted>")
		}
		return fmt.Errorf("telegram sendMessage request failed: %s", msg)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("telegram sendMessage returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return fmt.Errorf("telegram sendMessage returned an unreadable response: %v", err)
	}
	if !result.OK {
		return fmt.Errorf("telegram sendMessage was rejected: %s", result.Description)
	}
	return nil
}

// loadEngineWatchSettings derives the watchdog target from ROUTER_UPSTREAM_URL
// (the same public tunnel origin the proxy uses) unless overridden. Invalid
// explicit values fail closed — a watchdog with a bad target must not boot
// quietly healthy.
func loadEngineWatchSettings(upstream *url.URL) (EngineWatchSettings, error) {
	var s EngineWatchSettings
	s.Interval = defaultEngineWatchInterval
	s.Failures = defaultEngineWatchFailures

	rawURL := strings.TrimSpace(os.Getenv("ROUTER_ENGINE_WATCH_URL"))
	if rawURL == "" {
		u := *upstream
		u.Path = strings.TrimRight(u.Path, "/") + "/healthz"
		u.RawPath = ""
		u.RawQuery = ""
		u.Fragment = ""
		rawURL = u.String()
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return s, fmt.Errorf("ROUTER_ENGINE_WATCH_URL=%q (want an absolute http(s) URL)", rawURL)
	}
	s.URL = rawURL

	if raw := strings.TrimSpace(os.Getenv("ROUTER_ENGINE_WATCH_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			s.Interval = d
		} else if n, err := parseInt(raw); err == nil && n > 0 {
			s.Interval = time.Duration(n) * time.Second
		} else {
			return s, fmt.Errorf("ROUTER_ENGINE_WATCH_INTERVAL=%q (want a positive duration, e.g. 60s)", raw)
		}
	}
	if raw := strings.TrimSpace(os.Getenv("ROUTER_ENGINE_WATCH_FAILURES")); raw != "" {
		n, err := parseInt(raw)
		if err != nil || n <= 0 {
			return s, fmt.Errorf("ROUTER_ENGINE_WATCH_FAILURES=%q (want a positive integer)", raw)
		}
		s.Failures = n
	}

	s.TelegramToken = strings.TrimSpace(os.Getenv("ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN"))
	if raw := strings.TrimSpace(os.Getenv("ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n == 0 {
			return s, fmt.Errorf("ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID=%q (want a non-zero integer)", raw)
		}
		s.TelegramChatID = n
	}
	if raw := strings.TrimSpace(os.Getenv("ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID")); raw != "" {
		n, err := parseInt(raw)
		if err != nil {
			return s, fmt.Errorf("ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID=%q (want a positive integer)", raw)
		}
		s.TelegramTopicID = n
	}

	if (s.TelegramToken == "") != (s.TelegramChatID == 0) {
		return s, fmt.Errorf("ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN and ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID must be set together")
	}
	return s, nil
}
