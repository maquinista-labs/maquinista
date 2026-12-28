package proofcontract

import (
	"strings"
	"testing"
)

func TestValidate_NamedProtocols(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
	}{
		{"go-test", "done\nPROOF: go-test packages=./internal/pipeline,./internal/db"},
		{"host-gate", "resolved\nPROOF: host-gate branch=maq494 sha=3573ab2\nVERDICT: merged"},
		{"docs-check", "docs only\nPROOF: docs-check checks=diff-check,no-workflow-edit,links"},
		{"bold wrappers", "**PROOF: host-gate branch=maq494 sha=3573ab2**\nVERDICT: merged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Validate(tc.text, "merger"); err != nil {
				t.Fatalf("Validate(%q) = %v, want ok", tc.text, err)
			}
		})
	}
}

func TestValidate_RejectsMissingAndImprovisedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"missing", "tests pass\nVERDICT: merged", "no named PROOF"},
		{"unknown protocol", "PROOF: brace-balance files=3", "forbidden evidence class"},
		{"balance script", "I wrote a node brace balance counter\nPROOF: host-gate branch=b sha=1234567", "forbidden evidence"},
		{"interpreter one-liner", "PROOF: host-gate branch=b sha=1234567\nnode -e 'count braces'", "ad-hoc interpreter"},
		{"looks right", "PROOF: go-test packages=./...\nlooks right to me", "looks right"},
		{"workflow push", "PROOF: host-gate branch=.github/workflows/ci.yml sha=1234567", "workflow-file"},
		{"go-test without packages", "PROOF: go-test", "requires packages"},
		{"host-gate without sha", "PROOF: host-gate branch=maq494", "requires branch"},
		{"bad host-gate sha", "PROOF: host-gate branch=maq494 sha=not-a-sha", "not a git commit id"},
		{"docs not enumerated", "PROOF: docs-check checks=diff-check,my-script", "not enumerated"},
		{"docs no checks", "PROOF: docs-check checks=,,,", "at least one enumerated check"},
		{"multiple", "PROOF: go-test packages=./...\nPROOF: host-gate branch=b sha=1234567", "exactly one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Validate(tc.text, "merger")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate(%q) err = %v, want %q", tc.text, err, tc.want)
			}
		})
	}
}
