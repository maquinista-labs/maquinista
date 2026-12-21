package mcpshim

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeGateway is a minimal stand-in for the maquinista gateway: it
// records the last request (method, path, auth header, query, body)
// and returns a canned JSON payload per path.
type fakeGateway struct {
	lastMethod string
	lastPath   string
	lastQuery  string
	lastAuth   string
	lastBody   map[string]any
	handler    http.HandlerFunc
}

func (f *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.lastMethod = r.Method
	f.lastPath = r.URL.Path
	f.lastQuery = r.URL.RawQuery
	f.lastAuth = r.Header.Get("Authorization")
	dec := json.NewDecoder(r.Body)
	_ = dec.Decode(&f.lastBody)
	if f.handler != nil {
		f.handler(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"path":"` + r.URL.Path + `"}`))
}

func newShim(srv *httptest.Server) *Client {
	return NewClient(srv.URL, "mqn_test-token-0000000000000000000000000", 30*time.Second)
}

// rpc builds one JSON-RPC request line and returns the parsed response.
func rpc(t *testing.T, c *Client, id int, method string, params any) map[string]any {
	t.Helper()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, _ := json.Marshal(req)
	out := c.HandleLine(context.Background(), string(b))
	if out == "" {
		t.Fatalf("%s produced no response", method)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("response not JSON: %v (%s)", err, out)
	}
	if resp["id"].(float64) != float64(id) {
		t.Fatalf("response id %v != %d", resp["id"], id)
	}
	return resp
}

func TestInitializeHandshake(t *testing.T) {
	gw := httptest.NewServer(&fakeGateway{})
	defer gw.Close()
	c := newShim(gw)

	resp := rpc(t, c, 1, "initialize", map[string]any{"protocolVersion": ProtocolVersion})
	result := resp["result"].(map[string]any)
	if result["protocolVersion"] != ProtocolVersion {
		t.Fatalf("protocolVersion=%v", result["protocolVersion"])
	}
	info := result["serverInfo"].(map[string]any)
	if info["name"] != "mcp-maquinista" {
		t.Fatalf("serverInfo=%v", info)
	}
	if _, ok := result["capabilities"].(map[string]any)["tools"]; !ok {
		t.Fatal("tools capability missing")
	}
}

func TestToolsList(t *testing.T) {
	gw := httptest.NewServer(&fakeGateway{})
	defer gw.Close()
	c := newShim(gw)

	resp := rpc(t, c, 2, "tools/list", map[string]any{})
	tools := resp["result"].(map[string]any)["tools"].([]any)
	names := map[string]bool{}
	for _, tl := range tools {
		tm := tl.(map[string]any)
		names[tm["name"].(string)] = true
		if _, ok := tm["inputSchema"].(map[string]any); !ok {
			t.Fatalf("tool %v missing inputSchema", tm["name"])
		}
	}
	for _, want := range []string{"mq_ask_agent", "mq_send_message", "mq_conversation_get", "mq_conversation_events", "mq_decide_task", "mq_task_decision"} {
		if !names[want] {
			t.Fatalf("tool %s missing from tools/list", want)
		}
	}
	// Task creation is deliberately NOT a tool (ADR-0013 decision 10).
	if names["mq_create_task"] || names["mq_create_issue"] {
		t.Fatal("task management must not be a tool")
	}
}

func TestToolCall_mqSendMessage(t *testing.T) {
	gw := &fakeGateway{}
	ts := httptest.NewServer(gw)
	defer ts.Close()
	c := newShim(ts)

	resp := rpc(t, c, 3, "tools/call", map[string]any{
		"name": "mq_send_message",
		"arguments": map[string]any{
			"agent": "atlas", "text": "hello", "external_msg_id": "k7",
		},
	})
	result := resp["result"].(map[string]any)
	if result["isError"] != false {
		t.Fatalf("isError: %v", result)
	}
	if gw.lastMethod != http.MethodPost || gw.lastPath != "/inbox" {
		t.Fatalf("call went to %s %s", gw.lastMethod, gw.lastPath)
	}
	// Auth header carries the token exactly once; body carries the args.
	if !strings.HasPrefix(gw.lastAuth, "Bearer mqn_") {
		t.Fatalf("auth header: %q", gw.lastAuth)
	}
	if gw.lastBody["agent"] != "atlas" || gw.lastBody["text"] != "hello" {
		t.Fatalf("body: %v", gw.lastBody)
	}

	// Missing required args surface as an isError result.
	resp = rpc(t, c, 4, "tools/call", map[string]any{
		"name": "mq_send_message", "arguments": map[string]any{"agent": "atlas"},
	})
	if resp["result"].(map[string]any)["isError"] != true {
		t.Fatal("missing text not flagged as tool error")
	}
}

func TestToolCall_mqConversationEvents(t *testing.T) {
	gw := &fakeGateway{}
	ts := httptest.NewServer(gw)
	defer ts.Close()
	c := newShim(ts)

	rpc(t, c, 5, "tools/call", map[string]any{
		"name": "mq_conversation_events",
		"arguments": map[string]any{
			"conversation_id": "abc-123", "since": "2026-12-06T12:00:00Z|x",
		},
	})
	if gw.lastMethod != http.MethodGet || gw.lastPath != "/conversations/abc-123/events" {
		t.Fatalf("call went to %s %s", gw.lastMethod, gw.lastPath)
	}
	if !strings.Contains(gw.lastQuery, "since=") {
		t.Fatalf("since not forwarded: %q", gw.lastQuery)
	}

	// conversation_get hits the read form, limit forwarded.
	rpc(t, c, 6, "tools/call", map[string]any{
		"name":      "mq_conversation_get",
		"arguments": map[string]any{"conversation_id": "abc-123", "limit": 10.0},
	})
	if gw.lastPath != "/conversations/abc-123" || !strings.Contains(gw.lastQuery, "limit=10") {
		t.Fatalf("get: %s %q", gw.lastPath, gw.lastQuery)
	}
}

func TestToolCall_mqAskAgent(t *testing.T) {
	gw := &fakeGateway{}
	ts := httptest.NewServer(gw)
	defer ts.Close()
	c := newShim(ts)

	rpc(t, c, 7, "tools/call", map[string]any{
		"name": "mq_ask_agent",
		"arguments": map[string]any{
			"to": "atlas", "question": "?", "timeout_ms": 5000.0,
		},
	})
	if gw.lastPath != "/a2a/ask" || gw.lastBody["to"] != "atlas" {
		t.Fatalf("ask: %s %v", gw.lastPath, gw.lastBody)
	}
	if gw.lastBody["timeout_ms"] != 5000.0 {
		t.Fatalf("timeout not forwarded: %v", gw.lastBody)
	}
}

func TestToolCall_GatewayErrorBecomesIsError(t *testing.T) {
	gw := &fakeGateway{handler: func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"missing scope ask:run"}`))
	}}
	ts := httptest.NewServer(gw)
	defer ts.Close()
	c := newShim(ts)

	resp := rpc(t, c, 8, "tools/call", map[string]any{
		"name":      "mq_ask_agent",
		"arguments": map[string]any{"to": "atlas", "question": "?"},
	})
	result := resp["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("gateway 4xx not surfaced as isError: %v", result)
	}
	content := result["content"].([]any)[0].(map[string]any)
	if !strings.Contains(content["text"].(string), "403") {
		t.Fatalf("error text lacks status: %v", content)
	}
	// The token must never leak into the returned text.
	if strings.Contains(content["text"].(string), "mqn_") {
		t.Fatal("token leaked in tool error text")
	}
}

func TestNotificationsAndErrors(t *testing.T) {
	gw := httptest.NewServer(&fakeGateway{})
	defer gw.Close()
	c := newShim(gw)

	// Notification (no id) → no response.
	if out := c.HandleLine(context.Background(), `{"jsonrpc":"2.0","method":"notifications/initialized"}`); out != "" {
		t.Fatalf("notification answered: %s", out)
	}
	// Malformed line → parse error with null id.
	out := c.HandleLine(context.Background(), `{broken`)
	var resp map[string]any
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("parse-error response not JSON: %v", out)
	}
	if resp["id"] != nil {
		t.Fatalf("parse error id: %v", resp["id"])
	}
	if resp["error"].(map[string]any)["code"].(float64) != codeParse {
		t.Fatalf("parse error code: %v", resp["error"])
	}
	// Unknown method → -32601.
	resp = map[string]any{}
	if err := json.Unmarshal([]byte(c.HandleLine(context.Background(), `{"jsonrpc":"2.0","id":9,"method":"bogus"}`)), &resp); err != nil {
		t.Fatal("unknown method response not JSON")
	}
	if resp["error"].(map[string]any)["code"].(float64) != codeMethod {
		t.Fatalf("unknown method code: %v", resp["error"])
	}
}

func TestRunLoop(t *testing.T) {
	gw := &fakeGateway{}
	ts := httptest.NewServer(gw)
	defer ts.Close()
	c := newShim(ts)

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + ProtocolVersion + `"}}`,
		``,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{broken`,
	}, "\n") + "\n"
	var out strings.Builder
	if err := Run(context.Background(), c, strings.NewReader(in), &out); err != nil {
		t.Fatalf("run: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 { // initialize + tools/list + parse error; notification silent
		t.Fatalf("unexpected response count: %d (%q)", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"protocolVersion"`) || !strings.Contains(lines[1], `"tools"`) {
		t.Fatalf("responses out of order: %q", out.String())
	}
}

func TestToolCall_mqDecideTask(t *testing.T) {
	gw := &fakeGateway{}
	ts := httptest.NewServer(gw)
	defer ts.Close()
	c := newShim(ts)

	resp := rpc(t, c, 9, "tools/call", map[string]any{
		"name": "mq_decide_task",
		"arguments": map[string]any{
			"task_id": "6200b07e", "verb": "approve", "reason": "looks good",
		},
	})
	result := resp["result"].(map[string]any)
	if result["isError"] != false {
		t.Fatalf("isError: %v", result)
	}
	if gw.lastMethod != http.MethodPost || gw.lastPath != "/decision" {
		t.Fatalf("call went to %s %s", gw.lastMethod, gw.lastPath)
	}
	if gw.lastBody["task_id"] != "6200b07e" || gw.lastBody["verb"] != "approve" || gw.lastBody["reason"] != "looks good" {
		t.Fatalf("body: %v", gw.lastBody)
	}

	// Missing required args surface as an isError result.
	resp = rpc(t, c, 10, "tools/call", map[string]any{
		"name": "mq_decide_task", "arguments": map[string]any{"task_id": "6200b07e"},
	})
	if resp["result"].(map[string]any)["isError"] != true {
		t.Fatal("missing verb not flagged as tool error")
	}
}
