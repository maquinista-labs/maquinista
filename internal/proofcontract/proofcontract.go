// Package proofcontract defines the NAMED proof protocols pipeline roles use
// to close a round (MAQ-494). The problem it closes: with no definition of
// "proof" for a sandbox leg, a merger invented evidence (a node brace-balance
// counter, a workflow-file push) and the proof story varied per session.
//
// Three protocols cover the common task shapes:
//
//	go-test     — a Go toolchain is present: build, vet and test on the named
//	              packages passed at HEAD.
//	host-gate   — no toolchain (sandbox VM): the pushed tree is the hand-off;
//	              the host pre-review/merge gate runs build+vet+test on
//	              origin/<branch>. Names the pushed branch and commit.
//	docs-check  — docs/config-only change: only the ENUMERATED structural
//	              checks below, never an ad-hoc script.
//
// The package is deliberately pure: it parses and validates a proof
// statement; it never runs anything. The merge gate and the merger verdict
// pass consume Validate, so a round whose proof does not match a named
// protocol is gate-red. Following ADR-0031/MAQ-471, this is a contract
// denylist, not proof that the named command actually ran — the host gates
// remain the sound outer loop.
package proofcontract

import (
	"fmt"
	"regexp"
	"strings"
)

// Named protocols. Keep these literals frozen: souls and prompts name them.
const (
	ProtocolGoTest    = "go-test"
	ProtocolHostGate  = "host-gate"
	ProtocolDocsCheck = "docs-check"
)

// StructuralCheck is one enumerated docs-check item. An allowlist (rather
// than free-form script names) is what makes docs-check a named protocol,
// not an improvisation channel.
const (
	CheckDiffCheck      = "diff-check"
	CheckDiffScope      = "diff-scope"
	CheckNoWorkflowEdit = "no-workflow-edit"
	CheckLinks          = "links"
	CheckYAMLParse      = "yaml-parse"
	CheckFileExistsPref = "file-exists:"
)

// structuralChecks is the docs-check allowlist.
var structuralChecks = map[string]bool{
	CheckDiffCheck:      true,
	CheckDiffScope:      true,
	CheckNoWorkflowEdit: true,
	CheckLinks:          true,
	CheckYAMLParse:      true,
}

// Statement is one parsed `PROOF:` line.
type Statement struct {
	Protocol string
	Fields   map[string]string
	Raw      string
}

// Field returns a proof field ("" when absent).
func (s Statement) Field(name string) string { return s.Fields[name] }

// ContractText is the shared prose every role soul and round prompt carries.
// Keep it in sync with the migration that updates the soul templates.
const ContractText = "NAMED PROOF PROTOCOL (MAQ-494) — every builder/fixer completion summary and merger verdict carries exactly one literal line `PROOF: <protocol> ...`; prose that merely claims a PROOF line exists is not proof and MUST embed the line itself:\n" +
	"- `PROOF: go-test packages=<comma-separated packages>` — run the proof where the change lives: `go build ./...`, `go vet` and `go test` on those packages passed at HEAD. The sandbox rootfs bakes go/make/python3/psql with module-proxy egress (MAQ-492), so a sandbox leg runs this in-guest.\n" +
	"- `PROOF: host-gate branch=<branch> sha=<pushed-commit>` — explicit fallback ONLY for a substrate with no toolchain (an image that predates MAQ-492): the push is the hand-off and the host pre-review/merge gate runs build+vet+test on origin/<branch>. Never delegate when `go` is present.\n" +
	"- `PROOF: docs-check checks=<comma-separated checks>` — docs/config-only change; checks come ONLY from the enumerated set: diff-check, diff-scope, no-workflow-edit, links, yaml-parse, file-exists:<path>.\n" +
	"FORBIDDEN as evidence: ad-hoc brace/bracket/paren balance or counting scripts; pushing/editing .github/workflows/* as proof; \"looks right\"/\"seems fine\"/visual claims; line/word counts or file existence alone. If no named protocol fits, stop and report — never invent one."

// proofLineRe accepts the plain line and markdown-bold wrappers, matching the
// verdict parsers' tolerance (models sometimes emphasize contract lines).
var proofLineRe = regexp.MustCompile(`(?m)^[ \t]*\*{0,2}[ \t]*PROOF:[ \t]*(.+?)[ \t]*$`)

// forbiddenTextRules are the improvised-evidence classes that are never
// proof. They are checked against the whole completion/verdict text; the
// workflow-file rule is proof-line-only (a merger may legitimately mention a
// workflow file it resolved without offering it as evidence).
var forbiddenTextRules = []struct {
	name string
	re   *regexp.Regexp
}{
	{"ad-hoc brace/bracket/paren balance or counting script", regexp.MustCompile(`(?i)\b(brace|bracket|paren|parenthes)[-_ ]?(balance|count|counter|matching)\b`)},
	{"ad-hoc interpreter one-liner", regexp.MustCompile(`(?i)\b(node|python[0-9.]*|perl|ruby)\s+-(e|c)\b`)},
	{"line/word count evidence", regexp.MustCompile(`(?i)\b(wc\s+-l|line[ -]?count|word[ -]?count)\b`)},
	{"visual/manual \"looks right\" claim", regexp.MustCompile(`(?i)\b(looks? (right|good|fine|correct)|seems? (right|fine|correct|ok)|appears? (right|correct)|manually verified)\b`)},
	{"ad-hoc structural script", regexp.MustCompile(`(?i)\bad[- ]hoc\b.*\b(balance|count|counter|script)\b`)},
}

var workflowFileRe = regexp.MustCompile(`(?i)\.github/workflows/`)

// ParseProofLines returns every `PROOF:` line in text.
func ParseProofLines(text string) ([]Statement, error) {
	matches := proofLineRe.FindAllStringSubmatch(text, -1)
	out := make([]Statement, 0, len(matches))
	for _, m := range matches {
		raw := strings.TrimSpace(m[1])
		raw = strings.TrimSpace(strings.TrimSuffix(raw, "**"))
		tokens := strings.Fields(raw)
		if len(tokens) == 0 {
			return nil, fmt.Errorf("empty PROOF line")
		}
		st := Statement{Protocol: tokens[0], Fields: map[string]string{}, Raw: raw}
		for _, tok := range tokens[1:] {
			key, val, ok := strings.Cut(tok, "=")
			if !ok || strings.TrimSpace(key) == "" || strings.TrimSpace(val) == "" {
				return nil, fmt.Errorf("PROOF field %q must be key=value", tok)
			}
			if _, dup := st.Fields[key]; dup {
				return nil, fmt.Errorf("duplicate PROOF field %q", key)
			}
			st.Fields[key] = val
		}
		out = append(out, st)
	}
	return out, nil
}

// Validate enforces exactly one named PROOF line and rejects every forbidden
// improvised-evidence class. role is used only in error text.
func Validate(text, role string) (Statement, error) {
	stmts, err := ParseProofLines(text)
	if err != nil {
		return Statement{}, fmt.Errorf("proof contract: %w", err)
	}
	if len(stmts) == 0 {
		return Statement{}, fmt.Errorf("proof contract: %s round carries no named PROOF line (one of: %s, %s, %s)", role, ProtocolGoTest, ProtocolHostGate, ProtocolDocsCheck)
	}
	if len(stmts) > 1 {
		return Statement{}, fmt.Errorf("proof contract: %s round carries %d PROOF lines — exactly one named protocol is required", role, len(stmts))
	}
	st := stmts[0]

	for _, rule := range forbiddenTextRules {
		if loc := rule.re.FindString(text); loc != "" {
			return Statement{}, fmt.Errorf("proof contract: forbidden evidence class (%s) in %s round: %q", rule.name, role, loc)
		}
	}
	if workflowFileRe.MatchString(st.Raw) {
		return Statement{}, fmt.Errorf("proof contract: forbidden evidence class (workflow-file push) in PROOF line — .github/workflows/* is never proof")
	}

	switch st.Protocol {
	case ProtocolGoTest:
		if st.Field("packages") == "" {
			return Statement{}, fmt.Errorf("proof contract: go-test requires packages=<comma-separated packages>")
		}
	case ProtocolHostGate:
		if st.Field("branch") == "" || st.Field("sha") == "" {
			return Statement{}, fmt.Errorf("proof contract: host-gate requires branch=<branch> sha=<pushed-commit>")
		}
		if !regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`).MatchString(st.Field("sha")) {
			return Statement{}, fmt.Errorf("proof contract: host-gate sha=%q is not a git commit id", st.Field("sha"))
		}
	case ProtocolDocsCheck:
		checks := strings.Split(st.Field("checks"), ",")
		if strings.TrimSpace(st.Field("checks")) == "" {
			return Statement{}, fmt.Errorf("proof contract: docs-check requires checks=<comma-separated enumerated checks>")
		}
		valid := 0
		for _, c := range checks {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			if structuralChecks[c] || strings.HasPrefix(c, CheckFileExistsPref) && len(c) > len(CheckFileExistsPref) {
				valid++
				continue
			}
			return Statement{}, fmt.Errorf("proof contract: docs-check %q is not enumerated (allowed: diff-check, diff-scope, no-workflow-edit, links, yaml-parse, file-exists:<path>)", c)
		}
		if valid == 0 {
			return Statement{}, fmt.Errorf("proof contract: docs-check requires at least one enumerated check (allowed: diff-check, diff-scope, no-workflow-edit, links, yaml-parse, file-exists:<path>)")
		}
	default:
		return Statement{}, fmt.Errorf("proof contract: unknown protocol %q (one of: %s, %s, %s)", st.Protocol, ProtocolGoTest, ProtocolHostGate, ProtocolDocsCheck)
	}
	return st, nil
}
