package runner

import (
	"strings"
	"testing"
)

// TestProfileTable covers every profile's static fields — a new runner must
// extend this table, not skip it.
func TestProfileTable(t *testing.T) {
	cases := []struct {
		name          string
		wantBinary    string
		wantArgs      []string
		wantEnv       map[string]string
		wantGlob      string
		wantCommand   string
		wantEmptyGlob bool // profile intentionally has no transcript to mirror
	}{
		{
			name:        "claude",
			wantBinary:  "claude",
			wantArgs:    []string{"--dangerously-skip-permissions"},
			wantEnv:     map[string]string{"IS_SANDBOX": "1"},
			wantGlob:    "~/.claude/projects/*/*.jsonl",
			wantCommand: "claude --dangerously-skip-permissions",
		},
		{
			name:       "pi",
			wantBinary: "pi",
			wantArgs: []string{
				"--no-extensions",
				"--extension", "/root/.pi/agent/extensions/read-discipline.ts",
			},
			wantGlob: "~/.pi/agent/sessions/*/*.jsonl",
			// P4-7: placeholder provider keys — the egress proxy replaces the
			// Authorization header host-side (credential_ref ZAI / OPENROUTER).
			wantEnv: map[string]string{
				"ZAI_API_KEY":        "sandbox-egress-placeholder",
				"OPENROUTER_API_KEY": "sandbox-egress-placeholder",
			},
			// MAQ-515: no extension discovery = no extension approval gate can
			// wedge the guest; read-discipline stays explicitly loaded.
			wantCommand: "pi --no-extensions --extension /root/.pi/agent/extensions/read-discipline.ts",
		},
		{
			name:        "opencode",
			wantBinary:  "opencode",
			wantCommand: "opencode",
			// SQLite-backed conversation: no JSONL for the follow channel.
			wantEmptyGlob: true,
		},
		{
			name:        "brisar-bridge",
			wantBinary:  "brisar-bridge",
			wantArgs:    []string{"--serve"},
			wantEnv:     map[string]string{"BRISAR_SANDBOX_ISOLATED": "1"},
			wantGlob:    "~/.brisar-bridge/transcripts/*.jsonl",
			wantCommand: "brisar-bridge --serve",
		},
		{
			name:          "generic",
			wantBinary:    "sh",
			wantArgs:      []string{"-i"},
			wantCommand:   "sh -i",
			wantEmptyGlob: true,
		},
	}
	for _, tc := range cases {
		p, err := Lookup(tc.name)
		if err != nil {
			t.Fatalf("Lookup(%q): %v", tc.name, err)
		}
		if p.Name != tc.name {
			t.Errorf("%s: Name = %q", tc.name, p.Name)
		}
		if p.Binary != tc.wantBinary {
			t.Errorf("%s: Binary = %q, want %q", tc.name, p.Binary, tc.wantBinary)
		}
		if strings.Join(p.Args, " ") != strings.Join(tc.wantArgs, " ") {
			t.Errorf("%s: Args = %v, want %v", tc.name, p.Args, tc.wantArgs)
		}
		if len(p.Env) != len(tc.wantEnv) {
			t.Errorf("%s: Env = %v, want %v", tc.name, p.Env, tc.wantEnv)
		} else {
			for k, v := range tc.wantEnv {
				if p.Env[k] != v {
					t.Errorf("%s: Env[%q] = %q, want %q", tc.name, k, p.Env[k], v)
				}
			}
		}
		if p.TranscriptGlob != tc.wantGlob {
			t.Errorf("%s: TranscriptGlob = %q, want %q", tc.name, p.TranscriptGlob, tc.wantGlob)
		}
		if tc.wantEmptyGlob && p.TranscriptGlob != "" {
			t.Errorf("%s: TranscriptGlob must be empty, got %q", tc.name, p.TranscriptGlob)
		}
		if got := p.Command(); got != tc.wantCommand {
			t.Errorf("%s: Command = %q, want %q", tc.name, got, tc.wantCommand)
		}
	}
}

// TestPiApprovalPolicy pins the MAQ-515 YOLO posture: pi guest spawns
// disable extension discovery (the only source of approval dialogs) while
// keeping the explicitly-loaded read-discipline extension.
func TestPiApprovalPolicy(t *testing.T) {
	p, err := Lookup("pi")
	if err != nil {
		t.Fatalf("Lookup(pi): %v", err)
	}
	cmd := p.Command()
	if !strings.Contains(cmd, "--no-extensions") {
		t.Fatalf("pi guest command lacks --no-extensions: %q", cmd)
	}
	if !strings.Contains(cmd, "--extension /root/.pi/agent/extensions/read-discipline.ts") {
		t.Fatalf("pi guest command must keep read-discipline explicitly loaded: %q", cmd)
	}
	// Guard the intent: no claude-style bypass flag exists for pi.
	if strings.Contains(cmd, "--dangerously-skip-permissions") {
		t.Fatalf("pi has no permission-bypass flag: %q", cmd)
	}
}

func TestLookupUnknownRunner(t *testing.T) {
	if _, err := Lookup("nope"); err == nil {
		t.Fatal("unknown runner accepted")
	} else if !strings.Contains(err.Error(), "nope") || !strings.Contains(err.Error(), "known") {
		t.Fatalf("error should name the runner and the known set: %v", err)
	}
	// Empty name (missing RUNNER_TYPE env) must fail the same way.
	if _, err := Lookup(""); err == nil {
		t.Fatal("empty runner name accepted")
	}
}

func TestNames(t *testing.T) {
	names := Names()
	if len(names) != 5 {
		t.Fatalf("Names = %v, want 5 profiles (P1 added brisar-bridge, ADR-0014)", names)
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] >= names[i] {
			t.Fatalf("Names not sorted: %v", names)
		}
	}
	for _, want := range []string{"brisar-bridge", "claude", "generic", "opencode", "pi"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
			}
		}
		if !found {
			t.Errorf("Names missing %q: %v", want, names)
		}
	}
}
