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
	files, err := BuildStageBundle(wt)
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
	if _, err := BuildStageBundle(t.TempDir()); err == nil {
		t.Error("non-git dir accepted")
	}
	if _, err := BuildStageBundle(""); err == nil {
		t.Error("empty worktree accepted")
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
	if err := StageWorktreeInto(rec, "reviewer-agent-1", wt); err != nil {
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
	if err := StageWorktreeInto(wantErr, "a", wt); err == nil {
		t.Error("StageIn failure swallowed — must fail loud (no empty-VM spawn)")
	}
}

// ------------------------------------------------------- SpawnFresh wiring

// fakeStagedBackend implements Provider + Stager: records the spawn shape
// and the staged files. The DB-facing paths (spawnFreshVM) run against a
// real pool (dbtest).
type fakeStagedBackend struct {
	fakeBackend
	stager *recordingStager
	spawnCwd string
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
