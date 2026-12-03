//go:build linux

package main

import (
	"os/user"
	"strings"
	"testing"
)

// P4-7 box gate: the guest agent runs as PID 1 under rc.sandbox, whose init
// environment carries no HOME — os.UserHomeDir fails and every "~/..."
// transcript glob passed through literal and matched nothing (the pi session
// file existed in the guest but the mirror never streamed). runnerHome must
// fall back to the passwd database, and expandHome must never hand a literal
// "~/" pattern to the glob when a home can be resolved.
func TestExpandHomeWithoutEnv(t *testing.T) {
	t.Setenv("HOME", "")
	// user.Current under CGO_ENABLED=0 reads /etc/passwd, which CI and the
	// mkrootfs image always ship; guard anyway so a weird container (no
	// passwd entry) skips rather than fails.
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skip("no passwd home for current user; fallback untestable")
	}

	got := expandHome("~/.pi/agent/sessions/*/*.jsonl")
	if strings.HasPrefix(got, "~") {
		t.Fatalf("expandHome returned literal pattern %q with HOME unset", got)
	}
	if want := u.HomeDir + "/.pi/agent/sessions/*/*.jsonl"; got != want {
		t.Fatalf("expandHome = %q, want %q", got, want)
	}
}

func TestExpandHomeHonorsEnv(t *testing.T) {
	t.Setenv("HOME", "/root")
	if got, want := expandHome("~/.claude/projects/*/*.jsonl"), "/root/.claude/projects/*/*.jsonl"; got != want {
		t.Fatalf("expandHome = %q, want %q", got, want)
	}
}

func TestExpandHomePassthrough(t *testing.T) {
	if got, want := expandHome("/work/.claude/projects/*/*.jsonl"), "/work/.claude/projects/*/*.jsonl"; got != want {
		t.Fatalf("expandHome = %q, want %q (absolute must pass through)", got, want)
	}
	if got, want := expandHome("~root/sessions/*.jsonl"), "~root/sessions/*.jsonl"; got != want {
		t.Fatalf("expandHome = %q, want %q (~user form is not ours)", got, want)
	}
}

// Compile-time guard that the fallback stays wired into expandHome.
func TestRunnerHomeResolves(t *testing.T) {
	t.Setenv("HOME", "")
	if runnerHome() == "" {
		t.Fatal("runnerHome returned empty with HOME unset; passwd fallback lost?")
	}
}
