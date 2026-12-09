package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// Tests for the MAQ-303 completion-channel wire format (port 5005): the
// parse/validation contract the host listener (and cmd/vsockdone's
// self-check) rely on. The guest is untrusted — every cap here is a
// boundary the listener's tests also exercise end-to-end over a socket.

func mustParse(t *testing.T, line string) DoneEnvelope {
	t.Helper()
	env, err := ParseDoneEnvelope([]byte(line))
	if err != nil {
		t.Fatalf("ParseDoneEnvelope(%s): %v", line, err)
	}
	return env
}

func TestParseDoneEnvelope_Done(t *testing.T) {
	env := mustParse(t, `{"type":"done","task":"367d7a8c","proof":"tests green","pr":"","seq":3}`)
	if env.Type != EnvelopeDone || env.Task != "367d7a8c" || env.Proof != "tests green" || env.Seq != 3 {
		t.Fatalf("round-trip mismatch: %+v", env)
	}
}

func TestParseDoneEnvelope_PRCreate(t *testing.T) {
	env := mustParse(t, `{"type":"pr_create","task":"t1","title":"My PR","body":"lines","seq":1}`)
	if env.Type != EnvelopePRCreate || env.Title != "My PR" || env.Body != "lines" {
		t.Fatalf("round-trip mismatch: %+v", env)
	}
}

func TestParseDoneEnvelope_SeqDefaultsToOne(t *testing.T) {
	// Absent or zero seq means single-shot; the envelope is normalized so
	// dedupe keys are stable either way.
	env := mustParse(t, `{"type":"done","task":"t1","proof":"p"}`)
	if env.Seq != 1 {
		t.Fatalf("seq = %d, want 1", env.Seq)
	}
	env = mustParse(t, `{"type":"done","task":"t1","proof":"p","seq":0}`)
	if env.Seq != 1 {
		t.Fatalf("seq 0 normalized to %d, want 1", env.Seq)
	}
}

func TestParseDoneEnvelope_Refusals(t *testing.T) {
	cases := map[string]string{
		"unknown type":       `{"type":"nudge","task":"t1"}`,
		"missing type":       `{"task":"t1","proof":"p"}`,
		"missing task":       `{"type":"done","proof":"p"}`,
		"empty task":         `{"type":"done","task":"","proof":"p"}`,
		"done without proof": `{"type":"done","task":"t1","proof":""}`,
		"blank proof":        `{"type":"done","task":"t1","proof":"   "}`,
		"not json":           `this is not json`,
		"two json values":    `{"type":"done","task":"t1","proof":"p"} {"type":"done","task":"t2","proof":"q"}`,
		"task over cap":      `{"type":"done","task":"` + strings.Repeat("x", MaxTaskIDLen+1) + `","proof":"p"}`,
		"proof over cap":     `{"type":"done","task":"t1","proof":"` + strings.Repeat("x", MaxProofLen+1) + `"}`,
		"pr over cap":        `{"type":"done","task":"t1","proof":"p","pr":"` + strings.Repeat("x", MaxPRLen+1) + `"}`,
		"title over cap":     `{"type":"pr_create","task":"t1","title":"` + strings.Repeat("x", MaxTitleLen+1) + `"}`,
		"body over cap":      `{"type":"pr_create","task":"t1","body":"` + strings.Repeat("x", MaxBodyLen+1) + `"}`,
		"empty json":         `{}`,
	}
	for name, line := range cases {
		if _, err := ParseDoneEnvelope([]byte(line)); err == nil {
			t.Errorf("%s: ParseDoneEnvelope accepted %q", name, line)
		}
	}
}

func TestParseDoneEnvelope_ProofCapBoundaryAccepted(t *testing.T) {
	// Exactly at cap is fine — the caps are inclusive bounds.
	line := `{"type":"done","task":"` + strings.Repeat("x", MaxTaskIDLen) + `","proof":"` + strings.Repeat("p", MaxProofLen) + `"}`
	if env := mustParse(t, line); len(env.Proof) != MaxProofLen {
		t.Fatalf("proof len = %d, want %d", len(env.Proof), MaxProofLen)
	}
}

func TestDoneAckJSONShape(t *testing.T) {
	// The ack contract the guest wrapper parses: ok, duplicate, status,
	// pr, error — omitempty keeps duplicates and refusals distinguishable.
	b, err := json.Marshal(DoneAck{OK: true, Duplicate: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := raw["duplicate"]; !ok {
		t.Fatalf("duplicate ack lost the field: %s", b)
	}
	if _, ok := raw["status"]; ok {
		t.Fatalf("zero-value status must be omitted: %s", b)
	}

	b, err = json.Marshal(DoneAck{OK: false, Error: "nope"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"ok":false`) || !strings.Contains(string(b), `"error":"nope"`) {
		t.Fatalf("refusal ack shape wrong: %s", b)
	}
}
