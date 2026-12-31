package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestResolveCommandRegistered is the command half of MAQ-533: the parked-
// task error has always promised `maquinista resolve`.
func TestResolveCommandRegistered(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"resolve"})
	if err != nil {
		t.Fatalf("rootCmd.Find(resolve): %v", err)
	}
	if cmd == nil || cmd.Name() != "resolve" {
		t.Fatalf("resolve command = %v, want a registered root command", cmd)
	}
}

// TestPipelineCommandHintsExist enforces MAQ-533 acceptance #3: every
// `maquinista <command>` hint in non-comment pipeline source must name a
// command that exists in the deployed CLI.
func TestPipelineCommandHintsExist(t *testing.T) {
	files, err := filepath.Glob("../../internal/pipeline/*.go")
	if err != nil {
		t.Fatal(err)
	}
	hint := regexp.MustCompile(`maquinista ([a-z][a-z0-9-]*)`)
	seen := map[string]bool{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(body), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
				continue // prose/comments are not operator-facing hints
			}
			for _, m := range hint.FindAllStringSubmatch(line, -1) {
				seen[m[1]] = true
			}
		}
	}
	if len(seen) == 0 {
		t.Fatal("no pipeline command hints found — the scanner is broken")
	}
	for name := range seen {
		cmd, _, err := rootCmd.Find([]string{name})
		if err != nil || cmd == nil || cmd.Name() != name {
			t.Errorf("pipeline hint `maquinista %s` names a command missing from the CLI (cmd=%v err=%v)", name, cmd, err)
		}
	}
}
