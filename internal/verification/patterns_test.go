package verification

import (
	"strings"
	"testing"
)

func hitRules(r PRReplay) []string {
	got := make([]string, 0, len(r.Hits))
	for _, h := range r.Hits {
		got = append(got, h.Rule+" "+h.File+":"+itoa(h.Line))
	}
	return got
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	b := make([]byte, 20)
	i := len(b)
	for ; n > 0; n /= 10 {
		i--
		b[i] = byte('0' + n%10)
	}
	return string(b[i:])
}

func hasRule(r PRReplay, rule string) bool {
	for _, h := range r.Hits {
		if h.Rule == rule {
			return true
		}
	}
	return false
}

func TestReplayDiff_ReadWithoutComparison(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
index 1..2 100644
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,3 +1,7 @@
 package foo
+
+func TestReads(t *testing.T) {
+	data, _ := os.ReadFile("fixture.txt")
+	t.Log(string(data))
+}
`
	r := ReplayDiff(diff)
	if !hasRule(r, "D3a") {
		t.Fatalf("hits=%v, want D3a read-without-comparison", hitRules(r))
	}
	if r.Hits[0].File != "foo_test.go" || r.Hits[0].Line != 4 {
		t.Fatalf("hit at %s:%d, want foo_test.go:4", r.Hits[0].File, r.Hits[0].Line)
	}
}

func TestReplayDiff_ReadAllWithoutComparison(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,2 +1,6 @@
 package foo
+
+func TestReads(t *testing.T) {
+	data, _ := io.ReadAll(r)
+	t.Log(string(data))
+}
`
	r := ReplayDiff(diff)
	if !hasRule(r, "D3a") {
		t.Fatalf("hits=%v, want D3a for io.ReadAll without comparison", hitRules(r))
	}
}

func TestReplayDiff_ReadWithComparisonIsClean(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,3 +1,8 @@
 package foo
+
+func TestReadCompares(t *testing.T) {
+	data, _ := os.ReadFile("fixture.txt")
+	if string(data) != "want" {
+		t.Fatal("content differs")
+	}
+}
`
	r := ReplayDiff(diff)
	if hasRule(r, "D3a") {
		t.Fatalf("hits=%v, want no D3a when the read is compared", hitRules(r))
	}
}

func TestReplayDiff_ConstantAssertionWithoutOperands(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,2 +1,5 @@
 package foo
+
+func TestAlwaysGreen(t *testing.T) {
+	assert.True(t, true)
+}
`
	r := ReplayDiff(diff)
	if !hasRule(r, "D3b") {
		t.Fatalf("hits=%v, want D3b", hitRules(r))
	}
}

func TestReplayDiff_AssertionRemoval(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,6 +1,4 @@
 package foo
 
 func TestWitness(t *testing.T) {
-	if got != want {
-		t.Fatal("witness removed")
-	}
-	assert.Equal(t, want, got)
+	t.Log("witness no longer asserted")
 }
`
	r := ReplayDiff(diff)
	if !hasRule(r, "D4") {
		t.Fatalf("hits=%v, want D4", hitRules(r))
	}
	if r.Hits[0].File != "foo_test.go" {
		t.Fatalf("hit file=%q, want foo_test.go", r.Hits[0].File)
	}
}

func TestReplayDiff_TestDeclarationRemoval(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,4 +1,1 @@
 package foo
-func TestWitness(t *testing.T) {
-	t.Log("removed")
-}
`
	r := ReplayDiff(diff)
	if !hasRule(r, "D4") {
		t.Fatalf("hits=%v, want D4 for a deleted test declaration", hitRules(r))
	}
}

func TestReplayDiff_TestRenameIsNotRemoval(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,1 +1,1 @@
-func TestOld(t *testing.T) {
+func TestNew(t *testing.T) {
`
	r := ReplayDiff(diff)
	if hasRule(r, "D4") {
		t.Fatalf("hits=%v, want no D4 when a test is only renamed", hitRules(r))
	}
}

func TestReplayDiff_NonTestFilesIgnored(t *testing.T) {
	diff := `diff --git a/foo.go b/foo.go
--- a/foo.go
+++ b/foo.go
@@ -1,2 +1,4 @@
 package foo
+
+func readIt() {
+	data, _ := os.ReadFile("fixture.txt")
+}
`
	r := ReplayDiff(diff)
	if r.Blocked || len(r.Hits) != 0 {
		t.Fatalf("production file produced hits=%v", hitRules(r))
	}
}

func TestReplayDiff_AssertionRemovalInDeletedTestFile(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
deleted file mode 100644
--- a/foo_test.go
+++ /dev/null
@@ -1,5 +0,0 @@
-package foo
-
-func TestWitness(t *testing.T) {
-	assert.Equal(t, want, got)
-}
`
	r := ReplayDiff(diff)
	if !hasRule(r, "D4") {
		t.Fatalf("hits=%v, want D4 for a deleted test file", hitRules(r))
	}
	if r.Hits[0].File != "foo_test.go" {
		t.Fatalf("hit file=%q, want foo_test.go", r.Hits[0].File)
	}
}

func TestReplayDiff_ReadComparedInContextIsClean(t *testing.T) {
	diff := "diff --git a/foo_test.go b/foo_test.go\n" +
		"--- a/foo_test.go\n" +
		"+++ b/foo_test.go\n" +
		"@@ -1,6 +1,7 @@\n" +
		" package foo\n" +
		" \n" +
		" func TestReadCompares(t *testing.T) {\n" +
		"+\tdata, _ := os.ReadFile(\"fixture.txt\")\n" +
		" \tif string(data) != \"want\" {\n" +
		" \t\tt.Fatal(\"content differs\")\n" +
		" \t}\n"
	r := ReplayDiff(diff)
	if hasRule(r, "D3a") {
		t.Fatalf("hits=%v, want no D3a when the read is compared in context", hitRules(r))
	}
}

// VG-3: the merge gate consumes the D3 view (hits block, near-misses only
// log). A length-only comparison is deliberately not a hit but must surface
// as a near-miss so review sees the weak witness.
func TestScanPseudoAssertions_NearMissLengthOnly(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,3 +1,8 @@
 package foo
+
+func TestReads(t *testing.T) {
+	data, _ := os.ReadFile("fixture.txt")
+	if len(data) == 0 {
+		t.Fatal("empty")
+	}
+}
`
	scan := ScanPseudoAssertions(diff)
	if len(scan.Hits) != 0 {
		t.Fatalf("hits=%v, want no blocking hit for a length-only comparison", hitRules(PRReplay{Hits: scan.Hits}))
	}
	if len(scan.NearMisses) != 1 || scan.NearMisses[0].Rule != "D3a-near" {
		t.Fatalf("near-misses=%v, want one D3a-near", scan.NearMisses)
	}
}

// Near-miss on the same line: the read is compared only by length, so the
// high-precision denylist must not fire, but the weak witness is evidence.
func TestScanPseudoAssertions_NearMissSameLineLength(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,2 +1,4 @@
 package foo
+
+func TestReads(t *testing.T) {
+	if len(os.ReadFile("x")) == 0 {
+		t.Fatal("empty")
+	}
+}
`
	scan := ScanPseudoAssertions(diff)
	if len(scan.Hits) != 0 {
		t.Fatalf("hits=%v, want no blocking hit", scan.Hits)
	}
	if len(scan.NearMisses) != 1 || scan.NearMisses[0].Rule != "D3a-near" {
		t.Fatalf("near-misses=%v, want one D3a-near", scan.NearMisses)
	}
}

// A one-operand boolean assertion is evidence, not a block: it does assert
// something, it just is not an expected-vs-got pair.
func TestScanPseudoAssertions_OneOperandAssertIsNearMiss(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,2 +1,4 @@
 package foo
+
+func TestThing(t *testing.T) {
+	assert.True(t, ok)
+}
`
	scan := ScanPseudoAssertions(diff)
	if len(scan.Hits) != 0 {
		t.Fatalf("hits=%v, want no blocking hit", scan.Hits)
	}
	if len(scan.NearMisses) != 1 || scan.NearMisses[0].Rule != "D3b-near" {
		t.Fatalf("near-misses=%v, want one D3b-near", scan.NearMisses)
	}
}

// require.Equal(t, x, x) is the same-operand shape as assert.Equal: it must
// block, not slip through as a near-miss.
func TestScanPseudoAssertions_RequireSameOperandBlocks(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,2 +1,4 @@
 package foo
+
+func TestThing(t *testing.T) {
+	require.Equal(t, want, want)
+}
`
	scan := ScanPseudoAssertions(diff)
	if len(scan.Hits) != 1 || scan.Hits[0].Rule != "D3b" {
		t.Fatalf("hits=%v, want one D3b", scan.Hits)
	}
}

func TestScanPseudoAssertions_HitBlocks(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,2 +1,6 @@
 package foo
+
+func TestReads(t *testing.T) {
+	data, _ := os.ReadFile("fixture.txt")
+	t.Log(string(data))
+}
`
	scan := ScanPseudoAssertions(diff)
	if len(scan.Hits) != 1 || scan.Hits[0].Rule != "D3a" {
		t.Fatalf("hits=%v, want one D3a", scan.Hits)
	}
}

// VG-4 AC1: removing an assertion without adding an equivalent one is a D4
// hit, reportable as a structured note naming the removed line.
func TestScanAssertionRemovals_PureDeletionBlocks(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,6 +1,4 @@
 package foo

 func TestWitness(t *testing.T) {
-	assert.Equal(t, want, got)
-	t.Fatal("must not happen")
+	t.Log("witness removed")
 }
`
	hits := ScanAssertionRemovals(diff)
	if len(hits) < 2 {
		t.Fatalf("hits=%v, want both removed witnesses", hits)
	}
	if hits[0].Rule != "D4" || hits[0].File != "foo_test.go" {
		t.Fatalf("hit = %+v, want D4 on foo_test.go", hits[0])
	}
	if !strings.Contains(hits[0].Text, "assert.Equal") && !strings.Contains(hits[len(hits)-1].Text, "assert.Equal") {
		t.Fatalf("hits=%v, want the removed assertion text", hits)
	}
}

// VG-4 AC3: a refactor that deletes and re-adds the same assertion coverage
// does not block.
func TestScanAssertionRemovals_DeleteAndReAddPasses(t *testing.T) {
	diff := `diff --git a/foo_test.go b/foo_test.go
--- a/foo_test.go
+++ b/foo_test.go
@@ -1,6 +1,6 @@
 package foo

 func TestWitness(t *testing.T) {
-	assert.Equal(t, want, got)
+	assert.Equal(t, want, got)
 }
`
	if hits := ScanAssertionRemovals(diff); len(hits) != 0 {
		t.Fatalf("hits=%v, want no D4 when the assertion is re-added", hits)
	}
}

// A witness moved to another test file is a refactor, not a deletion: the
// global added count offsets the removal in the old file.
func TestScanAssertionRemovals_CrossFileMovePasses(t *testing.T) {
	diff := `diff --git a/old_test.go b/old_test.go
--- a/old_test.go
+++ b/old_test.go
@@ -1,4 +1,3 @@
 package foo

-func TestWitness(t *testing.T) {
-	assert.Equal(t, want, got)
-}
+// moved below
diff --git a/new_test.go b/new_test.go
--- a/new_test.go
+++ b/new_test.go
@@ -1,1 +1,4 @@
 package foo
+func TestWitness(t *testing.T) {
+	assert.Equal(t, want, got)
+}
`
	if hits := ScanAssertionRemovals(diff); len(hits) != 0 {
		t.Fatalf("hits=%v, want no D4 for a cross-file move", hits)
	}
}
