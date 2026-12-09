// stage.go — task-worktree stage artifacts for guest-capable roles
// (ADR-0021 unblock 4, MAQ-301). Two artifacts cross the guest boundary:
//
//	worktree.tar — `git archive HEAD`: the committed tree of the task
//	  branch, expanded by the guest init into /work. Only COMMITTED content
//	  crosses — untracked scratch (.env files, plan notes, credentials) can
//	  never reach a VM, which is also the credential-hygiene story.
//
//	task.bundle — a self-contained git bundle of the task branch: enough
//	  state for the guest to see the branch structure and compute the
//	  base…HEAD review diff with no network. A naive
//	  `git bundle create f HEAD origin/main` packs the full shared history,
//	  which on this repo measures 385 MB (every PR commits a ~19 MB
//	  internal/dashboard/standalone.tgz; ~20 of those blobs are reachable
//	  from the tips) and would not fit the staging budget. Instead the
//	  bundle is REBUILT in a temp seed repo: one commit carrying the exact
//	  merge-base tree, then one commit per task-branch commit replaying the
//	  ORIGINAL tree and subject, chained linearly. The seed reads the
//	  shared object store through objects/info/alternates (read-only —
//	  nothing is written into the host repo, a hard rule for spawn paths
//	  operating on shared worktrees); its own rewritten commits land in the
//	  temp dir. Measured: 36 MB vs 385 MB. SHA parity with the host is lost
//	  by construction (the guest never pushes; VERDICT is text-only) —
//	  trees, commit subjects and the base…HEAD diff are exact.
//
// The bundle carries two refs: refs/heads/task at the replayed tip and
// refs/heads/origin/main at the replayed base-tree commit, so the guest's
// natural review command — `git diff origin/main...task` — just works.
package agentspawn

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// Stage artifact names under /stage (guest side) — also the firecracker
// stageDir basenames (host side).
const (
	StageTarName    = "worktree.tar"
	StageBundleName = "task.bundle"
)

// baseRefCandidates is the merge-base resolution ladder, first match wins.
var baseRefCandidates = []string{"origin/main", "main", "origin/master", "master"}

// gitOut runs git in dir and returns trimmed stdout, failing loud on
// non-zero exit with stderr context.
func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// gitBytes is gitOut for binary output (git archive).
func gitBytes(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// commonGitDir resolves the worktree's SHARED git dir (absolute): a linked
// worktree's rev-parse --git-common-dir already answers absolute, a main
// worktree answers relative (".git"). The alternates path must be absolute
// — the seed lives in a temp dir elsewhere.
func commonGitDir(worktree string) (string, error) {
	dir, err := gitOut(worktree, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(worktree, dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(filepath.Join(abs, "objects")); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("stage: %s has no objects dir", abs)
	}
	return abs, nil
}

// resolveBaseRef finds the base branch the task branch forked from and
// returns its merge-base commit with HEAD.
func resolveBaseRef(worktree string) (string, error) {
	for _, ref := range baseRefCandidates {
		if _, err := gitOut(worktree, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
			continue
		}
		base, err := gitOut(worktree, "merge-base", "HEAD", ref)
		if err != nil {
			return "", fmt.Errorf("stage: merge-base HEAD %s: %w", ref, err)
		}
		return base, nil
	}
	return "", fmt.Errorf("stage: no base ref found (tried %s) — a guest reviewer without a base cannot compute the review diff", strings.Join(baseRefCandidates, ", "))
}

// BuildStageBundle produces the two stage artifacts from the task worktree.
// The map is keyed by /stage basename; values are in-memory copies (the
// stage seam takes bytes — tens of MB transient per reviewer spawn).
func BuildStageBundle(worktree string) (map[string][]byte, error) {
	if worktree == "" {
		return nil, fmt.Errorf("stage: no worktree")
	}
	if inside, err := gitOut(worktree, "rev-parse", "--is-inside-work-tree"); err != nil || inside != "true" {
		return nil, fmt.Errorf("stage: %s is not a git worktree", worktree)
	}
	base, err := resolveBaseRef(worktree)
	if err != nil {
		return nil, err
	}

	// 1. Committed tree tar. git archive reads HEAD only — the untracked
	// surface (and everything in it) stays host-side.
	tarBuf, err := gitBytes(worktree, "archive", "--format=tar", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("stage: archive HEAD: %w", err)
	}

	// 2. Seed repo → replayed bundle. alternates gives the seed READ access
	// to the shared object store; the seed's rewritten commits land in its
	// own temp dir — nothing is ever written into the shared repo.
	gitDir, err := commonGitDir(worktree)
	if err != nil {
		return nil, fmt.Errorf("stage: git common dir: %w", err)
	}
	seed, err := os.MkdirTemp("", "stage-seed-")
	if err != nil {
		return nil, fmt.Errorf("stage: seed dir: %w", err)
	}
	defer os.RemoveAll(seed)
	if out, err := gitOut(seed, "init", "--bare", "-q"); err != nil {
		return nil, fmt.Errorf("stage: seed init: %w (%s)", err, out)
	}
	if err := os.MkdirAll(filepath.Join(seed, "objects", "info"), 0o755); err != nil {
		return nil, fmt.Errorf("stage: seed layout: %w", err)
	}
	if err := os.WriteFile(filepath.Join(seed, "objects", "info", "alternates"), []byte(filepath.Join(gitDir, "objects")+"\n"), 0o644); err != nil {
		return nil, fmt.Errorf("stage: seed alternates: %w", err)
	}

	stageIdent := []string{
		"GIT_AUTHOR_NAME=maquinista-stage", "GIT_AUTHOR_EMAIL=stage@maquinista.invalid",
		"GIT_COMMITTER_NAME=maquinista-stage", "GIT_COMMITTER_EMAIL=stage@maquinista.invalid",
	}

	// Base-tree commit: the fork point's EXACT tree, so the guest diff
	// against origin/main is byte-identical to the host's.
	baseTree, err := gitOut(worktree, "rev-parse", base+"^{tree}")
	if err != nil {
		return nil, fmt.Errorf("stage: base tree: %w", err)
	}
	tip, err := commitTree(seed, stageIdent, baseTree, "", fmt.Sprintf("stage-in: base %s", base))
	if err != nil {
		return nil, err
	}
	baseRef := tip

	// Replay every task-branch commit in order: original tree, original
	// subject, linear chain.
	commits, err := gitOut(worktree, "rev-list", "--reverse", base+"..HEAD")
	if err != nil {
		return nil, fmt.Errorf("stage: list task commits: %w", err)
	}
	for _, c := range strings.Split(commits, "\n") {
		if strings.TrimSpace(c) == "" {
			continue
		}
		tree, err := gitOut(worktree, "rev-parse", c+"^{tree}")
		if err != nil {
			return nil, fmt.Errorf("stage: tree of %s: %w", c, err)
		}
		subject, err := gitOut(worktree, "log", "-1", "--format=%s", c)
		if err != nil {
			return nil, fmt.Errorf("stage: subject of %s: %w", c, err)
		}
		tip, err = commitTree(seed, stageIdent, tree, tip, subject)
		if err != nil {
			return nil, err
		}
	}

	if out, err := gitOut(seed, "update-ref", "refs/heads/task", tip); err != nil {
		return nil, fmt.Errorf("stage: ref task: %w (%s)", err, out)
	}
	if out, err := gitOut(seed, "update-ref", "refs/heads/origin/main", baseRef); err != nil {
		return nil, fmt.Errorf("stage: ref origin/main: %w (%s)", err, out)
	}
	bundlePath := filepath.Join(seed, "task.bundle")
	if out, err := gitOut(seed, "bundle", "create", bundlePath, "refs/heads/task", "refs/heads/origin/main"); err != nil {
		return nil, fmt.Errorf("stage: bundle create: %w (%s)", err, out)
	}
	bundleBuf, err := os.ReadFile(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("stage: read bundle: %w", err)
	}

	return map[string][]byte{
		StageTarName:    tarBuf,
		StageBundleName: bundleBuf,
	}, nil
}

// commitTree creates one rewritten commit in the seed repo via plumbing.
func commitTree(seed string, ident []string, tree, parent, msg string) (string, error) {
	args := []string{"commit-tree", tree}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	args = append(args, "-m", msg)
	cmd := exec.Command("git", args...)
	cmd.Dir = seed
	cmd.Env = append(os.Environ(), ident...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("stage: commit-tree %s: %w: %s", tree, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// StageWorktreeInto stages the task worktree for a guest-capable role.
// Called by SpawnFresh's firecracker branch and by reconcile respawnAgent
// (crashed VM = respawn = fresh stage). Every failure here is LOUD: a
// guest-capable role without its worktree would boot into an empty /work
// and fabricate output — exactly the failure ADR-0021's unblock 4 exists
// to prevent. There is no tmux fallback on this path.
func StageWorktreeInto(stager sandbox.Stager, agentID, worktree string) error {
	files, err := BuildStageBundle(worktree)
	if err != nil {
		return fmt.Errorf("agentspawn: stage artifacts for %s (worktree %s): %w", agentID, worktree, err)
	}
	if err := stager.StageIn(agentID, files); err != nil {
		return fmt.Errorf("agentspawn: stage-in for %s: %w", agentID, err)
	}
	log.Printf("agentspawn: staged task worktree %s into %s (%s %d B, %s %d B)",
		worktree, agentID, StageTarName, len(files[StageTarName]), StageBundleName, len(files[StageBundleName]))
	return nil
}
