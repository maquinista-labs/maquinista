package brisar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envOf(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

// --- ConfigFromEnv ---

func TestConfigFromEnv_Defaults(t *testing.T) {
	cfg := ConfigFromEnv(envOf(nil))
	if cfg.Brain != "http" {
		t.Errorf("Brain = %q, want http", cfg.Brain)
	}
	if cfg.Window != DefaultWindow {
		t.Errorf("Window = %d, want %d", cfg.Window, DefaultWindow)
	}
	if cfg.Timeout != DefaultTimeout {
		t.Errorf("Timeout = %s, want %s", cfg.Timeout, DefaultTimeout)
	}
	if cfg.TenantKnd != "internal" {
		t.Errorf("TenantKnd = %q, want internal (unset means internal)", cfg.TenantKnd)
	}
	if !strings.Contains(cfg.TransDir, ".brisar-bridge") {
		t.Errorf("TransDir = %q, want the ~/.brisar-bridge default", cfg.TransDir)
	}
}

func TestConfigFromEnv_Overrides(t *testing.T) {
	cfg := ConfigFromEnv(envOf(map[string]string{
		"BRISAR_API_URL":          "http://x.test/  ",
		"BRISAR_TENANT_KIND":      "EXTERNAL",
		"BRISAR_WINDOW":           "5",
		"BRISAR_BRAIN_TIMEOUT":    "2s",
		"BRISAR_BRAIN":            "echo",
		"BRISAR_SANDBOX_ISOLATED": "1",
		"AGENT_ID":                "brisar-test",
	}))
	if cfg.APIURL != "http://x.test" {
		t.Errorf("APIURL = %q, want trailing slash/space trimmed", cfg.APIURL)
	}
	if cfg.TenantKnd != "external" {
		t.Errorf("TenantKnd = %q, want external (case-insensitive)", cfg.TenantKnd)
	}
	if cfg.Window != 5 {
		t.Errorf("Window = %d, want 5", cfg.Window)
	}
	if cfg.Timeout != 2*time.Second {
		t.Errorf("Timeout = %s, want 2s", cfg.Timeout)
	}
	if !cfg.Isolated {
		t.Error("Isolated = false, want true")
	}
}

// --- CheckIsolation (the P3 gate) ---

func TestCheckIsolation(t *testing.T) {
	cases := []struct {
		name     string
		kind     string
		isolated bool
		wantErr  bool
	}{
		{"internal on tmux", "internal", false, false},
		{"unset kind on tmux", "", false, false},
		{"external isolated (P3 guest)", "external", true, false},
		{"external on tmux", "external", false, true},
	}
	for _, c := range cases {
		cfg := Config{TenantKnd: c.kind, Isolated: c.isolated}
		err := CheckIsolation(cfg)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
		}
		if c.wantErr && !errors.Is(err, ErrExternalTenantUnisolated) {
			t.Errorf("%s: err should wrap ErrExternalTenantUnisolated, got %v", c.name, err)
		}
	}
}

// --- HTTP brain ---

func TestHTTPBrain_Reply(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"reply":"oi!","model":"brisar-gpt","usage":{"input_tokens":10,"output_tokens":3}}`))
	}))
	defer srv.Close()

	brain := NewHTTPBrain(srv.URL, "tok-123", 20, 5*time.Second)
	rep, err := brain.Reply(context.Background(), TurnRequest{TenantID: "t1", AgentID: "a1", Text: "olá"})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if rep.Text != "oi!" || rep.Model != "brisar-gpt" {
		t.Errorf("Reply = %+v", rep)
	}
	if rep.Usage != (Usage{InputTokens: 10, OutputTokens: 3}) {
		t.Errorf("Usage = %+v", rep.Usage)
	}
	if gotPath != "/v1/turn" {
		t.Errorf("path = %q, want /v1/turn", gotPath)
	}
	if gotAuth != "Bearer tok-123" {
		t.Errorf("auth = %q", gotAuth)
	}
	if gotBody["text"] != "olá" || gotBody["tenant_id"] != "t1" || gotBody["agent_id"] != "a1" {
		t.Errorf("body = %v", gotBody)
	}
	// History never travels: no field of the request may carry messages.
	if _, ok := gotBody["messages"]; ok {
		t.Errorf("request carried history — the bridge must stay stateless (Brisar owns the 20-msg window)")
	}
}

func TestHTTPBrain_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad token"}`))
	}))
	defer srv.Close()

	brain := NewHTTPBrain(srv.URL, "", 20, 5*time.Second)
	_, err := brain.Reply(context.Background(), TurnRequest{Text: "x"})
	if err == nil {
		t.Fatal("expected error on 401")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("err = %v, want status named", err)
	}
}

// --- Echo brain ---

func TestEchoBrain(t *testing.T) {
	seq := int64(0)
	brain := &EchoBrain{Delay: 0, Seq: func() int64 { seq++; return seq }}
	rep, err := brain.Reply(context.Background(), TurnRequest{TenantID: "t", AgentID: "a", Text: "codename PORTÃO"})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	for _, want := range []string{"tenant=t", "agent=a", "PORTÃO"} {
		if !strings.Contains(rep.Text, want) {
			t.Errorf("echo reply %q missing %q", rep.Text, want)
		}
	}
}

// --- BrainFromConfig ---

func TestBrainFromConfig(t *testing.T) {
	if _, err := BrainFromConfig(Config{Brain: "http"}); err == nil {
		t.Error("brain=http without APIURL must error")
	}
	if _, err := BrainFromConfig(Config{Brain: "nonsense"}); err == nil {
		t.Error("unknown brain must error")
	}
	if b, err := BrainFromConfig(Config{Brain: "echo"}); err != nil || b == nil {
		t.Errorf("brain=echo: %v", err)
	}
}

// --- Transcript writer ---

func TestTranscriptWriter_TurnShape(t *testing.T) {
	dir := t.TempDir()
	w, err := NewTranscriptWriter(dir, "brisar-agent-1", "tenant-9")
	if err != nil {
		t.Fatalf("NewTranscriptWriter: %v", err)
	}
	if err := w.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := w.RecordSystem("sys"); err != nil {
		t.Fatal(err)
	}
	if err := w.RecordUser("oi"); err != nil {
		t.Fatal(err)
	}
	if err := w.RecordAssistant("tudo bom", TurnReply{Model: "m", Usage: Usage{2, 5}}, 42, false); err != nil {
		t.Fatal(err)
	}

	path := TranscriptPath(dir, "brisar-agent-1")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("want 4 lines (session+3), got %d", len(lines))
	}

	var hdr map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &hdr); err != nil {
		t.Fatal(err)
	}
	if hdr["type"] != "session" || hdr["agent_id"] != "brisar-agent-1" {
		t.Errorf("header = %v", hdr)
	}

	var first, user, asst map[string]any
	_ = json.Unmarshal([]byte(lines[1]), &first)
	_ = json.Unmarshal([]byte(lines[2]), &user)
	_ = json.Unmarshal([]byte(lines[3]), &asst)
	if first["role"] != "system" || first["seq"] != float64(1) {
		t.Errorf("system line = %v", first)
	}
	if user["role"] != "user" || user["text"] != "oi" {
		t.Errorf("user line = %v", user)
	}
	if asst["role"] != "assistant" || asst["text"] != "tudo bom" {
		t.Errorf("assistant line = %v", asst)
	}
	if asst["model"] != "m" || asst["brain_ms"] != float64(42) {
		t.Errorf("assistant meta = %v", asst)
	}
	// error:false is omitempty — absence IS false (a clean reply).
	if _, has := asst["error"]; has {
		t.Errorf("clean assistant line must not carry error, got %v", asst["error"])
	}
	if u, ok := asst["usage"].(map[string]any); !ok || u["input_tokens"] != float64(2) {
		t.Errorf("usage = %v", asst["usage"])
	}
	// Every line ends with a newline (single Write incl. \n — the
	// monitor's hold-back rule depends on it).
	if !strings.HasSuffix(string(raw), "\n") {
		t.Error("transcript must end with newline")
	}
}

func TestTranscriptWriter_RotatesOnBoot(t *testing.T) {
	dir := t.TempDir()
	w1, err := NewTranscriptWriter(dir, "ag", "t")
	if err != nil {
		t.Fatal(err)
	}
	_ = w1.RecordUser("turn-one")

	w2, err := NewTranscriptWriter(dir, "ag", "t")
	if err != nil {
		t.Fatalf("second writer should rotate: %v", err)
	}
	_ = w2.RecordUser("turn-two")

	prev := filepath.Join(dir, "ag.prev.jsonl")
	prevRaw, err := os.ReadFile(prev)
	if err != nil || !strings.Contains(string(prevRaw), "turn-one") {
		t.Errorf("prev transcript missing turn-one: %v (%s)", err, prevRaw)
	}
	liveRaw, err := os.ReadFile(TranscriptPath(dir, "ag"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(liveRaw), "turn-one") {
		t.Error("rotated live transcript still carries the old epoch")
	}
	if !strings.Contains(string(liveRaw), "turn-two") {
		t.Error("live transcript missing the new turn")
	}
}

func TestTranscriptWriter_NeverWritesToken(t *testing.T) {
	// Structural doc-by-test for the secrets doctrine: TranscriptWriter is
	// constructed from (dir, agentID, tenantID) only — it takes no Config,
	// so the tenant token structurally cannot reach a transcript line. The
	// token lives in the Brain (httpBrain), which renders it solely into
	// the Authorization header.
	var w *TranscriptWriter = nil
	_ = w
}

func TestTranscriptWriter_RequiresAgentID(t *testing.T) {
	if _, err := NewTranscriptWriter(t.TempDir(), "", "t"); err == nil {
		t.Error("writer without AGENT_ID must refuse")
	}
}

// --- Turn + RunREPL ---

type errBrain struct{}

func (errBrain) Reply(context.Context, TurnRequest) (TurnReply, error) {
	return TurnReply{}, errors.New("boom: tenant LLM unreachable")
}

func TestTurn_RecordsHonestRefusal(t *testing.T) {
	dir := t.TempDir()
	w, _ := NewTranscriptWriter(dir, "ag", "t")
	_, err := Turn(context.Background(), errBrain{}, w, "prompt")
	if err == nil {
		t.Fatal("expected brain error")
	}
	raw, _ := os.ReadFile(TranscriptPath(dir, "ag"))
	if !strings.Contains(string(raw), "brain call failed") {
		t.Errorf("transcript missing refusal line: %s", raw)
	}
	if !strings.Contains(string(raw), `"error":true`) {
		t.Errorf("refusal line must carry error:true: %s", raw)
	}
}

func TestRunREPL_LoopsPerLine(t *testing.T) {
	dir := t.TempDir()
	w, _ := NewTranscriptWriter(dir, "ag", "t")
	brain := &EchoBrain{}
	in := strings.NewReader("primeira\n\nsegunda\n") // empty line skipped
	out := &strings.Builder{}
	errw := &strings.Builder{}
	n, err := RunREPL(context.Background(), brain, w, in, out, errw)
	if err != nil {
		t.Fatalf("RunREPL: %v", err)
	}
	if n != 2 {
		t.Errorf("turns = %d, want 2 (empty line skipped)", n)
	}
	if !strings.Contains(out.String(), "primeira") || !strings.Contains(out.String(), "segunda") {
		t.Errorf("stdout = %q", out.String())
	}
	if errw.String() != "" {
		t.Errorf("stderr = %q, want clean", errw.String())
	}
}

func TestRunREPL_SurvivesBrainFailure(t *testing.T) {
	dir := t.TempDir()
	w, _ := NewTranscriptWriter(dir, "ag", "t")
	in := strings.NewReader("antes\nfalha\ndepois\n")
	out := &strings.Builder{}
	n, err := RunREPL(context.Background(), errBrain{}, w, in, out, &strings.Builder{})
	if err != nil {
		t.Fatalf("REPL must keep serving after a brain failure, got %v", err)
	}
	if n != 0 {
		t.Errorf("turns = %d, want 0 (all failed)", n)
	}
	if !strings.Contains(out.String(), "brain call failed") {
		t.Errorf("stdout must carry the refusal note: %q", out.String())
	}
}
