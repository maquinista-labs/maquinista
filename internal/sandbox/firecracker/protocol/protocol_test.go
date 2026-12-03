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

func TestTranscriptFileFrameRoundtrip(t *testing.T) {
	var buf bytes.Buffer
	payload, err := json.Marshal(TranscriptFilePayload{Path: "/root/.claude/projects/x/abc.jsonl"})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameTranscriptFile, payload); err != nil {
		t.Fatal(err)
	}
	typ, got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if typ != FrameTranscriptFile {
		t.Fatalf("type = %#x, want %#x", typ, FrameTranscriptFile)
	}
	var h TranscriptFilePayload
	if err := json.Unmarshal(got, &h); err != nil {
		t.Fatal(err)
	}
	if h.Path != "/root/.claude/projects/x/abc.jsonl" {
		t.Fatalf("path = %q", h.Path)
	}
}

// TestFollowFrameStream documents the follow-channel shape: exactly one
// header frame before the first byte of each file, data frames between.
func TestFollowFrameStream(t *testing.T) {
	var buf bytes.Buffer
	header, _ := json.Marshal(TranscriptFilePayload{Path: "/g/a.jsonl"})
	if err := WriteFrame(&buf, FrameTranscriptFile, header); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameTranscriptData, []byte("line1\n")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameTranscriptData, []byte("line2\n")); err != nil {
		t.Fatal(err)
	}
	header2, _ := json.Marshal(TranscriptFilePayload{Path: "/g/b.jsonl"})
	if err := WriteFrame(&buf, FrameTranscriptFile, header2); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameTranscriptData, []byte("new\n")); err != nil {
		t.Fatal(err)
	}

	var files []string
	var data []byte
	for buf.Len() > 0 {
		typ, payload, err := ReadFrame(&buf)
		if err != nil {
			t.Fatal(err)
		}
		switch typ {
		case FrameTranscriptFile:
			var h TranscriptFilePayload
			if err := json.Unmarshal(payload, &h); err != nil {
				t.Fatal(err)
			}
			files = append(files, h.Path)
		case FrameTranscriptData:
			data = append(data, payload...)
		default:
			t.Fatalf("unexpected frame %#x", typ)
		}
	}
	if got := strings.Join(files, ","); got != "/g/a.jsonl,/g/b.jsonl" {
		t.Fatalf("header frames = %q", got)
	}
	// Data frames concatenate per file; the consumer resets on headers.
	if string(data) != "line1\nline2\nnew\n" {
		t.Fatalf("data = %q", data)
	}
}
