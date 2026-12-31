package agentspawn

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// ---------------------------------------------------------------- fixture

// stageFixture builds a tiny real repo: `main` with one base commit, then a
// `task` branch with two further commits. Returns the worktree dir and the
// expected file set at HEAD.
func stageFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	g := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	g("init", "-q", "-b", "main")
	g("config", "user.email", "t@t")
	g("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g("add", ".")
	g("commit", "-q", "-m", "base commit")
	g("checkout", "-q", "-b", "task")
	if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("the feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g("add", ".")
	g("commit", "-q", "-m", "add the feature")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base content, edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g("add", ".")
	g("commit", "-q", "-m", "edit base on task branch")
	// Untracked scratch that must NEVER ship (credential-hygiene story).
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET_TOKEN=hunter2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeFile drops a file into dir (the fixtures' way of saying `echo > f`).
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// guestBootstrap simulates the guest init (scripts/mkrootfs.sh rc.sandbox)
// on the host: expand the tar into a fresh dir, init git, fetch the bundle
// from its file path (the exact command rc.sandbox runs — no extra flags;
// a direct path fetch stays allowed by git's protocol.file=user default),
// checkout the task branch. Returns the dir for assertions.
func guestBootstrap(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("tar", "-xf", "-")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(string(files[StageTarName]))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tar expand: %v: %s", err, out)
	}
	bundle := filepath.Join(t.TempDir(), StageBundleName)
	if err := os.WriteFile(bundle, files[StageBundleName], 0o644); err != nil {
		t.Fatal(err)
	}
	g := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return ""
	}
	g("init", "-q")
	g("fetch", "-q", bundle, "+refs/heads/*:refs/heads/*")
	g("checkout", "-q", "-f", "-B", "task", "refs/heads/task")
	return dir
}

// ------------------------------------------------------- BuildStageBundle

func TestBuildStageBundle(t *testing.T) {
	wt := stageFixture(t)
	files, err := BuildStageBundle(wt, "reviewer", "")
	if err != nil {
		t.Fatalf("BuildStageBundle: %v", err)
	}
	if len(files[StageTarName]) == 0 || len(files[StageBundleName]) == 0 {
		t.Fatalf("empty artifacts: tar=%d bundle=%d", len(files[StageTarName]), len(files[StageBundleName]))
	}

	// Guest bootstrap: expand tar + consume bundle exactly like rc.sandbox.
	guest := guestBootstrap(t, files)
	g := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = guest
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Worktree files at HEAD are present.
	if b, err := os.ReadFile(filepath.Join(guest, "feature.txt")); err != nil || string(b) != "the feature\n" {
		t.Errorf("guest feature.txt = %q (err %v)", b, err)
	}
	// The untracked scratch never crossed.
	if _, err := os.Stat(filepath.Join(guest, ".env")); !os.IsNotExist(err) {
		t.Error("untracked .env crossed the guest boundary — committed content only")
	}
	// Branch structure and subjects survived the replay.
	if log := g("log", "--format=%s", "origin/main..task"); len(strings.Split(log, "\n")) != 2 ||
		!strings.Contains(log, "add the feature") || !strings.Contains(log, "edit base on task branch") {
		t.Errorf("guest log origin/main..task = %q, want the two task subjects", log)
	}
	// The base…HEAD diff is exact (byte-identical trees under the replay).
	if diff := g("diff", "origin/main...task"); !strings.Contains(diff, "the feature") || !strings.Contains(diff, "base content, edited") {
		t.Errorf("guest diff missing expected changes:\n%s", diff)
	}
	// HEAD of the guest branch carries the tip subject.
	if s := g("log", "-1", "--format=%s", "task"); s != "edit base on task branch" {
		t.Errorf("guest task tip = %q", s)
	}
}

func TestBuildStageBundleRejectsNonWorktree(t *testing.T) {
	if _, err := BuildStageBundle(t.TempDir(), "reviewer", ""); err == nil {
		t.Error("non-git dir accepted")
	}
	if _, err := BuildStageBundle("", "reviewer", ""); err == nil {
		t.Error("empty worktree accepted")
	}
}

// TestBuildReplayStageSnapshotsOriginWhenAhead is the review-surface
// regression: the implementor/fixer pushes through the relay and the host
// worktree stays at the base. The reviewer's RO stage must snapshot
// origin/<branch>, not local HEAD — otherwise the guest sees an empty
// origin/main..HEAD diff and cannot review the pushed change.
func TestBuildReplayStageSnapshotsOriginWhenAhead(t *testing.T) {
	wt, origin, branch := writebackFixture(t)
	simGuest := t.TempDir()
	g := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=g", "GIT_AUTHOR_EMAIL=g@g", "GIT_COMMITTER_NAME=g", "GIT_COMMITTER_EMAIL=g@g")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	g(simGuest, "clone", "-q", wt, simGuest)
	g(simGuest, "remote", "set-url", "origin", origin)
	writeFile(t, simGuest, "pushed.txt", "landed via the relay\n")
	g(simGuest, "add", ".")
	g(simGuest, "commit", "-q", "-m", "guest pushed commit")
	g(simGuest, "push", "-q", "origin", branch)

	files, err := BuildStageBundle(wt, "reviewer", "")
	if err != nil {
		t.Fatalf("BuildStageBundle(reviewer): %v", err)
	}
	guest := guestBootstrap(t, files)
	b, err := os.ReadFile(filepath.Join(guest, "pushed.txt"))
	if err != nil || string(b) != "landed via the relay\n" {
		t.Errorf("guest pushed.txt = %q (err %v) — reviewer stage missed the pushed tip", b, err)
	}
	cmd := exec.Command("git", "-C", guest, "log", "--format=%s", "origin/main..task")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("guest log: %v: %s", err, out)
	}
	if !strings.Contains(string(out), "guest pushed commit") {
		t.Errorf("guest log origin/main..task = %q, want the pushed commit", out)
	}
}

// ------------------------------------------------------- write-back stage

// writebackFixture is a task worktree whose branch carries real upstream
// history: a bare "origin" plus a clone-based worktree on branch maq304
// (the pipeline's sibling-worktree convention: branch = ticket slug,
// base = origin/main). Two commits ride the branch; origin/main stays one
// behind. Returns the worktree, the origin bare dir and the branch name.
func writebackFixture(t *testing.T) (wt, origin, branch string) {
	t.Helper()
	root := t.TempDir()
	origin = filepath.Join(root, "up.git")
	g := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	g(root, "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(root, "seed")
	g(root, "clone", "-q", origin, seed)
	g(seed, "config", "user.email", "t@t")
	g(seed, "config", "user.name", "t")
	writeFile(t, seed, "main.txt", "main content\n")
	g(seed, "add", ".")
	g(seed, "commit", "-q", "-m", "main base")
	g(seed, "push", "-q", "origin", "main")
	// Second commit on main so the merge-base has a PARENT — the boundary
	// below it must stay absent from the pack (a traversal regression packs
	// full history and blows the stage cap; asserted in the roundtrip test).
	writeFile(t, seed, "main2.txt", "main second\n")
	g(seed, "add", ".")
	g(seed, "commit", "-q", "-m", "main second")
	g(seed, "push", "-q", "origin", "main")

	branch = "maq304"
	wt = filepath.Join(root, "maquinista."+branch)
	g(root, "clone", "-q", origin, wt)
	g(wt, "switch", "-q", "-c", branch) // the pipeline convention: branch exists LOCALLY only (worktree add -b)
	g(wt, "config", "user.email", "worker@maquinista")
	g(wt, "config", "user.name", "pipeline worker")
	g(wt, "fetch", "-q", "origin")
	g(wt, "reset", "-q", "--hard", "origin/main")
	writeFile(t, wt, "feature.txt", "the feature\n")
	g(wt, "add", ".")
	g(wt, "commit", "-q", "-m", "add the feature")
	writeFile(t, wt, "feature.txt", "the feature, v2\n")
	g(wt, "add", ".")
	g(wt, "commit", "-q", "-m", "refine the feature")
	return wt, origin, branch
}

// guestWritebackBootstrap mirrors rc.sandbox's write-back branch on the
// host: pack + meta into a fresh dir, git init, unpack-objects, refs,
// shallow boundary, remote, identity, reset --hard (NO tar — the pack is
// the content; reset --hard materializes the tree). Returns the dir.
func guestWritebackBootstrap(t *testing.T, files map[string][]byte, stageDir string) string {
	t.Helper()
	writeStage := func(name string, data []byte) string {
		t.Helper()
		p := filepath.Join(stageDir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	writeStage(StagePackName, files[StagePackName])
	writeStage(StageMetaName, files[StageMetaName])
	return writebackGuestGit(t, t.TempDir(), stageDir)
}

// writebackGuestGit runs the exact git command chain the rc.sandbox
// write-back block will run, sourcing the staged meta like the script does.
// Split out so the box script and the test exercise the same sequence.
func writebackGuestGit(t *testing.T, dir, stageDir string) string {
	t.Helper()
	meta := parseStageMeta(t, filepath.Join(stageDir, StageMetaName))
	g := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	unpack, err := os.Open(filepath.Join(stageDir, StagePackName))
	if err != nil {
		t.Fatal(err)
	}
	defer unpack.Close()
	c := exec.Command("git", "-C", dir, "init", "-q")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	c = exec.Command("git", "unpack-objects", "-q")
	c.Dir = dir
	c.Stdin = unpack
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git unpack-objects: %v: %s", err, out)
	}
	g("-C", dir, "update-ref", "refs/heads/"+meta["stage_branch"], meta["stage_head"])
	g("-C", dir, "symbolic-ref", "HEAD", "refs/heads/"+meta["stage_branch"])
	shallow := filepath.Join(dir, ".git", "shallow")
	if err := os.WriteFile(shallow, []byte(meta["stage_base"]+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if meta["stage_remote"] != "" {
		g("-C", dir, "remote", "add", "origin", meta["stage_remote"])
		g("-C", dir, "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	}
	g("-C", dir, "config", "user.name", meta["stage_ident_name"])
	g("-C", dir, "config", "user.email", meta["stage_ident_email"])
	g("-C", dir, "reset", "-q", "--hard")
	return dir
}

func parseStageMeta(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("bad meta line %q", line)
		}
		v = strings.TrimPrefix(v, "'")
		v = strings.TrimSuffix(v, "'")
		m[k] = v
	}
	return m
}

func TestBuildWritebackStage(t *testing.T) {
	wt, origin, branch := writebackFixture(t)
	files, err := BuildStageBundle(wt, "implementor", origin) // remoteURL = what ArmGitRelay returns in production
	if err != nil {
		t.Fatalf("BuildStageBundle: %v", err)
	}
	if len(files[StagePackName]) == 0 || len(files[StageMetaName]) == 0 {
		t.Fatalf("missing writeback artifacts: pack=%d meta=%d",
			len(files[StagePackName]), len(files[StageMetaName]))
	}
	if _, polluted := files[StageTarName]; polluted {
		t.Error("worktree.tar shipped in a write-back stage — the pack is the content (ENOSPC lesson)")
	}
	meta := parseStageMeta(t, func() string {
		p := filepath.Join(t.TempDir(), StageMetaName)
		os.WriteFile(p, files[StageMetaName], 0o644)
		return p
	}())
	if meta["stage_branch"] != branch {
		t.Errorf("meta stage_branch = %q, want %q", meta["stage_branch"], branch)
	}
	wantHead, _ := gitOut(wt, "rev-parse", "HEAD")
	if meta["stage_head"] != wantHead {
		t.Errorf("meta stage_head = %q, want the real tip %q (SHA parity is the whole point)", meta["stage_head"], wantHead)
	}
	wantBase, _ := gitOut(wt, "merge-base", "HEAD", "origin/main")
	if meta["stage_base"] != wantBase {
		t.Errorf("meta stage_base = %q, want %q", meta["stage_base"], wantBase)
	}
	if meta["stage_remote"] != origin {
		t.Errorf("meta stage_remote = %q, want %q", meta["stage_remote"], origin)
	}
	if meta["stage_ident_name"] != "pipeline worker" || meta["stage_ident_email"] != "worker@maquinista" {
		t.Errorf("meta identity = %q <%q>, want the worktree's resolved config", meta["stage_ident_name"], meta["stage_ident_email"])
	}

	// Guest bootstrap: real SHAs, shallow boundary, then a COMMIT ON TOP and
	// a PUSH to the origin — the push-capable contract, end to end.
	stage := t.TempDir()
	guest := guestWritebackBootstrap(t, files, stage)
	g := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = guest
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if b, err := os.ReadFile(filepath.Join(guest, "feature.txt")); err != nil || string(b) != "the feature, v2\n" {
		t.Errorf("guest feature.txt = %q (err %v)", b, err)
	}
	if s := g("log", "-1", "--format=%s", branch); s != "refine the feature" {
		t.Errorf("guest tip subject = %q", s)
	}
	// Base-relative chain check (origin/main does not exist in-guest until
	// a fetch — the meta's stage_base is the offline boundary).
	if s := g("log", "--format=%s", meta["stage_base"]+".."+branch); !strings.Contains(s, "add the feature") {
		t.Errorf("guest base..branch log = %q — the real commit chain must survive", s)
	}
	writeFile(t, guest, "guest.txt", "guest change\n")
	g("add", "guest.txt")
	g("commit", "-q", "-m", "guest commit on real history")
	g("push", "-q", "origin", branch+":refs/heads/"+branch)
	// The upstream carries the guest commit ON TOP of the real host history.
	up, _ := gitOut(origin, "log", "-1", "--format=%s", branch)
	if up != "guest commit on real history" {
		t.Errorf("upstream %s tip = %q — shallow guest push failed", branch, up)
	}
	parent, _ := gitOut(origin, "rev-parse", branch+"^")
	if parent != wantHead {
		t.Errorf("upstream parent = %q, want the real staged tip %q", parent, wantHead)
	}
	// Traversal regression guard: the pack must NOT carry anything below the
	// shallow boundary. The base commit's parent ("main base") stays
	// host-side; if the guest repo HAS it, the pack walked past the boundary
	// (the --revs bug class — 402 MB full-history pack live on the box).
	baseParent, _ := gitOut(wt, "rev-parse", wantBase+"^")
	probe := exec.Command("git", "-C", guest, "cat-file", "-t", baseParent)
	if probe.Run() == nil {
		t.Error("guest repo holds an object BELOW the shallow boundary — the pack traversed past it (full-history regression)")
	}
}

func TestBuildWritebackStageSnapshotsOriginWhenAhead(t *testing.T) {
	wt, origin, branch := writebackFixture(t)
	// Simulate a guest implementor's push: the guest CONTINUED the worktree
	// branch (staged tip + 1) and the push landed on origin — the host
	// worktree never received it.
	simGuest := t.TempDir()
	g := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=g", "GIT_AUTHOR_EMAIL=g@g", "GIT_COMMITTER_NAME=g", "GIT_COMMITTER_EMAIL=g@g")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	g(simGuest, "clone", "-q", wt, simGuest)           // the guest's staged tip = the worktree HEAD
	g(simGuest, "remote", "set-url", "origin", origin) // its push target is the bare upstream
	writeFile(t, simGuest, "pushed.txt", "landed via the relay\n")
	g(simGuest, "add", ".")
	g(simGuest, "commit", "-q", "-m", "guest pushed commit")
	g(simGuest, "push", "-q", "origin", branch)

	files, err := BuildStageBundle(wt, "fixer", "")
	if err != nil {
		t.Fatalf("BuildStageBundle: %v", err)
	}
	meta := parseStageMeta(t, func() string {
		p := filepath.Join(t.TempDir(), StageMetaName)
		os.WriteFile(p, files[StageMetaName], 0o644)
		return p
	}())
	localHead, _ := gitOut(wt, "rev-parse", "HEAD")
	if meta["stage_head"] == localHead {
		t.Error("stage snapshotted the stale worktree HEAD — the next leg must continue the pushed work")
	}
	remoteTip, _ := gitOut(wt, "rev-parse", "origin/"+branch)
	if meta["stage_head"] != remoteTip {
		t.Errorf("stage_head = %q, want origin/%s (%q)", meta["stage_head"], branch, remoteTip)
	}
	// The staged tree carries the pushed content, not the stale copy.
	stage := t.TempDir()
	guest := guestWritebackBootstrap(t, files, stage)
	b, err := os.ReadFile(filepath.Join(guest, "pushed.txt"))
	if err != nil || string(b) != "landed via the relay\n" {
		t.Errorf("guest pushed.txt = %q (err %v) — authoritative tip not materialized", b, err)
	}
}

func TestBuildWritebackStageKeepsLocalWhenDiverged(t *testing.T) {
	wt, origin, branch := writebackFixture(t)
	// origin/<branch> DIVERGES from the worktree (a foreign force-push).
	g := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=f", "GIT_AUTHOR_EMAIL=f@f", "GIT_COMMITTER_NAME=f", "GIT_COMMITTER_EMAIL=f@f")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	g("fetch", "-q", "origin")
	foreignSHA, _ := gitOut(wt, "rev-parse", "HEAD")
	g("push", "-q", "--force", "origin", "HEAD^:refs/heads/"+branch)
	_ = foreignSHA

	files, err := BuildStageBundle(wt, "implementor", "")
	if err != nil {
		t.Fatalf("BuildStageBundle: %v", err)
	}
	meta := parseStageMeta(t, func() string {
		p := filepath.Join(t.TempDir(), StageMetaName)
		os.WriteFile(p, files[StageMetaName], 0o644)
		return p
	}())
	localHead, _ := gitOut(wt, "rev-parse", "HEAD")
	if meta["stage_head"] != localHead {
		t.Errorf("stage_head = %q, want local HEAD %q (diverged: host truth wins, never silently adopt a foreign rewrite)", meta["stage_head"], localHead)
	}
	_ = origin
}

func TestWritebackRoleRequiresRemoteArmed(t *testing.T) {
	// The spawn gate refuses a write-back role whose relay arm failed; the
	// stage builder itself still produces artifacts (meta remote empty), so
	// the REFUSAL lives in the spawn path — pinned here via the map + the
	// builder contract.
	for role := range guestWritebackRoles {
		if !GuestCapableRoles[role] {
			t.Errorf("write-back role %q is not guest-capable — artifact family unreachable", role)
		}
	}
	wt, _, _ := writebackFixture(t)
	files, err := BuildStageBundle(wt, "implementor", "")
	if err != nil {
		t.Fatalf("BuildStageBundle: %v", err)
	}
	meta := parseStageMeta(t, func() string {
		p := filepath.Join(t.TempDir(), StageMetaName)
		os.WriteFile(p, files[StageMetaName], 0o644)
		return p
	}())
	if meta["stage_remote"] != "" {
		t.Errorf("stage_remote = %q, want empty when no relay armed", meta["stage_remote"])
	}
}

// ------------------------------------------------------- StageWorktreeInto

// recordingStager captures StageIn calls; failStager answers with an error.
type recordingStager struct {
	files map[string][]byte
	id    string
	err   error
}

func (r *recordingStager) StageIn(id string, files map[string][]byte) error {
	if r.err != nil {
		return r.err
	}
	r.id = id
	r.files = files
	return nil
}

func TestStageWorktreeInto(t *testing.T) {
	wt := stageFixture(t)
	rec := &recordingStager{}
	if err := StageWorktreeInto(rec, "reviewer-agent-1", wt, "reviewer", ""); err != nil {
		t.Fatalf("StageWorktreeInto: %v", err)
	}
	if rec.id != "reviewer-agent-1" {
		t.Errorf("StageIn id = %q", rec.id)
	}
	if _, ok := rec.files[StageTarName]; !ok {
		t.Error("tar artifact missing")
	}
	if _, ok := rec.files[StageBundleName]; !ok {
		t.Error("bundle artifact missing")
	}
	// Failure propagates loud.
	wantErr := &recordingStager{err: os.ErrPermission}
	if err := StageWorktreeInto(wantErr, "a", wt, "reviewer", ""); err == nil {
		t.Error("StageIn failure swallowed — must fail loud (no empty-VM spawn)")
	}
}

// ------------------------------------------------------- SpawnFresh wiring

// fakeStagedBackend implements Provider + Stager: records the spawn shape
// and the staged files. The DB-facing paths (spawnFreshVM) run against a
// real pool (dbtest).
type fakeStagedBackend struct {
	fakeBackend
	stager   *recordingStager
	spawnCwd string
	spawnEnv map[string]string
}

func (f *fakeStagedBackend) StageIn(id string, files map[string][]byte) error {
	return f.stager.StageIn(id, files)
}

type fakeInstance struct{ id string }

func (f *fakeInstance) ID() string                          { return f.id }
func (f *fakeInstance) SendKeys(string) error               { return nil }
func (f *fakeInstance) SendKeysWithDelay(string, int) error { return nil }
func (f *fakeInstance) CapturePane(bool) (string, error)    { return "", nil }
func (f *fakeInstance) Kill() error                         { return nil }
func (f *fakeInstance) Alive() bool                         { return true }

func (f *fakeStagedBackend) Spawn(session, id, dir, cmd string, env map[string]string) (sandbox.Instance, error) {
	f.spawnCwd = dir
	f.spawnEnv = env
	return &fakeInstance{id: "vm-" + id}, nil
}

// The reviewer (guest-capable, MAQ-301) rides the provider branch END TO
// END: stage artifacts built from the task worktree reach StageIn BEFORE
// Spawn, the agents row carries the guest cwd, and no tmux window is
// minted. Requires Docker (dbtest); skipped otherwise.
func TestSpawnFreshReviewerStagesWorktree(t *testing.T) {
	pool := testPoolMigrated(t)
	wt := stageFixture(t)
	cfg := baseConfig()
	be := &fakeStagedBackend{stager: &recordingStager{}}
	spawner := &fakeAgentSpawner{}

	// agents.task_id REFERENCES tasks(id) — mint the task row first.
	taskID := "11111111-1111-1111-1111-111111111111"
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tasks (id, title, status, worktree_path) VALUES ($1, 'stage-in fixture', 'claimed', $2)`,
		taskID, wt); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	id, err := SpawnFresh(context.Background(), pool, cfg, FreshParams{
		AgentID: "reviewer-stage-1",
		CWD:     wt,
		Role:    "reviewer",
		TaskID:  taskID,
		Prov:    be,
	}, spawner)
	if err != nil {
		t.Fatalf("SpawnFresh: %v", err)
	}
	if id != "vm-reviewer-stage-1" {
		t.Errorf("windowID = %q", id)
	}
	if be.stager.id != "reviewer-stage-1" || be.stager.files == nil {
		t.Fatalf("stage-in never reached the backend (id=%q files=%v)", be.stager.id, be.stager.files)
	}
	if _, ok := be.stager.files[StageTarName]; !ok {
		t.Error("worktree.tar not staged")
	}
	if _, ok := be.stager.files[StageBundleName]; !ok {
		t.Error("task.bundle not staged")
	}
	if be.spawnCwd != sandbox.GuestWorkDir {
		t.Errorf("spawn cwd = %q, want guest work dir", be.spawnCwd)
	}
	if !spawner.spawned["reviewer-stage-1"] {
		t.Error("sidecar inbox goroutine not started")
	}
	var cwd string
	if err := pool.QueryRow(context.Background(),
		`SELECT cwd FROM agents WHERE id='reviewer-stage-1'`).Scan(&cwd); err != nil {
		t.Fatalf("agents row: %v", err)
	}
	if cwd != sandbox.GuestWorkDir {
		t.Errorf("agents.cwd = %q, want the guest path (respawn feeds it back)", cwd)
	}
	// MAQ-501: every guest gets universal pi.dev + the model rule; the
	// reviewer profile carries no role extras (no api.github.com, no Go proxy
	// trio).
	var n int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sandbox_egress_rules
		WHERE agent_id='reviewer-stage-1' AND host='pi.dev' AND credential_ref IS NULL`).Scan(&n); err != nil {
		t.Fatalf("pi.dev rule row: %v", err)
	}
	if n != 1 {
		t.Errorf("pi.dev rule rows = %d, want 1 (universal guest seed)", n)
	}
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sandbox_egress_rules
		WHERE agent_id='reviewer-stage-1' AND host='openrouter.ai' AND credential_ref='openrouter'`).Scan(&n); err != nil {
		t.Fatalf("model rule row: %v", err)
	}
	if n != 1 {
		t.Errorf("model rule rows = %d, want 1", n)
	}
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sandbox_egress_rules
		WHERE agent_id='reviewer-stage-1' AND host='api.github.com'`).Scan(&n); err != nil {
		t.Fatalf("api.github.com rule check: %v", err)
	}
	if n != 0 {
		t.Errorf("reviewer got %d api.github.com rule rows, want 0 (merger-only)", n)
	}
	for _, host := range guestModuleProxyHosts {
		if err := pool.QueryRow(context.Background(), `
			SELECT count(*) FROM sandbox_egress_rules
			WHERE agent_id='reviewer-stage-1' AND host=$1`, host).Scan(&n); err != nil {
			t.Fatalf("toolchain rule check %s: %v", host, err)
		}
		if n != 0 {
			t.Errorf("reviewer got %d %s rule rows, want 0 (reviewer profile is model host only)", n, host)
		}
	}
}

// A provider WITHOUT the Stager capability must make a guest-capable role's
// spawn FAIL LOUD — never fall back to tmux, never boot an empty VM.
func TestSpawnFreshGuestRoleWithoutStagerFailsLoud(t *testing.T) {
	pool := testPoolMigrated(t)
	wt := stageFixture(t)
	cfg := baseConfig()
	be := &fakeBackend{name: "firecracker"} // Provider only — no Stager
	taskID := "22222222-2222-2222-2222-222222222222"
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tasks (id, title, status, worktree_path) VALUES ($1, 'nostage fixture', 'claimed', $2)`,
		taskID, wt); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	_, err := SpawnFresh(context.Background(), pool, cfg, FreshParams{
		AgentID: "reviewer-nostage-1",
		CWD:     wt,
		Role:    "reviewer",
		TaskID:  taskID,
		Prov:    be,
	}, &fakeAgentSpawner{})
	if err == nil {
		t.Fatal("SpawnFresh succeeded without stage-in capability — must fail loud (ADR-0021)")
	}
	if !strings.Contains(err.Error(), "sandbox.Stager") {
		t.Errorf("error should name the missing capability: %v", err)
	}
}

// ---- write-back spawn wiring (MAQ-304) ----

// TestSpawnFreshImplementorWritebackStage: the implementor (write-back
// role, P5 cutover) rides the provider branch with the RW artifact family,
// the git relay ARMED (fatal when not), and the completion + git env.
func TestSpawnFreshImplementorWritebackStage(t *testing.T) {
	pool := testPoolMigrated(t)
	wt, _, branch := writebackFixture(t)
	// ArmGitRelay resolves the slug off the origin URL — point the fixture's
	// origin at a slug-shaped URL like a real checkout carries.
	url := "https://github.com/acme/widget.git"
	g := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	g("remote", "set-url", "origin", url)

	cfg := baseConfig()
	be := &fakeStagedBackend{stager: &recordingStager{}}
	spawner := &fakeAgentSpawner{}
	taskID := "33333333-3333-3333-3333-333333333333"
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tasks (id, title, status, worktree_path) VALUES ($1, 'writeback fixture', 'claimed', $2)`,
		taskID, wt); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	id, err := SpawnFresh(context.Background(), pool, cfg, FreshParams{
		AgentID: "implementor-vm-1",
		CWD:     wt,
		Role:    "implementor",
		TaskID:  taskID,
		Prov:    be,
	}, spawner)
	if err != nil {
		t.Fatalf("SpawnFresh: %v", err)
	}
	if id != "vm-implementor-vm-1" {
		t.Errorf("windowID = %q", id)
	}
	// RW artifact family — pack + meta, NO replay bundle.
	if _, ok := be.stager.files[StagePackName]; !ok {
		t.Error("task.pack not staged (write-back family missing)")
	}
	if _, ok := be.stager.files[StageMetaName]; !ok {
		t.Error("task.meta not staged")
	}
	if _, polluted := be.stager.files[StageBundleName]; polluted {
		t.Error("replay bundle staged for a write-back role")
	}
	// Env contract: task id + git seam, never DB/HOST pointers.
	if be.spawnEnv["MAQUINISTA_TASK_ID"] != taskID {
		t.Errorf("MAQUINISTA_TASK_ID = %q, want %q", be.spawnEnv["MAQUINISTA_TASK_ID"], taskID)
	}
	if want := "http://git.relay/acme/widget.git"; be.spawnEnv["MAQUINISTA_GIT_REMOTE"] != want {
		t.Errorf("MAQUINISTA_GIT_REMOTE = %q, want %q", be.spawnEnv["MAQUINISTA_GIT_REMOTE"], want)
	}
	if be.spawnEnv["MAQUINISTA_GIT_BRANCH"] != branch {
		t.Errorf("MAQUINISTA_GIT_BRANCH = %q, want %q", be.spawnEnv["MAQUINISTA_GIT_BRANCH"], branch)
	}
	// MAQ-492: the in-guest proof needs the public module proxy; without
	// these env values the baked `go` cannot resolve one dependency.
	if got := be.spawnEnv["GOPROXY"]; got != "https://proxy.golang.org" {
		t.Errorf("GOPROXY = %q, want the public module proxy", got)
	}
	if got := be.spawnEnv["GOSUMDB"]; got != "sum.golang.org" {
		t.Errorf("GOSUMDB = %q, want sum.golang.org", got)
	}
	if got := be.spawnEnv["GOTOOLCHAIN"]; got != "auto" {
		t.Errorf("GOTOOLCHAIN = %q, want auto (newer go directive downloads via the proxy)", got)
	}
	if got := be.spawnEnv["GOMODCACHE"]; got != "/root/go/pkg/mod" {
		t.Errorf("GOMODCACHE = %q, want the guest-home module cache", got)
	}
	for _, poison := range []string{"DATABASE_URL", "MAQUINISTA_DONE"} {
		if v, ok := be.spawnEnv[poison]; ok {
			t.Errorf("guest env carries %s=%q", poison, v)
		}
	}
	// The arm's rule row landed (the egress factory serves the relay only
	// when the agent has one).
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM sandbox_egress_rules WHERE agent_id='implementor-vm-1' AND host='git.relay'`).Scan(&n); err != nil {
		t.Fatalf("rule row: %v", err)
	}
	if n != 1 {
		t.Errorf("git.relay rule rows = %d, want 1", n)
	}
	// The model-provider rule seeded at spawn (p5gate gap): the guest's pi
	// runs the BAKED default (openrouter/deepseek-v4.1-flash) — the rule must
	// match or the leg starves at its first model call.
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM sandbox_egress_rules WHERE agent_id='implementor-vm-1' AND host='openrouter.ai' AND credential_ref='openrouter'`).Scan(&n); err != nil {
		t.Fatalf("model rule row: %v", err)
	}
	if n != 1 {
		t.Errorf("api.z.ai rule rows = %d, want 1 (guest leg starves without it)", n)
	}
	// MAQ-492 toolchain rules: guest `go` tunnels to the public module
	// proxy, checksum DB, and the storage redirect target. All anonymous.
	for _, host := range guestModuleProxyHosts {
		if err := pool.QueryRow(context.Background(), `
			SELECT count(*) FROM sandbox_egress_rules
			WHERE agent_id='implementor-vm-1' AND host=$1 AND credential_ref IS NULL`, host).Scan(&n); err != nil {
			t.Fatalf("toolchain rule row %s: %v", host, err)
		}
		if n != 1 {
			t.Errorf("%s rule rows = %d, want 1 (go cannot fetch deps without it)", host, n)
		}
	}
}

// MAQ-501: merger spawn seeds the role profile alongside the universal and
// model rules — credentialed api.github.com (ref github, resolved host-side
// via MAQUINISTA_EGRESS_CRED_GITHUB), anonymous pi.dev, the model rule, the
// Go module-proxy trio and the git.relay seam. Mirrors the gitrelay proof
// shape: the rule rows are read back from the real DB after a full SpawnFresh.
func TestSpawnFreshMergerEgressProfile(t *testing.T) {
	pool := testPoolMigrated(t)
	wt, _, _ := writebackFixture(t)
	cmd := exec.Command("git", "-C", wt, "remote", "set-url", "origin", "https://github.com/acme/widget.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote set-url origin: %v: %s", err, out)
	}

	cfg := baseConfig()
	be := &fakeStagedBackend{stager: &recordingStager{}}
	taskID := "55555555-5555-5555-5555-555555555555"
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tasks (id, title, status, worktree_path) VALUES ($1, 'merger profile fixture', 'claimed', $2)`,
		taskID, wt); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	if _, err := SpawnFresh(context.Background(), pool, cfg, FreshParams{
		AgentID: "merger-profile-1",
		CWD:     wt,
		Role:    "merger",
		TaskID:  taskID,
		Prov:    be,
	}, &fakeAgentSpawner{}); err != nil {
		t.Fatalf("SpawnFresh(merger): %v", err)
	}
	var n int
	// Universal pi.dev, anonymous.
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sandbox_egress_rules
		WHERE agent_id='merger-profile-1' AND host='pi.dev' AND credential_ref IS NULL`).Scan(&n); err != nil {
		t.Fatalf("pi.dev rule row: %v", err)
	}
	if n != 1 {
		t.Errorf("pi.dev rule rows = %d, want 1", n)
	}
	// Merger-specific credentialed GitHub REST.
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sandbox_egress_rules
		WHERE agent_id='merger-profile-1' AND host='api.github.com' AND credential_ref='github'`).Scan(&n); err != nil {
		t.Fatalf("api.github.com rule row: %v", err)
	}
	if n != 1 {
		t.Errorf("api.github.com github rule rows = %d, want 1", n)
	}
	// Model host + cred.
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sandbox_egress_rules
		WHERE agent_id='merger-profile-1' AND host='openrouter.ai' AND credential_ref='openrouter'`).Scan(&n); err != nil {
		t.Fatalf("model rule row: %v", err)
	}
	if n != 1 {
		t.Errorf("model rule rows = %d, want 1", n)
	}
	// git.relay write-back seam.
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sandbox_egress_rules
		WHERE agent_id='merger-profile-1' AND host='git.relay' AND credential_ref IS NULL`).Scan(&n); err != nil {
		t.Fatalf("git.relay rule row: %v", err)
	}
	if n != 1 {
		t.Errorf("git.relay rule rows = %d, want 1", n)
	}
	// Go module-proxy trio kept for merger in-guest proofs.
	for _, host := range guestModuleProxyHosts {
		if err := pool.QueryRow(context.Background(), `
			SELECT count(*) FROM sandbox_egress_rules
			WHERE agent_id='merger-profile-1' AND host=$1 AND credential_ref IS NULL`, host).Scan(&n); err != nil {
			t.Fatalf("toolchain rule row %s: %v", host, err)
		}
		if n != 1 {
			t.Errorf("%s rule rows = %d, want 1", host, n)
		}
	}
	// Seeding is idempotent across respawn: a second call inserts nothing.
	if err := SeedGuestEgressProfile(context.Background(), pool, "merger-profile-1", "merger", ""); err != nil {
		t.Fatalf("SeedGuestEgressProfile respawn re-seed: %v", err)
	}
	var total int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sandbox_egress_rules WHERE agent_id='merger-profile-1'`).Scan(&total); err != nil {
		t.Fatalf("rule count: %v", err)
	}
	if want := 1 + 1 + 1 + 1 + len(guestModuleProxyHosts); total != want {
		t.Errorf("total rule rows after re-seed = %d, want %d (no duplicates)", total, want)
	}
	if be.spawnEnv["MAQUINISTA_GIT_REMOTE"] != "http://git.relay/acme/widget.git" {
		t.Errorf("MAQUINISTA_GIT_REMOTE = %q, want the relay URL", be.spawnEnv["MAQUINISTA_GIT_REMOTE"])
	}
}

// TestSpawnFreshImplementorWithoutGitSeamFailsLoud: a write-back guest
// whose origin is unresolvable (no remote) must NOT spawn — no half-capable
// VM, no tmux fallback.
func TestSpawnFreshImplementorWithoutGitSeamFailsLoud(t *testing.T) {
	pool := testPoolMigrated(t)
	wt := stageFixture(t) // no origin remote at all
	cfg := baseConfig()
	taskID := "44444444-4444-4444-4444-444444444444"
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tasks (id, title, status, worktree_path) VALUES ($1, 'noseam fixture', 'claimed', $2)`,
		taskID, wt); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	_, err := SpawnFresh(context.Background(), pool, cfg, FreshParams{
		AgentID: "implementor-noseam-1",
		CWD:     wt,
		Role:    "implementor",
		TaskID:  taskID,
		Prov:    &fakeStagedBackend{stager: &recordingStager{}},
	}, &fakeAgentSpawner{})
	if err == nil {
		t.Fatal("SpawnFresh succeeded without a git seam for a write-back role — must fail loud (MAQ-304)")
	}
	if !strings.Contains(err.Error(), "git relay") {
		t.Errorf("error should name the git relay: %v", err)
	}
}

// ---- shared test helpers (pool + spawner) ----
func testPoolMigrated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return pool
}

type fakeAgentSpawner struct{ spawned map[string]bool }

func (f *fakeAgentSpawner) Spawn(agentID string) {
	if f.spawned == nil {
		f.spawned = map[string]bool{}
	}
	f.spawned[agentID] = true
}

// TestStageWorktreeIntoWithManifest pins the MAQ-493 stage half: the generated
// environment manifest rides the same flat /stage seam as the worktree
// artifacts (rc.sandbox installs it as .pi/APPEND_SYSTEM.md).
func TestStageWorktreeIntoWithManifest(t *testing.T) {
	wt := stageFixture(t)
	rec := &recordingStager{}
	manifest := []byte("## Environment manifest\n\ngenerated facts\n")
	if err := StageWorktreeIntoWithManifest(rec, "impl-agent-1", wt, "implementor", "", manifest); err != nil {
		t.Fatalf("StageWorktreeIntoWithManifest: %v", err)
	}
	got, ok := rec.files["guest_manifest.md"]
	if !ok {
		t.Fatal("guest_manifest.md not staged with the worktree")
	}
	if string(got) != string(manifest) {
		t.Errorf("manifest staged as %q", got)
	}
	// The old entry point stays manifest-free (host-bound/test callers).
	rec = &recordingStager{}
	if err := StageWorktreeInto(rec, "reviewer-agent-2", wt, "reviewer", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.files["guest_manifest.md"]; ok {
		t.Error("StageWorktreeInto unexpectedly staged a manifest")
	}
}
