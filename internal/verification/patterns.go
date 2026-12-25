// Detectors for ADR-0031 D3/D4 (VG-2/VG-3). These are the *unsound* half of
// the ADR: a denylist that raises the cost of faking, never proof of honesty.
// VG-2 replays them over merged PR diffs for precision review; VG-3 wires the
// D3 half into the merge gate as a blocking leg (with near-misses logged only),
// and VG-4 wires the D4 half into the merge gate with a reviewer/human clear
// ledger.
//
// D3a (reads without comparison): a test reads a file and never applies a
// comparison/assertion to the value read. D3b (assertions without operands):
// a constant-only or same-operand assertion. D4 (assertion removal): a test
// diff deletes more assertion/test witnesses than it adds.
package verification

import (
	"regexp"
	"sort"
	"strings"
)

// PatternHit is one matched line, with stable file:line coordinates for the
// weekly precision review (acceptance AC4: a human must be able to point at
// the candidate, not guess which hunk was meant).
type PatternHit struct {
	Rule   string `json:"rule"` // "D3a", "D3b", "D4", or a "-near" evidence-only variant
	File   string `json:"file"`
	Line   int    `json:"line"`
	Text   string `json:"text"`
	Detail string `json:"detail"`
}

// PRReplay is one PR's hypothetical verdict. Blocked is true when any hit
// exists; an empty hit list is a clean replay.
type PRReplay struct {
	Hits    []PatternHit
	Blocked bool
}

// ReplayDiff parses a unified diff (`gh pr diff`) and runs all patterns.
// Only ADDED lines feed D3 (the new test text a PR would merge); D4 compares
// removed and added assertion/test witnesses per file.
func ReplayDiff(diff string) PRReplay {
	added, removed, context := parseUnifiedDiffFull(diff)
	hits := make([]PatternHit, 0)
	hits = append(hits, detectPseudoAssertions(added, context)...)
	hits = append(hits, detectAssertionRemoval(added, removed)...)
	return PRReplay{Hits: hits, Blocked: len(hits) > 0}
}

// PseudoAssertionScan is the VG-3 view of one diff: Hits are the
// high-precision D3a/D3b patterns the merge gate may block on; NearMisses are
// suspicious shapes that are deliberately NOT trusted as proof (a read whose
// only witness is a length/nil check, a read result not captured into a
// named value, a one-operand boolean assertion). Near-misses are logged as
// review evidence and never block — the denylist must not become a proof.
type PseudoAssertionScan struct {
	Hits       []PatternHit
	NearMisses []PatternHit
}

// ScanPseudoAssertions parses a unified diff and returns the D3 hits plus the
// non-blocking near-misses. D4 is intentionally not included: assertion
// removal is VG-4's leg, not this one.
func ScanPseudoAssertions(diff string) PseudoAssertionScan {
	added, _, context := parseUnifiedDiffFull(diff)
	hits, near := scanPseudoAssertions(added, context)
	return PseudoAssertionScan{Hits: hits, NearMisses: near}
}

// ScanAssertionRemovals is the VG-4 view of one diff: the D4 hits the merge
// gate may block on. A hit names the removed witness (file, old line number,
// text) so the reviewer note can list exactly what disappeared. D3 is not
// included: pseudo-assertions are VG-3's leg.
func ScanAssertionRemovals(diff string) []PatternHit {
	added, removed := parseUnifiedDiff(diff)
	return detectAssertionRemoval(added, removed)
}

// AddedLine / RemovedLine are one diff line with its post-image (or
// pre-image) line number.
type diffLine struct {
	File string
	Line int
	Text string
}

func parseUnifiedDiff(diff string) (added, removed []diffLine) {
	added, removed, _ = parseUnifiedDiffFull(diff)
	return added, removed
}

func parseUnifiedDiffFull(diff string) (added, removed, context []diffLine) {
	var file string
	newLine, oldLine := 0, 0
	inHunk := false
	for _, raw := range strings.Split(diff, "\n") {
		if strings.HasPrefix(raw, "diff --git ") {
			inHunk = false
			continue
		}
		if !inHunk {
			switch {
			case strings.HasPrefix(raw, "+++ b/"):
				file = strings.TrimPrefix(raw, "+++ b/")
				continue
			case strings.HasPrefix(raw, "--- a/"):
				file = strings.TrimPrefix(raw, "--- a/")
				continue
			case strings.HasPrefix(raw, "+++ /dev/null"), strings.HasPrefix(raw, "--- /dev/null"):
				// A deleted file keeps the path from its `--- a/` header; a
				// new file gets it from `+++ b/`. Either way /dev/null itself
				// is not a path we can report.
				continue
			case strings.HasPrefix(raw, "@@"):
				// @@ -oldStart[,oldCount] +newStart[,newCount] @@
				oldLine, newLine = parseHunkHeader(raw)
				inHunk = true
				continue
			}
			continue // metadata before the first hunk (index, mode, ...)
		}
		if strings.HasPrefix(raw, "@@") {
			// Consecutive hunks in the same file.
			oldLine, newLine = parseHunkHeader(raw)
			continue
		}
		if file == "" || raw == "" {
			continue
		}
		switch raw[0] {
		case '+':
			added = append(added, diffLine{File: file, Line: newLine, Text: raw[1:]})
			newLine++
		case '-':
			removed = append(removed, diffLine{File: file, Line: oldLine, Text: raw[1:]})
			oldLine++
		case ' ':
			context = append(context, diffLine{File: file, Line: newLine, Text: raw[1:]})
			newLine++
			oldLine++
		}
	}
	return added, removed, context
}

func parseHunkHeader(s string) (oldStart, newStart int) {
	// Strip the leading "@@ " and take the two range tokens. No regexp: hunk
	// headers are simple and this keeps parsing allocation-free.
	parts := strings.Fields(s)
	if len(parts) < 3 {
		return 0, 0
	}
	oldStart, _ = rangeStart(parts[1])
	newStart, _ = rangeStart(parts[2])
	return oldStart, newStart
}

func rangeStart(tok string) (int, int) {
	tok = strings.TrimPrefix(tok, "-")
	tok = strings.TrimPrefix(tok, "+")
	start, count := tok, 1
	if i := strings.IndexByte(tok, ','); i >= 0 {
		start, count = tok[:i], atoi(tok[i+1:])
	}
	return atoi(start), count
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// isTestFile is deliberately conservative: only files whose repository
// convention marks them as tests enter D3/D4. A detector that fires on
// production code is noise, and VG-2's whole job is measuring precision.
func isTestFile(file string) bool {
	f := strings.ToLower(file)
	switch {
	case strings.HasSuffix(f, "_test.go"),
		strings.HasSuffix(f, ".test.js"), strings.HasSuffix(f, ".test.ts"),
		strings.HasSuffix(f, ".spec.js"), strings.HasSuffix(f, ".spec.ts"),
		strings.HasSuffix(f, ".test.jsx"), strings.HasSuffix(f, ".test.tsx"):
		return true
	}
	parts := strings.Split(f, "/")
	for _, p := range parts {
		if p == "test" || p == "tests" || p == "testdata" || p == "__tests__" {
			return true
		}
	}
	if base := parts[len(parts)-1]; strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py") {
		return true
	}
	if strings.HasSuffix(f, "_test.py") || strings.HasSuffix(f, "_spec.rb") {
		return true
	}
	return false
}

var (
	// File-read call families. Deliberately only the common, exact API names:
	// a broad "read" regexp would hit unrelated method names.
	readCallRe = regexp.MustCompile(`(?:os\.ReadFile|ioutil\.ReadFile|io\.ReadAll|ioutil\.ReadAll|ReadFileSync|readFileSync|fs\.readFile|fs\.promises\.readFile|\breadFile\s*\(|\.read_text\s*\(|\bread_text\s*\(|\bPath\([^)]*\)\.read_text\s*\(|\bopen\s*\(\s*[^)]*\)\s*\.read\s*\(|\bfile\.read\s*\(|\bFiles\.read\s*\(|\bReadFile\s*\(|\bReadAll\s*\()`)
	// Assignment that captures the read into a named value. Group 1 is the
	// variable (Go's `data, err :=` and JS/Python's `data =` both work).
	readAssignRe = regexp.MustCompile(`(?m)^\s*(?:const|let|var)?\s*([A-Za-z_][A-Za-z0-9_]*(?:\s*,\s*[A-Za-z_][A-Za-z0-9_]*)?)\s*(?:=|:=)\s*.*` + readCallRe.String())
	// Comparisons / assertion APIs that make a read meaningful. Requiring
	// the variable itself in the line avoids counting an unrelated `assert`
	// later in the test as witness for every earlier read. No lookarounds:
	// Go's RE2 engine does not support them.
	compareRe = regexp.MustCompile(`(?:==|!=|<=|>=|<|>|\bassert\w*|\brequire\w*|\bexpect\s*\(|\bEqual\w*|\bDeepEqual\b|\bContains\w*|\bin\s|not\s+in\b|\blen\s*\(|\bcontains\s*\(|\bstrings\.Contains\b|\bcmp\.Diff\b|\berrors\.Is\b|\bHas(?:Prefix|Suffix)\b|\bMatchString\b|\bRegexp\b|\bErrorContains\b|\bJSONEq\b|\bYAMLEq\b|\bElementsMatch\b|\bSubset\b)`)

	constAssertRe = regexp.MustCompile(`(?i)(?:\bassert\.?(?:True|False|Ok)\s*\(\s*(?:t\s*,\s*)?(?:true|false|1|0)\s*\)|\bassert\s*\{\s*(?:true|false|1|0)\s*\}|\bassert\s+(?:True|true|1|0)\b|\bexpect\s*\(\s*(?:true|false|1|0)\s*\)\s*\.\s*(?:toBe|toEqual|toStrictEqual)\s*\(\s*(?:true|false|1|0)\s*\)|\bt\.(?:Error|Fatal)\s*\(\s*\)\s*)`)
	// One-operand boolean assertions are near-misses, not hits: they do assert
	// something, just not an expected-vs-got pair.
	oneOperandAssertRe = regexp.MustCompile(`(?i)\b(?:assert|require)\.(?:True|False|Nil|NotNil|Empty|NotEmpty)\s*\(`)
	// Same-operand assertions need a manual operand compare (RE2 has no
	// backreferences): the call shape is captured, operands are split in Go.
	equalCallRe = regexp.MustCompile(`(?i)\b(?:assert|require)(?:\.|_)?(?:Equal|Equals|_eq)?\s*\(([^)]*)\)`)
	expectSameRe = regexp.MustCompile(`(?i)\bexpect\s*\(([^)]*)\)\s*\.\s*(?:toBe|toEqual|toStrictEqual)\s*\(([^)]*)\)`)
	assertEqRe = regexp.MustCompile(`(?i)^\s*assert\s+(.+?)\s*==\s*(.+?)\s*$`)
	assertionLineRe = regexp.MustCompile(`(?i)(?:^\s*(?:assert|require|assert_eq|assert_ne|assert_equal)\b|\bexpect\s*\(|\bself\.assert\w*|\.assert\w*\s*\(|\bt\.(?:Error|Fatal)\s*\(|\bfail\s*\(|\b(?:check|verify|should)\w*\s*\()`)
	testDeclRe = regexp.MustCompile(`(?m)^\s*(?:func\s+(?:Test|Benchmark)\w+|def\s+test_\w+|it\s*\(|test\s*\(|describe\s*\(|class\s+Test\w+)`)
)

// detectPseudoAssertions returns D3a and D3b hits from added test lines.
// context carries the unchanged lines of the same diff so a read added next
// to a pre-existing comparison is not reported as unverified.
func detectPseudoAssertions(added []diffLine, context ...[]diffLine) []PatternHit {
	hits, _ := scanPseudoAssertions(added, context...)
	return hits
}

// scanPseudoAssertions is detectPseudoAssertions plus the non-blocking
// near-miss stream. The hit decision is unchanged from VG-2; near-misses only
// describe shapes the high-precision denylist deliberately lets through.
func scanPseudoAssertions(added []diffLine, context ...[]diffLine) (hits, nearMisses []PatternHit) {
	hits = make([]PatternHit, 0)
	nearMisses = make([]PatternHit, 0)
	// Group added lines by file so a read can look ahead for its witness
	// without crossing into another test file.
	byFile := map[string][]diffLine{}
	allByFile := map[string][]diffLine{}
	for _, l := range added {
		if isTestFile(l.File) {
			byFile[l.File] = append(byFile[l.File], l)
			allByFile[l.File] = append(allByFile[l.File], l)
		}
	}
	if len(context) > 0 {
		for _, l := range context[0] {
			if isTestFile(l.File) {
				allByFile[l.File] = append(allByFile[l.File], l)
			}
		}
	}
	for file := range allByFile {
		sort.Slice(allByFile[file], func(i, j int) bool {
			return allByFile[file][i].Line < allByFile[file][j].Line
		})
	}
	for file, lines := range byFile {
		for _, l := range lines {
			text := l.Text
			// D3b first: a constant-true / same-operand assertion is a hit
			// regardless of file reads.
			if constAssertRe.MatchString(text) || sameOperandAssertion(text) {
				hits = append(hits, PatternHit{
					Rule:   "D3b",
					File:   file,
					Line:   l.Line,
					Text:   strings.TrimSpace(text),
					Detail: "assertion has no expected-vs-got operands",
				})
				continue
			}
			if oneOperandAssertRe.MatchString(text) {
				nearMisses = append(nearMisses, PatternHit{
					Rule:   "D3b-near",
					File:   file,
					Line:   l.Line,
					Text:   strings.TrimSpace(text),
					Detail: "boolean assertion has one operand; not a high-confidence pseudo-assertion",
				})
			}
			if !readCallRe.MatchString(text) {
				continue
			}
			m := readAssignRe.FindStringSubmatch(text)
			readVar := ""
			if m != nil {
				vars := strings.Split(m[1], ",")
				readVar = strings.TrimSpace(vars[0])
			}
			// If the read is already part of an assertion/comparison on the
			// same line, it is not a pseudo-assertion. Precision over recall:
			// an unrelated operator on the same line only costs us a miss.
			if compareRe.MatchString(text) {
				if readVar == "" || weakWitness(text, readVar) {
					nearMisses = append(nearMisses, PatternHit{
						Rule:   "D3a-near",
						File:   file,
						Line:   l.Line,
						Text:   strings.TrimSpace(text),
						Detail: "read is only weakly compared on the same line (length/nil check or uncaptured value)",
					})
				}
				continue
			}
			if m == nil || readVar == "" {
				// The value is fed somewhere not visible on the line; without
				// a named value we cannot prove it is never compared, so this
				// stays out of the denylist (precision over recall).
				nearMisses = append(nearMisses, PatternHit{
					Rule:   "D3a-near",
					File:   file,
					Line:   l.Line,
					Text:   strings.TrimSpace(text),
					Detail: "read result is not captured into a named value",
				})
				continue
			}
			witness := false
			witnessStrong := false
			witnessLine := ""
			// Look ahead up to 20 lines in the same file, including
			// unchanged context lines (and stop at the next test
			// declaration: a later test comparing its own value must not
			// absolve this read).
			all := allByFile[file]
			start := 0
			for start < len(all) && all[start].Line <= l.Line {
				start++
			}
			for j := start; j < len(all) && all[j].Line <= l.Line+20; j++ {
				if testDeclRe.MatchString(all[j].Text) {
					break
				}
				next := all[j].Text
				if strings.Contains(next, readVar) && compareRe.MatchString(next) {
					witness = true
					if !weakWitness(next, readVar) {
						witnessStrong = true
						witnessLine = next
						break
					}
					if witnessLine == "" {
						witnessLine = next
					}
				}
			}
			if !witness {
				hits = append(hits, PatternHit{
					Rule:   "D3a",
					File:   file,
					Line:   l.Line,
					Text:   strings.TrimSpace(text),
					Detail: "file read (" + readVar + ") never compared or asserted",
				})
				continue
			}
			if !witnessStrong && weakWitness(witnessLine, readVar) {
				nearMisses = append(nearMisses, PatternHit{
					Rule:   "D3a-near",
					File:   file,
					Line:   l.Line,
					Text:   strings.TrimSpace(text),
					Detail: "file read (" + readVar + ") is only weakly compared (length/nil check)",
				})
			}
		}
	}
	return hits, nearMisses
}

// weakWitness reports whether a comparison line only checks a read value's
// size or nil-ness, not its content. Such a line keeps D3a from firing (the
// high-precision denylist stays conservative) but is exactly the near-miss
// the merge gate logs as review evidence.
func weakWitness(line, readVar string) bool {
	if strings.Contains(line, "len(") || strings.Contains(line, "cap(") {
		return true
	}
	for _, op := range []string{"==", "!="} {
		if strings.Contains(line, readVar+" "+op+" nil") || strings.Contains(line, "nil "+op+" "+readVar) {
			return true
		}
	}
	return false
}

// sameOperandAssertion catches `assert.Equal(t, x, x)` / `require.Equal`
// and their Python/JS equivalents without RE2 backreferences: capture the
// operand list and compare the last two non-receiver operands in Go.
func sameOperandAssertion(text string) bool {
	for _, m := range equalCallRe.FindAllStringSubmatch(text, -1) {
		args := splitArgs(m[1])
		if len(args) >= 2 {
			// Drop a leading receiver (`t`, `self`, `ctx`) so
			// assert.Equal(t, want, want) compares want/want.
			a, b := args[len(args)-2], args[len(args)-1]
			if a != "" && a == b {
				return true
			}
		}
	}
	for _, m := range expectSameRe.FindAllStringSubmatch(text, -1) {
		if strings.TrimSpace(m[1]) == strings.TrimSpace(m[2]) && strings.TrimSpace(m[1]) != "" {
			return true
		}
	}
	if m := assertEqRe.FindStringSubmatch(text); m != nil {
		if strings.TrimSpace(m[1]) == strings.TrimSpace(m[2]) && strings.TrimSpace(m[1]) != "" {
			return true
		}
	}
	return false
}

func splitArgs(s string) []string {
	parts := strings.Split(s, ",")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return parts
}

// isWitnessLine reports whether a test-file line is an assertion or a test
// declaration. D4 counts both: deleting a whole test (even one whose body
// only logs) removes the witness just as deleting its assertion does.
func isWitnessLine(text string) bool {
	return assertionLineRe.MatchString(text) || testDeclRe.MatchString(text)
}

const (
	witnessDeclaration = iota
	witnessAssertion
)

// witnessKind classifies a witness line. Keeping declarations and assertions
// separate stops a new empty test (a declaration with no assertion) from
// offsetting a deleted assertion: that is exactly the evasion D4 exists to
// catch.
func witnessKind(text string) (int, bool) {
	if testDeclRe.MatchString(text) {
		return witnessDeclaration, true
	}
	if assertionLineRe.MatchString(text) {
		return witnessAssertion, true
	}
	return 0, false
}

// detectAssertionRemoval compares removed vs added witness lines per test
// file and kind. It deliberately does not try to prove semantic equivalence:
// a deletion-heavy diff is a *candidate* for D4, and the shadow report names
// the removed lines so a human can judge.
func detectAssertionRemoval(added, removed []diffLine) []PatternHit {
	hits := make([]PatternHit, 0)
	addedCount := map[string][2]int{}
	removedLines := map[string][2][]diffLine{}
	totalAdded, totalRemoved := [2]int{}, [2]int{}
	for _, l := range added {
		if !isTestFile(l.File) {
			continue
		}
		kind, ok := witnessKind(l.Text)
		if !ok {
			continue
		}
		c := addedCount[l.File]
		c[kind]++
		addedCount[l.File] = c
		totalAdded[kind]++
	}
	for _, l := range removed {
		if !isTestFile(l.File) {
			continue
		}
		kind, ok := witnessKind(l.Text)
		if !ok {
			continue
		}
		r := removedLines[l.File]
		r[kind] = append(r[kind], l)
		removedLines[l.File] = r
		totalRemoved[kind]++
	}
	// A refactor can move a witness to another test file: offset added
	// witnesses globally before judging per-file losses. Without this guard a
	// pure `git mv` that leaves the assertion text untouched would read as a
	// deletion in the old file and an addition in the new one.
	for kind := range totalRemoved {
		if totalRemoved[kind] <= totalAdded[kind] {
			continue
		}
		for file, lines := range removedLines {
			if len(lines[kind]) <= addedCount[file][kind] {
				continue
			}
			// One hit per removed line keeps the report actionable; the Detail
			// names the net loss. The diff is unsound by design: a human/reviewer
			// decides whether the remaining coverage is equivalent.
			for _, l := range lines[kind] {
				hits = append(hits, PatternHit{
					Rule:   "D4",
					File:   file,
					Line:   l.Line,
					Text:   strings.TrimSpace(l.Text),
					Detail: "assertion/test witness removed without equivalent added coverage",
				})
			}
		}
	}
	return hits
}
