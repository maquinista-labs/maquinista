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
	t.Helper()
	dir := t.TempDir()
	recorded = filepath.Join(t.TempDir(), "argv")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" >> %q
if [ -n %q ]; then
  printf '%%s\n' %q >&2
  exit 1
fi
echo '[]'
`, recorded, failWith, failWith)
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

func TestParseComments(t *testing.T) {
	got, err := parseComments([]byte(`[
		{"id":11,"user":{"login":"alice","type":"User"},"body":"please add tests","created_at":"2026-10-01T09:00:00Z"},
		{"id":12,"user":{"login":"ci-bot[bot]","type":"User"},"body":"coverage 91%","created_at":"2026-10-03T09:05:00Z"},
		{"id":13,"user":{"login":"deploy-app","type":"Bot"},"body":"deployed","created_at":"2026-10-03T09:06:00Z"},
		{"id":14,"user":{"login":"bob","type":"User"},"body":"nit: gofmt","created_at":"2026-10-03T09:10:00Z"}
	]`), time.Time{}, "")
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
	]`), mustTime(t, "2026-10-03T09:00:00Z"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != 12 || got[1].Body != "new" {
		t.Fatalf("since window = %+v, want ids [12 13]", got)
	}
}

func TestParseComments_Empty(t *testing.T) {
	got, err := parseComments([]byte(`[]`), time.Time{}, "")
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

// MAQ-323: a bot-account token's comments keep REST Type="User" — only the
// configured PIPELINE_GH_BOT_LOGIN marks them. The match is case-insensitive
// (GitHub logins are case-insensitive in practice) and only that login is
// affected; every other human login stays human.
func TestParseComments_ConfiguredBotLogin(t *testing.T) {
	got, err := parseComments([]byte(`[
		{"id":21,"user":{"login":"maquinista-pipeline","type":"User"},"body":"[review round 4] VERDICT: approve","created_at":"2026-10-03T09:00:00Z"},
		{"id":22,"user":{"login":"Maquinista-Pipeline","type":"User"},"body":"same login, other case","created_at":"2026-10-03T09:01:00Z"},
		{"id":23,"user":{"login":"otaviocarvalho","type":"User"},"body":"a real human","created_at":"2026-10-03T09:02:00Z"}
	]`), time.Time{}, "maquinista-pipeline")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !got[0].IsBot || !got[1].IsBot {
		t.Fatalf("comments = %+v, want both bot-login comments flagged", got)
	}
	if got[2].IsBot {
		t.Errorf("human login flagged as bot: %+v", got[2])
	}
}

// stubGhEnv replaces `gh` on PATH with a fake that records the GH_TOKEN and
// GITHUB_TOKEN values it was invoked with ("<unset>" when absent), so tests
// can assert the posting identity (MAQ-323). It prints `[]` and exits 0.
func stubGhEnv(t *testing.T) (recorded string) {
	t.Helper()
	dir := t.TempDir()
	recorded = filepath.Join(t.TempDir(), "tokens")
	script := fmt.Sprintf(`#!/bin/sh
printf 'GH_TOKEN=%%s\n' "${GH_TOKEN-<unset>}" >> %q
printf 'GITHUB_TOKEN=%%s\n' "${GITHUB_TOKEN-<unset>}" >> %q
echo 'https://github.com/o/r/pull/7#issuecomment-123'
`, recorded, recorded)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return recorded
}

// MAQ-323: with PIPELINE_GH_BOT_TOKEN set, New()'s comment posts must run
// with that token overriding any ambient GH_TOKEN/GITHUB_TOKEN (later env
// values win in exec.Cmd), so the comment lands as the bot author.
func TestPRPostComment_BotTokenOverridesAmbient(t *testing.T) {
	rec := stubGhEnv(t)
	t.Setenv("GH_TOKEN", "ambient-human-token")
	t.Setenv("GITHUB_TOKEN", "also-human")
	r := &Runner{botToken: "bot-token", botLogin: "maquinista-pipeline"}
	if err := r.PRPostComment(context.Background(), 7, "body"); err != nil {
		t.Fatalf("PRPostComment: %v", err)
	}
	lines := readStubbedArgs(t, rec)
	if lines[0] != "GH_TOKEN=bot-token" || lines[1] != "GITHUB_TOKEN=bot-token" {
		t.Errorf("post env = %v, want bot token overriding both ambient values", lines)
	}
}

func TestPRPostCommentURL_BotTokenOverridesAmbient(t *testing.T) {
	rec := stubGhEnv(t)
	t.Setenv("GH_TOKEN", "ambient-human-token")
	r := &Runner{botToken: "bot-token"}
	if _, err := r.PRPostCommentURL(context.Background(), 7, "body"); err != nil {
		t.Fatalf("PRPostCommentURL: %v", err)
	}
	lines := readStubbedArgs(t, rec)
	if lines[0] != "GH_TOKEN=bot-token" || lines[1] != "GITHUB_TOKEN=bot-token" {
		t.Errorf("post env = %v, want bot token overriding both ambient values", lines)
	}
}

// NewAmbient (the MAQ-24 relay identity) must post with the ambient auth:
// no token override, even when PIPELINE_GH_BOT_TOKEN is set for the daemon.
func TestPRPostComment_AmbientKeepsHumanIdentity(t *testing.T) {
	rec := stubGhEnv(t)
	t.Setenv("GH_TOKEN", "ambient-human-token")
	r := NewAmbient()
	if err := r.PRPostComment(context.Background(), 7, "body"); err != nil {
		t.Fatalf("PRPostComment: %v", err)
	}
	lines := readStubbedArgs(t, rec)
	if lines[0] != "GH_TOKEN=ambient-human-token" || lines[1] != "GITHUB_TOKEN=<unset>" {
		t.Errorf("post env = %v, want ambient token untouched", lines)
	}
}

// New() wires both knobs from the environment.
func TestNew_ReadsBotIdentityEnv(t *testing.T) {
	t.Setenv("PIPELINE_GH_BOT_TOKEN", "tok")
	t.Setenv("PIPELINE_GH_BOT_LOGIN", "maquinista-pipeline")
	r := New()
	if r.botToken != "tok" || r.botLogin != "maquinista-pipeline" {
		t.Errorf("New() = {%q %q}, want both knobs read", r.botToken, r.botLogin)
	}
	r = NewAmbient()
	if r.botToken != "" || r.botLogin != "maquinista-pipeline" {
		t.Errorf("NewAmbient() = {%q %q}, want no token, login kept", r.botToken, r.botLogin)
	}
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
	// 422 "no new commits": the branch already contains the base — benign
	// up-to-date, never a content conflict (MAQ-533).
	for _, stderr := range []string{
		`gh: There are no new commits on the base branch (HTTP 422)`,
		`gh: no commits between base and head (HTTP 422)`,
	} {
		if err := parseUpdateBranchErr(stderr); !errors.Is(err, pipeline.ErrMergeUpUpToDate) {
			t.Errorf("up-to-date 422 stderr %q → %v, want ErrMergeUpUpToDate", stderr, err)
		}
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

// ---- MAQ-318: PR-link writeback matches by ticket key ----------------------

// TestPROpenForKey_Argv: the key lookup lists open PRs with the fields the
// local filter consumes — never `--search` (GitHub search indexing lags
// fresh PRs by minutes; a fresh invisible PR is exactly the MAQ-318
// incident, so the filter must see the live list, not an index).
func TestPROpenForKey_Argv(t *testing.T) {
	rec := stubGh(t, "")
	if _, err := New().PROpenForKey(context.Background(), "MAQ-293"); err != nil {
		t.Fatalf("PROpenForKey: %v", err)
	}
	args := readStubbedArgs(t, rec)
	joined := strings.Join(args, " ")
	for _, want := range []string{"pr", "list", "--state", "open", "--json", "url,title,body"} {
		if !strings.Contains(joined, want) {
			t.Errorf("gh argv %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "--search") {
		t.Errorf("gh argv %q uses --search — indexing lag defeats the key match", joined)
	}
}

// TestPROpenForKey_ErrCarriesStderr: a gh failure surfaces as an error, not
// an empty result — an empty result on gh trouble would fall through to the
// create leg and open a duplicate PR.
func TestPROpenForKey_ErrCarriesStderr(t *testing.T) {
	stubGh(t, "gh: (HTTP 502) bad gateway")
	if _, err := New().PROpenForKey(context.Background(), "MAQ-293"); err == nil {
		t.Fatal("gh failure must error")
	}
}

func TestPrForKey(t *testing.T) {
	payload := []byte(`[
	 {"url":"https://github.com/o/r/pull/1","title":"Unrelated chore","body":"nothing here"},
	 {"url":"https://github.com/o/r/pull/2","title":"[MAQ-293] Doctor orphan sweep: collect firecracker runDirs","body":"see title"},
	 {"url":"https://github.com/o/r/pull/3","title":"another one","body":"implements [MAQ-300] for the gate"},
	 {"url":"https://github.com/o/r/pull/4","title":"lowercase key","body":"[maq-293] prose mention"}
	]`)
	got, err := prForKey(payload, "MAQ-293")
	if err != nil {
		t.Fatalf("prForKey: %v", err)
	}
	if got != "https://github.com/o/r/pull/2" {
		t.Fatalf("prForKey = %q, want PR #2 (title match wins over the later body-only match)", got)
	}

	// A body-only match also counts (the ticket's own contract: title OR body).
	bodyOnly := []byte(`[{"url":"https://github.com/o/r/pull/3","title":"another one","body":"implements [MAQ-293] for the gate"}]`)
	if got, err := prForKey(bodyOnly, "MAQ-293"); err != nil || got != "https://github.com/o/r/pull/3" {
		t.Fatalf("body-only match: got %q err %v", got, err)
	}

	// Case-insensitive: "[maq-293]" in prose matches key MAQ-293.
	if got, _ := prForKey(payload, "maq-293"); got != "https://github.com/o/r/pull/2" {
		t.Fatalf("lowercase key lookup = %q, want PR #2", got)
	}

	// No carrier → "" (none), never an error.
	none := []byte(`[{"url":"https://github.com/o/r/pull/1","title":"Unrelated chore","body":"nothing here"}]`)
	if got, err := prForKey(none, "MAQ-999"); err != nil || got != "" {
		t.Fatalf("no-match = %q err %v, want \"\" nil", got, err)
	}
	// Empty list → "".
	if got, err := prForKey([]byte("[]"), "MAQ-1"); err != nil || got != "" {
		t.Fatalf("empty list = %q err %v", got, err)
	}
	// Bracketless key mentions must NOT match — "MAQ-293" inside other text
	// (a version string, a diff hunk) is not the key-carrier convention.
	if got, _ := prForKey([]byte(`[{"url":"u","title":"bump MAQ-293 somewhere","body":""}]`), "MAQ-293"); got != "" {
		t.Fatalf("bracketless mention matched: %q", got)
	}
}

// MAQ-363: the pre-review lint's read half must surface gh's stderr —
// a bare exit status hides the auth/network cause the mechanical-failure
// record is supposed to name.
func TestPRView_ErrCarriesStderr(t *testing.T) {
	stubGh(t, "gh: (HTTP 404) not found")
	_, err := New().PRView(context.Background(), 363)
	if err == nil {
		t.Fatal("PRView must fail when gh exits non-zero")
	}
	if !strings.Contains(err.Error(), "(HTTP 404)") {
		t.Errorf("error = %v — want the captured stderr text in it", err)
	}
}

// MAQ-363: the repair writes the PR shape through `gh pr edit` with the
// exact title/body arguments the lint produced.
func TestPRUpdate_Argv(t *testing.T) {
	rec := stubGh(t, "")
	if err := New().PRUpdate(context.Background(), 363, "[MAQ-363] Fix PR hygiene", "## What?\n\nx\n\n## Why?\n\nImplements [MAQ-363]."); err != nil {
		t.Fatalf("PRUpdate: %v", err)
	}
	args := readStubbedArgs(t, rec)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"pr edit 363",
		"--title [MAQ-363] Fix PR hygiene",
		"--body",
		"## What?",
		"## Why?",
		"Implements [MAQ-363].",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("gh argv %q missing %q", args, want)
		}
	}
}
