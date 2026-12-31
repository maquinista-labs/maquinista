package monitor

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ExtractToolInput extracts a human-readable summary from tool input JSON.
// Works for Claude (PascalCase), OpenCode (lowercase) and pi tool names.
func ExtractToolInput(toolName string, inputJSON json.RawMessage) string {
	if inputJSON == nil {
		return ""
	}

	var input map[string]json.RawMessage
	if err := json.Unmarshal(inputJSON, &input); err != nil {
		return ""
	}

	name := strings.ToLower(strings.ReplaceAll(toolName, "-", "_"))
	switch name {
	case "read", "read_file":
		return jsonStringAny(input, "file_path", "path", "filePath")
	case "write", "write_file":
		return jsonStringAny(input, "file_path", "path", "filePath")
	case "edit", "edit_file":
		return jsonStringAny(input, "file_path", "path", "filePath")
	case "multiedit":
		return jsonStringAny(input, "filePath", "file_path", "path")
	case "bash":
		cmd := jsonStringAny(input, "command", "cmd")
		if len(cmd) > 100 {
			cmd = cmd[:100] + "..."
		}
		return cmd
	case "grep":
		return jsonStringAny(input, "pattern", "query")
	case "glob":
		return jsonStringAny(input, "pattern", "path")
	case "find":
		return jsonStringAny(input, "pattern", "query")
	case "list", "ls":
		return jsonStringAny(input, "path", "file_path")
	case "task":
		return jsonStringAny(input, "description", "prompt")
	case "webfetch", "web_fetch":
		return jsonString(input["url"])
	case "websearch", "web_search", "codesearch", "code_search":
		return jsonStringAny(input, "query", "pattern")
	case "question":
		return extractQuestionSummary(input["questions"])
	case "askuserquestion", "ask_user_question":
		return "interactive"
	case "todoread", "todo_read":
		return ""
	case "todowrite", "todo_write":
		return extractTodoSummary(input["todos"])
	case "batch":
		return extractBatchSummary(input["tool_calls"])
	case "apply_patch", "applypatch":
		patch := jsonStringAny(input, "patchText", "patch", "input")
		if len(patch) > 80 {
			patch = patch[:80] + "..."
		}
		return patch
	case "exitplanmode", "exit_plan_mode", "plan_exit":
		return "plan"
	case "skill":
		return jsonStringAny(input, "skill", "name")
	default:
		return ""
	}
}

// jsonStringAny returns the first non-empty string value among keys.
func jsonStringAny(input map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		if s := jsonString(input[key]); s != "" {
			return s
		}
	}
	return ""
}

// extractQuestionSummary extracts the first question text from a questions array.
func extractQuestionSummary(raw json.RawMessage) string {
	if raw == nil {
		return ""
	}
	var questions []struct {
		Question string `json:"question"`
	}
	if err := json.Unmarshal(raw, &questions); err != nil {
		return ""
	}
	if len(questions) == 0 {
		return ""
	}
	q := questions[0].Question
	if len(q) > 80 {
		q = q[:80] + "..."
	}
	if len(questions) > 1 {
		q += fmt.Sprintf(" (+%d more)", len(questions)-1)
	}
	return q
}

// extractTodoSummary summarizes a todos array.
func extractTodoSummary(raw json.RawMessage) string {
	if raw == nil {
		return ""
	}
	var todos []json.RawMessage
	if err := json.Unmarshal(raw, &todos); err != nil {
		return ""
	}
	return fmt.Sprintf("%d items", len(todos))
}

// extractBatchSummary summarizes a batch tool_calls array.
func extractBatchSummary(raw json.RawMessage) string {
	if raw == nil {
		return ""
	}
	var calls []struct {
		Tool string `json:"tool"`
	}
	if err := json.Unmarshal(raw, &calls); err != nil {
		return ""
	}
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		if c.Tool != "" {
			names = append(names, c.Tool)
		}
	}
	if len(names) == 0 {
		return fmt.Sprintf("%d calls", len(calls))
	}
	return strings.Join(names, ", ")
}
