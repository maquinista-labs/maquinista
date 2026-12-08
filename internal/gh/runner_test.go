package gh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// stubGh replaces `gh` on PATH with a fake that records its arguments, one
// per line, to the file named by the returned path (the caller reads it back
// to assert the exact argv). It always prints `[]` — a valid empty
// issue-comments payload. With failWith non-empty it instead writes that
// text to stderr and exits 1, simulating a gh api failure.
func stubGh(t *testing.T, failWith string) (recorded string) {
	return stubGhIO(t, "[]", failWith)
}

// stubGhIO is stubGh with a configurable stdout payload (what the real gh
// would print on success — a pull URL for pr view/create, a JSON payload
// for api).
func stubGhIO(t *testing.T, stdout, failWith string) (recorded string) {
	t.Helper()
	dir := t.TempDir()
	recorded = filepath.Join(t.TempDir(), "argv")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" >> %q
if [ -n %q ]; then
  printf '%%s\n' %q >&2
  exit 1
fi
printf '%%s\n' %q
`, recorded, failWith, failWith, stdout)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return recorded
}

// readStubbedArgs returns the argv lines the stub gh recorded.
func readStubbedArgs(t *testing.T, file string) []string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

// MAQ-28: with a zero since the gh api URI must not carry a since parameter
// at all — GitHub 422s on since=0001-01-01T00:00:00Z, which made every
// reviewer-prompt build and pickup post ship blind. Asserts the literal argv
// the gh binary receives, not anything derived from the implementation.
func TestPRComments_ZeroSince_OmitsSinceParam(t *testing.T) {
	rec := stubGh(t, "")
	comments, err := New().PRComments(context.Background(), 28, time.Time{})
	if err != nil {
		t.Fatalf("PRComments: %v", err)
	}
	if len(comments) != 0 {
		t.Fatalf("comments = %+v, want empty", comments)
	}
	args := readStubbedArgs(t, rec)
	if len(args) != 2 || args[0] != "api" {
		t.Fatalf("stub argv = %q, want [api <uri>]", args)
	}
	wantURI := "repos/{owner}/{repo}/issues/28/comments?per_page=100"
	if args[1] != wantURI {
		t.Errorf("uri = %q, want exactly %q (no since)", args[1], wantURI)
	}
}

// A non-zero since must keep the current behavior: the URI carries that
// RFC3339 timestamp.
func TestPRComments_NonZeroSince_KeepsSinceParam(t *testing.T) {
	rec := stubGh(t, "")
	since, err := time.Parse(time.RFC3339, "2026-10-04T22:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New().PRComments(context.Background(), 28, since); err != nil {
		t.Fatalf("PRComments: %v", err)
	}
	args := readStubbedArgs(t, rec)
	wantURI := "repos/{owner}/{repo}/issues/28/comments?per_page=100&since=2026-10-04T22:00:00Z"
	if len(args) != 2 || args[1] != wantURI {
		t.Errorf("stub argv = %q, want [api %q]", args, wantURI)
	}
}

// MAQ-28: a gh failure must surface the process's captured stderr — the
// bare "exit status 1" is why the 422 went misdiagnosed for two days.
func TestPRComments_ErrorCarriesStderr(t *testing.T) {
	stubGh(t, "gh: The since parameter needs to be in ISO 8601 format (HTTP 422)")
	_, err := New().PRComments(context.Background(), 28, time.Time{})
	if err == nil {
		t.Fatal("PRComments must fail when gh api exits non-zero")
	}
	if !strings.Contains(err.Error(), "(HTTP 422)") {
		t.Errorf("error = %v — want the captured stderr text in it", err)
	}
}

// MAQ-320: gh exits non-zero on a branch with no PR — that is the
// merger leg's expected EMPTY answer, not an error. Golden test against the
// real gh 2.87.2 stderr text (lowercase); an unwired stderr buffer or an
// exact-case needle would turn this shape into a probe failure and the
// leg's primary path would never reach gh pr create.
func TestPROpenForBranch_NoPRStderrIsEmptyAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stderr string
	}{
		{"current gh (lowercase)", `no pull requests found for branch "maq320"`},
		{"legacy gh (capitalized)", `No pull requests found for branch "maq320" in remote "origin".`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubGhIO(t, "", tc.stderr)
			url, err := New().PROpenForBranch(context.Background(), ".", "maq320")
			if err != nil {
				t.Fatalf("PROpenForBranch: %v — the no-PR answer must not be an error", err)
			}
			if url != "" {
				t.Errorf("url = %q, want empty", url)
			}
		})
	}
}

// A PR open for the branch is the probe's adopt case: its URL comes back.
func TestPROpenForBranch_OpenPRReturnsURL(t *testing.T) {
	stubGhIO(t, "https://github.com/o/r/pull/9", "")
	url, err := New().PROpenForBranch(context.Background(), ".", "maq320")
	if err != nil {
		t.Fatalf("PROpenForBranch: %v", err)
	}
	if url != "https://github.com/o/r/pull/9" {
		t.Errorf("url = %q, want the pull URL", url)
	}
}

// Any other probe failure is infrastructure and must surface gh's captured
// stderr (wired via cmd.Stderr — ExitError.Stderr alone does not fill a
// declared buffer) so the failMerge message is diagnosable.
func TestPROpenForBranch_OtherFailureCarriesStderr(t *testing.T) {
	stubGhIO(t, "", "gh: Could not resolve to a Repository (HTTP 404)")
	_, err := New().PROpenForBranch(context.Background(), ".", "maq320")
	if err == nil {
		t.Fatal("PROpenForBranch must fail when gh exits non-zero without the no-PR message")
	}
	if !strings.Contains(err.Error(), "(HTTP 404)") {
		t.Errorf("error = %v — want the captured stderr text in it", err)
	}
}

// MAQ-320 finding: PRCreate's stderr buffer must be wired too, or real
// create failures (422s, auth) render an empty segment in the error.
func TestPRCreate_ErrorCarriesStderr(t *testing.T) {
	rec := stubGhIO(t, "", "gh: No commits between main and maq320")
	_, err := New().PRCreate(context.Background(), ".", "maq320", "main", "t", "b")
	if err == nil {
		t.Fatal("PRCreate must fail when gh pr create exits non-zero")
	}
	if !strings.Contains(err.Error(), "No commits between") {
		t.Errorf("error = %v — want the captured stderr text in it", err)
	}
	args := readStubbedArgs(t, rec)
	want := []string{"pr", "create", "--base", "main", "--head", "maq320", "--title", "t", "--body", "b"}
	if len(args) != len(want) {
		t.Fatalf("stub argv = %q, want %q", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("argv[%d] = %q, want %q", i, args[i], want[i])
		}
	}
}

func TestParseComments(t *testing.T) {
	got, err := parseComments([]byte(`[
		{"id":11,"user":{"login":"alice","type":"User"},"body":"please add tests","created_at":"2026-10-01T09:00:00Z"},
		{"id":12,"user":{"login":"ci-bot[bot]","type":"User"},"body":"coverage 91%","created_at":"2026-10-03T09:05:00Z"},
		{"id":13,"user":{"login":"deploy-app","type":"Bot"},"body":"deployed","created_at":"2026-10-03T09:06:00Z"},
		{"id":14,"user":{"login":"bob","type":"User"},"body":"nit: gofmt","created_at":"2026-10-03T09:10:00Z"}
	]`), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("len = %d, want 4", len(got))
	}
	if got[0].ID != 11 || got[0].Author != "alice" || got[0].IsBot || got[0].Body != "please add tests" {
		t.Errorf("comment 0 = %+v", got[0])
	}
	want, err := time.Parse(time.RFC3339, "2026-10-01T09:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].CreatedAt.Equal(want) {
		t.Errorf("createdAt = %v, want %v", got[0].CreatedAt, want)
	}
	// Both bot spellings must be flagged (login suffix and REST type).
	for i := 1; i <= 2; i++ {
		if !got[i].IsBot {
			t.Errorf("comment %d (%s) not flagged as bot", i, got[i].Author)
		}
	}
	if got[3].IsBot {
		t.Errorf("comment 3 (bob) flagged as bot")
	}
}

func TestParseComments_SinceWindow(t *testing.T) {
	// Oldest-first REST payload; since=10-03 keeps only the later two.
	got, err := parseComments([]byte(`[
		{"id":11,"user":{"login":"alice","type":"User"},"body":"old","created_at":"2026-10-01T09:00:00Z"},
		{"id":12,"user":{"login":"ci-bot[bot]","type":"User"},"body":"mid","created_at":"2026-10-03T09:05:00Z"},
		{"id":13,"user":{"login":"bob","type":"User"},"body":"new","created_at":"2026-10-03T09:10:00Z"}
	]`), mustTime(t, "2026-10-03T09:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != 12 || got[1].Body != "new" {
		t.Fatalf("since window = %+v, want ids [12 13]", got)
	}
}

func TestParseComments_Empty(t *testing.T) {
	got, err := parseComments([]byte(`[]`), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("len = %d, want 0", len(got))
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestParseChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		json string
		want string
	}{
		{"no checks", `{"statusCheckRollup":[]}`, "none"},
		{"all green", `{"statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}]}`, "green"},
		{"neutral skipped count as green", `{"statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"},{"status":"COMPLETED","conclusion":"SKIPPED"}]}`, "green"},
		{"in progress", `{"statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"},{"status":"IN_PROGRESS"}]}`, "pending"},
		{"failure wins over pending", `{"statusCheckRollup":[{"status":"IN_PROGRESS"},{"status":"COMPLETED","conclusion":"FAILURE"}]}`, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseChecks([]byte(tc.json))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("parseChecks = %q, want %q", got, tc.want)
			}
		})
	}
}

// MAQ-24: the reply-comment path quotes the URL gh prints for the new
// comment back into the Pipeline topic.
func TestParseUpdateBranchErr(t *testing.T) {
	// 422: base cannot merge into the branch cleanly — a deterministic
	// conflict, not infrastructure (MAQ-26).
	if err := parseUpdateBranchErr("gh: Merge conflict (HTTP 422)"); !errors.Is(err, pipeline.ErrMergeUpConflict) {
		t.Errorf("422 stderr → %v, want ErrMergeUpConflict", err)
	}
	// 409: the branch moved under expected_head_sha.
	if err := parseUpdateBranchErr("gh: Expected head sha to be abc (HTTP 409)"); !errors.Is(err, pipeline.ErrMergeUpRace) {
		t.Errorf("409 stderr → %v, want ErrMergeUpRace", err)
	}
	// Anything else is infrastructure — unclassified.
	if err := parseUpdateBranchErr("gh: auth expired (HTTP 401)"); err != nil {
		t.Errorf("401 stderr → %v, want nil (infra)", err)
	}
	if err := parseUpdateBranchErr(""); err != nil {
		t.Errorf("empty stderr → %v, want nil (infra)", err)
	}
}

func TestParsePRCommentURL(t *testing.T) {
	got, err := parsePRCommentURL([]byte("https://github.com/o/r/pull/7#issuecomment-123456\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://github.com/o/r/pull/7#issuecomment-123456" {
		t.Errorf("url = %q", got)
	}
	if _, err := parsePRCommentURL([]byte("")); err == nil {
		t.Error("empty output must error")
	}
	if _, err := parsePRCommentURL([]byte("some unexpected banner")); err == nil {
		t.Error("output without a comment url must error")
	}
}
