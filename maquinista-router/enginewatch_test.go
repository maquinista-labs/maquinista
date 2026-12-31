package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEngineWatchdogOneAlertAndOneRecovery(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("probe path = %q; want /healthz", r.URL.Path)
		}
		if !healthy.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	w := newEngineWatchdog(EngineWatchSettings{
		URL:      upstream.URL + "/healthz",
		Interval: time.Minute,
		Failures: 2,
	})
	var notes []string
	w.notify = func(_ context.Context, text string) error {
		notes = append(notes, text)
		return nil
	}
	now := time.Date(2026, 12, 29, 14, 5, 0, 0, time.Local)
	w.now = func() time.Time { return now }

	// Healthy before the incident: no note.
	w.check(context.Background())
	if len(notes) != 0 {
		t.Fatalf("healthy probe sent %d note(s); want 0", len(notes))
	}

	// First failure only arms the episode; the alert waits for the threshold.
	healthy.Store(false)
	now = now.Add(time.Minute)
	w.check(context.Background())
	if len(notes) != 0 {
		t.Fatalf("first failure sent %d note(s); want 0", len(notes))
	}

	// Second consecutive failure fires exactly one alert, stamped with the
	// first failure time.
	now = now.Add(time.Minute)
	w.check(context.Background())
	if len(notes) != 1 {
		t.Fatalf("threshold failure sent %d note(s); want 1", len(notes))
	}
	if !strings.Contains(notes[0], "Engine unreachable since 14:06") {
		t.Fatalf("alert = %q; want 'Engine unreachable since 14:06'", notes[0])
	}

	// More failures in the same episode stay silent.
	now = now.Add(time.Minute)
	w.check(context.Background())
	w.check(context.Background())
	if len(notes) != 1 {
		t.Fatalf("continuing outage sent %d note(s); want 1", len(notes))
	}

	// Recovery sends exactly one note.
	healthy.Store(true)
	now = now.Add(time.Minute)
	w.check(context.Background())
	if len(notes) != 2 {
		t.Fatalf("recovery sent %d note(s); want 2", len(notes))
	}
	if !strings.Contains(notes[1], "Engine reachable again at 14:09") || !strings.Contains(notes[1], "since 14:06") {
		t.Fatalf("recovery = %q; want reachable-again note with the episode start", notes[1])
	}

	// A healthy probe after recovery is not another recovery.
	now = now.Add(time.Minute)
	w.check(context.Background())
	if len(notes) != 2 {
		t.Fatalf("post-recovery healthy probe sent %d note(s); want 2", len(notes))
	}

	// A later outage is a fresh episode and alerts again.
	healthy.Store(false)
	now = now.Add(time.Hour)
	w.check(context.Background())
	now = now.Add(time.Minute)
	w.check(context.Background())
	if len(notes) != 3 || !strings.Contains(notes[2], "Engine unreachable since 15:10") {
		t.Fatalf("second episode notes = %#v; want one fresh alert", notes)
	}
}

func TestEngineWatchdogRetriesFailedAlertWithoutDuplicates(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	w := newEngineWatchdog(EngineWatchSettings{
		URL:      upstream.URL + "/healthz",
		Interval: time.Minute,
		Failures: 2,
	})
	var notes []string
	var mu sync.Mutex
	attempts := 0
	w.notify = func(_ context.Context, text string) error {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts == 1 {
			return errors.New("telegram temporarily unavailable")
		}
		notes = append(notes, text)
		return nil
	}

	w.check(context.Background())
	w.check(context.Background()) // threshold reached; first send fails
	if len(notes) != 0 {
		t.Fatalf("failed send recorded %d note(s); want 0", len(notes))
	}
	w.check(context.Background()) // retry the same episode
	if len(notes) != 1 {
		t.Fatalf("retry recorded %d note(s); want 1", len(notes))
	}
	w.check(context.Background()) // already delivered; no duplicate
	if len(notes) != 1 {
		t.Fatalf("delivered alert duplicated: %d note(s)", len(notes))
	}
}

func TestEngineWatchdogRecoveryRetriesAfterSendFailure(t *testing.T) {
	var healthy atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	w := newEngineWatchdog(EngineWatchSettings{
		URL:      upstream.URL + "/healthz",
		Interval: time.Minute,
		Failures: 2,
	})
	var notes []string
	failNext := false
	w.notify = func(_ context.Context, text string) error {
		if failNext {
			failNext = false
			return errors.New("send failed")
		}
		notes = append(notes, text)
		return nil
	}

	w.check(context.Background())
	w.check(context.Background())
	if len(notes) != 1 {
		t.Fatalf("alert notes = %d; want 1", len(notes))
	}

	healthy.Store(true)
	failNext = true
	w.check(context.Background()) // recovery send fails, episode stays open
	if len(notes) != 1 {
		t.Fatalf("failed recovery recorded %d notes; want 1", len(notes))
	}
	w.check(context.Background()) // retry succeeds exactly once
	if len(notes) != 2 || !strings.Contains(notes[1], "Engine reachable again") {
		t.Fatalf("recovery retry notes = %#v; want one recovery", notes)
	}
}

func TestTelegramAlerterPayload(t *testing.T) {
	var gotPath string
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer srv.Close()

	a := &telegramAlerter{
		token:  "test-token",
		chatID: -100123,
		topic:  77,
		client: srv.Client(),
		api:    srv.URL,
	}
	if err := a.send(context.Background(), "engine unreachable since 14:06"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if gotPath != "/bottest-token/sendMessage" {
		t.Fatalf("path = %q; want /bot<token>/sendMessage", gotPath)
	}
	if got["chat_id"] != float64(-100123) {
		t.Errorf("chat_id = %v; want -100123", got["chat_id"])
	}
	if got["message_thread_id"] != float64(77) {
		t.Errorf("message_thread_id = %v; want 77", got["message_thread_id"])
	}
	if got["text"] != "engine unreachable since 14:06" {
		t.Errorf("text = %v", got["text"])
	}
}

func TestTelegramAlerterRejectsOKFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":false,"description":"chat not found"}`))
	}))
	defer srv.Close()

	a := &telegramAlerter{
		token:  "test-token",
		chatID: -100123,
		client: srv.Client(),
		api:    srv.URL,
	}
	err := a.send(context.Background(), "engine unreachable")
	if err == nil {
		t.Fatal("send returned nil for an ok:false response; want an error")
	}
	if !strings.Contains(err.Error(), "chat not found") {
		t.Fatalf("send error = %v; want the Telegram description", err)
	}
}

type tokenLeakingTransport struct{}

func (tokenLeakingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return nil, &url.Error{Op: req.Method, URL: req.URL.String(), Err: errors.New("dial tcp: connection refused")}
}

func TestTelegramAlerterTransportErrorRedactsToken(t *testing.T) {
	const token = "123456:secret-token"
	a := &telegramAlerter{
		token:  token,
		chatID: -100123,
		client: &http.Client{Transport: tokenLeakingTransport{}},
	}
	err := a.send(context.Background(), "engine unreachable")
	if err == nil {
		t.Fatal("send returned nil for a transport error; want an error")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("transport error leaked the bot token: %v", err)
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("transport error = %v; want the underlying cause preserved", err)
	}
}

func TestEngineWatchSettingsDefaultsAndValidation(t *testing.T) {
	clearRouterEnv(t)
	t.Setenv("ROUTER_UPSTREAM_URL", "https://gateway.example/base")
	t.Setenv("ROUTER_AUTH_MODE", "none")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	w := cfg.EngineWatch
	if w.URL != "https://gateway.example/base/healthz" {
		t.Errorf("watch URL = %q; want gateway /healthz", w.URL)
	}
	if w.Interval != defaultEngineWatchInterval || w.Failures != defaultEngineWatchFailures {
		t.Errorf("watch defaults = %s/%d; want %s/%d", w.Interval, w.Failures, defaultEngineWatchInterval, defaultEngineWatchFailures)
	}
	if w.Enabled() {
		t.Error("watchdog enabled without Telegram target")
	}

	t.Setenv("ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN", "token")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Fatalf("partial Telegram config error = %v; want pair requirement", err)
	}

	t.Setenv("ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID", "-100123")
	t.Setenv("ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID", "42")
	t.Setenv("ROUTER_ENGINE_WATCH_INTERVAL", "30s")
	t.Setenv("ROUTER_ENGINE_WATCH_FAILURES", "3")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with watchdog: %v", err)
	}
	if !cfg.EngineWatch.Enabled() || cfg.EngineWatch.TelegramTopicID != 42 ||
		cfg.EngineWatch.Interval != 30*time.Second || cfg.EngineWatch.Failures != 3 {
		t.Fatalf("watch settings = %#v", cfg.EngineWatch)
	}

	t.Setenv("ROUTER_ENGINE_WATCH_INTERVAL", "soon")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "ROUTER_ENGINE_WATCH_INTERVAL") {
		t.Fatalf("bad interval error = %v", err)
	}
}
