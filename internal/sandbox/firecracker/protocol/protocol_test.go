package protocol

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestFrameRoundtrip(t *testing.T) {
	cases := [][]byte{
		nil,
		{},
		[]byte("hello\n"),
		bytes.Repeat([]byte{0xFF}, 64<<10),
	}
	for i, want := range cases {
		var buf bytes.Buffer
		if err := WriteFrame(&buf, FrameOutput, want); err != nil {
			t.Fatalf("case %d: WriteFrame: %v", i, err)
		}
		typ, got, err := ReadFrame(&buf)
		if err != nil {
			t.Fatalf("case %d: ReadFrame: %v", i, err)
		}
		if typ != FrameOutput {
			t.Fatalf("case %d: type = %#x, want %#x", i, typ, FrameOutput)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("case %d: payload len %d, want %d", i, len(got), len(want))
		}
	}
}

func TestReadFrameRejectsOversized(t *testing.T) {
	// Header claims a payload bigger than MaxPayload: desynced stream, must
	// error instead of allocating.
	var buf bytes.Buffer
	head := make([]byte, HeaderLen)
	head[0] = FrameOutput
	head[1] = 0x80 // 2 GiB declared
	buf.Write(head)
	if _, _, err := ReadFrame(&buf); err == nil {
		t.Fatal("oversized declared length accepted")
	}
}

func TestReadFrameTruncatedPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, FrameStdin, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(buf.Bytes()[:HeaderLen+1]) // header + 1 of 3 bytes
	if _, _, err := ReadFrame(r); err == nil {
		t.Fatal("truncated payload accepted")
	}
}

func TestPTYRequestJSON(t *testing.T) {
	line := `{"cmd":["claude","--dangerously-skip-permissions"],"cwd":"/workspace","rows":40,"cols":120,"env":{"TERM":"xterm-256color","ANTHROPIC_API_KEY":"x"},"attach":false}`
	var req PTYRequest
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Cmd) != 2 || req.Cmd[0] != "claude" || req.Cwd != "/workspace" ||
		req.Rows != 40 || req.Cols != 120 || req.Env["TERM"] != "xterm-256color" {
		t.Fatalf("unexpected parse: %+v", req)
	}
	var attach PTYRequest
	if err := json.Unmarshal([]byte(`{"attach":true}`), &attach); err != nil {
		t.Fatal(err)
	}
	if !attach.Attach || attach.Cmd != nil {
		t.Fatalf("unexpected attach parse: %+v", attach)
	}
}

func TestFollowRequestJSON(t *testing.T) {
	var req FollowRequest
	if err := json.Unmarshal([]byte(`{"path":"/root/.claude/projects/-workspace/a.jsonl","offset":4096}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Path == "" || req.Offset != 4096 {
		t.Fatalf("unexpected parse: %+v", req)
	}
}

func TestStatusAndExitPayloads(t *testing.T) {
	st, _ := json.Marshal(StatusPayload{OK: true, Attached: true})
	if !strings.Contains(string(st), `"attached":true`) {
		t.Fatalf("status marshal: %s", st)
	}
	ex, _ := json.Marshal(ExitPayload{Code: 7})
	if !strings.Contains(string(ex), `"code":7`) {
		t.Fatalf("exit marshal: %s", ex)
	}
	// Error omitted when empty (keeps frames small).
	st2, _ := json.Marshal(StatusPayload{OK: false})
	if strings.Contains(string(st2), "error") {
		t.Fatalf("empty error should be omitted: %s", st2)
	}
}

func TestWriteFrameRejectsOversizedPayload(t *testing.T) {
	if err := WriteFrame(io.Discard, FrameStdin, make([]byte, MaxPayload+1)); err == nil {
		t.Fatal("oversized payload accepted")
	}
}
