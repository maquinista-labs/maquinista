// Package mcpshim implements the mcp-maquinista stdio shim (ADR-0015
// Option B, shape (a)): a thin MCP server whose tools are 1:1 wrappers
// over the maquinista HTTP gateway. Maquinista stays protocol-pure —
// REST is the contract, MCP is a skin — so this package holds zero
// maquinista logic: it maps tool calls to HTTPS calls and back.
//
// Transport: newline-delimited JSON-RPC 2.0 over stdin/stdout
// (MCP stdio). Hand-rolled: the server-side surface we need
// (initialize, tools/list, tools/call) is small and stable, and the
// shim must stay a one-purpose binary, not a framework.
//
// Secrets doctrine (ADR-0011): MAQUINISTA_TOKEN is read from the
// environment once, kept in the HTTP client only, and NEVER printed —
// error paths report status codes and URLs, nothing else. No secrets
// in transcripts: everything the shim emits into the model context is
// gateway response bodies, which carry no credentials.
package mcpshim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Version is the shim's serverInfo version.
const Version = "0.1.0"

// ProtocolVersion is the MCP revision this shim speaks. The client's
// requested version is honored when it differs (initialize echoes).
const ProtocolVersion = "2024-11-05"

// Client is the gateway-facing half: tool call → HTTP request.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// NewClient builds a shim client. timeout bounds a single tool call
// (ask can legitimately take minutes — the gateway call blocks on the
// agent's reply — so callers pass a generous one).
func NewClient(baseURL, token string, timeout time.Duration) *Client {
	if !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	return &Client{
		BaseURL: baseURL,
		Token:   token,
		HTTP:    &http.Client{Timeout: timeout},
	}
}

// Tool is one MCP tool definition.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// toolDefs is the 1:1 wrapper set (ADR-0015: mq_ask_agent,
// conversation read/append, events poll; task creation is deliberately
// NOT a tool — the client's own ticket skill writes the Linear card).
func toolDefs() []Tool {
	obj := func(required []string, props map[string]any) map[string]any {
		return map[string]any{
			"type":       "object",
			"properties": props,
			"required":   required,
		}
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	num := func(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }

	return []Tool{
		{
			Name: "mq_ask_agent",
			Description: "Ask a maquinista agent a question and block until it replies " +
				"(synchronous AskAgent). Returns the answer text and the conversation id. " +
				"Note: the task record lives in your Linear issue — this is the conversation, not the backlog.",
			InputSchema: obj(
				[]string{"to", "question"},
				map[string]any{
					"to":         str("Target agent id or handle, e.g. \"atlas\""),
					"question":   str("The question or instruction for the agent"),
					"from":       str("Optional sender label (defaults to the token's client name)"),
					"timeout_ms": num("How long to wait for the reply, ms (default 120000)"),
				}),
		},
		{
			Name:        "mq_send_message",
			Description: "Append a message to an agent's inbox (fire-and-forget). Returns the inbox id and the conversation id you can poll with mq_conversation_events.",
			InputSchema: obj(
				[]string{"agent", "text"},
				map[string]any{
					"agent":           str("Target agent id or handle"),
					"text":            str("Message text delivered to the agent"),
					"conversation_id": str("Optional existing conversation to append to (omit → reuse the agent's open gateway conversation)"),
					"external_msg_id": str("Optional idempotency key — replays with the same key collapse to one delivery"),
				}),
		},
		{
			Name:        "mq_conversation_get",
			Description: "Read a conversation: metadata (closed_at, turn_end_at) plus the merged message page, oldest first.",
			InputSchema: obj(
				[]string{"conversation_id"},
				map[string]any{
					"conversation_id": str("Conversation UUID (from mq_send_message / mq_ask_agent)"),
					"limit":           num("Max messages per page (default 100, max 500)"),
				}),
		},
		{
			Name:        "mq_conversation_events",
			Description: "Poll a conversation for NEW events since the previous call. Pass the returned next_cursor as `since` on the next poll; when turn_end_at is set the agent's turn has ended (ADR-0008 completion contract).",
			InputSchema: obj(
				[]string{"conversation_id"},
				map[string]any{
					"conversation_id": str("Conversation UUID"),
					"since":           str("Cursor from the previous poll's next_cursor (omit → from the beginning)"),
					"limit":           num("Max events per page (default 100, max 500)"),
				}),
		},
		{
			Name: "mq_decide_task",
			Description: "Decide a parked (pending_approval) task through the same state-machine transitions the Telegram card uses. " +
				"Verbs: approve (accept the current head → ready_to_merge; optional decision=head|reround), " +
				"reject (terminal rejection), resume (another implementor round → ready), or cancel (terminal cancellation). " +
				"Returns the task id and its new status. The task record itself remains the Linear issue.",
			InputSchema: obj(
				[]string{"task_id", "verb"},
				map[string]any{
					"task_id":  str("Task id or unique prefix"),
					"verb":     map[string]any{"type": "string", "enum": []string{"approve", "reject", "resume", "cancel"}, "description": "Decision to apply"},
					"reason":   str("Optional human reason recorded on the transition"),
					"decision": map[string]any{"type": "string", "enum": []string{"head", "reround"}, "description": "Approve sub-decision: head (default) or another round"},
				}),
		},
		{
			Name:        "mq_task_decision",
			Description: "Alias of mq_decide_task: approve/reject/resume/cancel a parked task and return its new status.",
			InputSchema: obj(
				[]string{"task_id", "verb"},
				map[string]any{
					"task_id":  str("Task id or unique prefix"),
					"verb":     map[string]any{"type": "string", "enum": []string{"approve", "reject", "resume", "cancel"}, "description": "Decision to apply"},
					"reason":   str("Optional human reason recorded on the transition"),
					"decision": map[string]any{"type": "string", "enum": []string{"head", "reround"}, "description": "Approve sub-decision: head (default) or another round"},
				}),
		},
	}
}

// ────────────────────────────────────────────────────────────────────
// JSON-RPC layer

// rpcRequest is one inbound JSON-RPC 2.0 message.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// rpcError is the JSON-RPC error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Standard JSON-RPC error codes used here.
const (
	codeParse    = -32700
	codeInvalid  = -32602
	codeMethod   = -32601
	codeInternal = -32603
)

// HandleLine processes one inbound JSON-RPC message and returns the
// outbound response line ("" for notifications — no id, no response).
func (c *Client) HandleLine(ctx context.Context, line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	var req rpcRequest
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		return marshalResponse(nil, nil, &rpcError{Code: codeParse, Message: "parse error: " + err.Error()})
	}
	if req.ID == nil {
		return "" // notification — never answered
	}
	result, rpcErr := c.dispatch(ctx, req.Method, req.Params)
	if rpcErr != nil {
		return marshalResponse(req.ID, nil, rpcErr)
	}
	return marshalResponse(req.ID, result, nil)
}

func marshalResponse(id json.RawMessage, result, rpcErr any) string {
	// Preserve the request id verbatim (number, string, null).
	if id == nil {
		id = json.RawMessage("null")
	}
	var body map[string]any
	if rpcErr != nil {
		body = map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcErr}
	} else {
		body = map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
	}
	b, err := json.Marshal(body)
	if err != nil {
		b, _ = json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": id,
			"error": &rpcError{Code: codeInternal, Message: "response marshal failed"},
		})
	}
	return string(b)
}

// dispatch routes one RPC method.
func (c *Client) dispatch(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		version := ProtocolVersion
		if p.ProtocolVersion != "" {
			version = p.ProtocolVersion // echo the client's revision
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{
				"name":    "mcp-maquinista",
				"version": Version,
			},
		}, nil
	case "notifications/initialized", "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": toolDefs()}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &rpcError{Code: codeInvalid, Message: "bad params: " + err.Error()}
		}
		text, isErr := c.callTool(ctx, p.Name, p.Arguments)
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		}, nil
	default:
		return nil, &rpcError{Code: codeMethod, Message: "method not found: " + method}
	}
}

// callTool executes one tool call. Tool-level failures (gateway 4xx/5xx,
// network) come back as isError results — the model can read and react —
// not as protocol errors.
func (c *Client) callTool(ctx context.Context, name string, args json.RawMessage) (string, bool) {
	var a map[string]any
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "invalid tool arguments: " + err.Error(), true
		}
	}
	argStr := func(k string) string { s, _ := a[k].(string); return s }
	argNum := func(k string) (int64, bool) {
		v, ok := a[k].(float64)
		return int64(v), ok
	}

	switch name {
	case "mq_ask_agent":
		to, question := argStr("to"), argStr("question")
		if to == "" || question == "" {
			return "mq_ask_agent requires `to` and `question`", true
		}
		body := map[string]any{"to": to, "question": question}
		if v := argStr("from"); v != "" {
			body["from"] = v
		}
		if v, ok := argNum("timeout_ms"); ok {
			body["timeout_ms"] = v
			// Extend the HTTP budget to cover the agent's own timeout.
			c.HTTP.Timeout = time.Duration(v)*time.Millisecond + 15*time.Second
		}

		return c.postJSON(ctx, "/a2a/ask", body)

	case "mq_send_message":
		agent, text := argStr("agent"), argStr("text")
		if agent == "" || text == "" {
			return "mq_send_message requires `agent` and `text`", true
		}
		body := map[string]any{"agent": agent, "text": text}
		if v := argStr("conversation_id"); v != "" {
			body["conversation_id"] = v
		}
		if v := argStr("external_msg_id"); v != "" {
			body["external_msg_id"] = v
		}
		return c.postJSON(ctx, "/inbox", body)

	case "mq_decide_task", "mq_task_decision", "mq_decision":
		taskID, verb := argStr("task_id"), argStr("verb")
		if taskID == "" || verb == "" {
			return name + " requires `task_id` and `verb`", true
		}
		body := map[string]any{"task_id": taskID, "verb": verb}
		if v := argStr("reason"); v != "" {
			body["reason"] = v
		}
		if v := argStr("decision"); v != "" {
			body["decision"] = v
		}
		return c.postJSON(ctx, "/decision", body)

	case "mq_conversation_get", "mq_conversation_events":
		convID := argStr("conversation_id")
		if convID == "" {
			return name + " requires `conversation_id`", true
		}
		q := ""
		if name == "mq_conversation_events" {
			if v := argStr("since"); v != "" {
				q = "?since=" + url.QueryEscape(v)
			}
		}
		if v, ok := argNum("limit"); ok {
			sep := "?"
			if q != "" {
				sep = "&"
			}
			q += sep + "limit=" + fmt.Sprint(v)
		}
		if name == "mq_conversation_events" {
			return c.getJSON(ctx, "/conversations/"+url.PathEscape(convID)+"/events"+q)
		}
		return c.getJSON(ctx, "/conversations/"+url.PathEscape(convID)+q)

	default:
		return "unknown tool: " + name, true
	}
}

// ────────────────────────────────────────────────────────────────────
// Gateway HTTP calls — the whole "business logic" of the shim.

func (c *Client) postJSON(ctx context.Context, path string, body map[string]any) (string, bool) {
	b, err := json.Marshal(body)
	if err != nil {
		return "marshal request: " + err.Error(), true
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+strings.TrimPrefix(path, "/"), bytes.NewReader(b))
	if err != nil {
		return "build request: " + err.Error(), true
	}
	return c.do(req)
}

func (c *Client) getJSON(ctx context.Context, path string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+strings.TrimPrefix(path, "/"), nil)
	if err != nil {
		return "build request: " + err.Error(), true
	}
	return c.do(req)
}

// do sends one authenticated gateway request and renders the response.
// The token appears ONLY in the Authorization header — never in logs,
// errors or the returned text.
func (c *Client) do(req *http.Request) (string, bool) {
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "gateway unreachable: " + err.Error(), true
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "gateway response read failed", true
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(payload))
		if msg == "" {
			msg = fmt.Sprintf("gateway returned HTTP %d with no body", resp.StatusCode)
		}
		return fmt.Sprintf("gateway error (HTTP %d): %s", resp.StatusCode, msg), true
	}
	return string(payload), false
}

// Run reads newline-delimited JSON-RPC from in, writes responses to
// out, and blocks until in is closed or ctx is cancelled. Malformed
// lines answer with a JSON-RPC parse error (id null) rather than
// dying — a chatty client must not kill the session.
func Run(ctx context.Context, c *Client, in io.Reader, out io.Writer) error {
	reader := bufio.NewReader(in)
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Last line without trailing newline still counts.
				if strings.TrimSpace(line) != "" {
					if resp := c.HandleLine(ctx, line); resp != "" {
						fmt.Fprintln(out, resp)
					}
				}
				return nil
			}
			return err
		}
		if resp := c.HandleLine(ctx, line); resp != "" {
			if _, werr := fmt.Fprintln(out, resp); werr != nil {
				return werr
			}
		}
	}
}
