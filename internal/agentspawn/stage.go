// stage.go — task-worktree stage artifacts for guest-capable roles
// (ADR-0021 unblock 4, MAQ-301; write-back variant MAQ-304). Two stage
// FAMILIES exist, selected by role:
//
// RO (reviewer — read-only surface, VERDICT parsed host-side):
//
//	worktree.tar — `git archive <authoritative tip>`: the committed tree of
//	  the task branch, expanded by the guest init into /work. Only COMMITTED
//	  content crosses — untracked scratch (.env files, plan notes,
//	  credentials) can never reach a VM, which is also the
//	  credential-hygiene story. The tip is origin/<branch> when guest pushes
//	  are ahead of the host worktree (same rule as the write-back family):
//	  a reviewer must see the branch the relay carries, not a stale HEAD.
//
//	task.bundle — a self-contained git bundle of the task branch: enough
//	  state for the guest to see the branch structure and compute the
//	  base…HEAD review diff with no network. A naive
//	  `git bundle create f HEAD origin/main` packs the full shared history,
//	  which on this repo measured 385 MB while the agent still embedded the
//	  ~19 MB dashboard tarball (retired in MAQ-89); those historical blobs are
//	  still reachable from old tips and would not fit the staging budget. Instead the
//	  bundle is REBUILT in a temp seed repo: one commit carrying the exact
//	  merge-base tree, then one commit per task-branch commit replaying the
//	  ORIGINAL tree and subject, chained linearly. The seed reads the
//	  shared object store through objects/info/alternates (read-only —
//	  nothing is written into the host repo, a hard rule for spawn paths
//	  operating on shared worktrees); its own rewritten commits land in the
//	  temp dir. Measured: 36 MB vs 385 MB. SHA parity with the host is lost
//	  by construction (the RO guest never pushes; VERDICT is text-only) —
//	  trees, commit subjects and the base…HEAD diff are exact.
//
//	The bundle carries two refs: refs/heads/task at the replayed tip and
//	refs/heads/origin/main at the replayed base-tree commit, so the guest's
//	natural review command — `git diff origin/main...task` — just works.
//
// RW (implementor/fixer/merger — the push-capable set, MAQ-304): these
// roles deliver through the credentialed git relay (MAQ-302), so their git
// state MUST carry REAL SHAs — a push of replayed commits would diverge the
// upstream branch and poison the PR. Artifacts (NO tar: the pack carries
// the tip's complete tree and the guest's `git reset --hard` materializes
// /work from it — shipping both doubled the cost and blew the 512M rootfs
// disk ENOSPC-tight on the box, live-found in the MAQ-304 proof):
//
//	task.pack — a thin git pack with REAL SHAs: the tip's FULL tree plus
//	  every commit from the tip back to the merge-base (inclusive), and
//	  nothing below that boundary. rev-list's reachability exclusion would
//	  silently drop the tip tree (trees shared with the base's parent are
//	  "uninteresting"), so the tree is enumerated explicitly via ls-tree
//	  -r -t and unioned with the commit chain — measured 37 MB on this
//	  repo, against the 385 MB full-history bundle. The merge-base commit
//	  object is included so refs/heads/<branch> is a complete chain whose
//	  ROOT parent is simply absent.
//
//	task.meta — a flat KEY=VALUE file the guest rc.sandbox `.`-sources to
//	  bootstrap: the branch NAME the guest must use (the host worktree's
//	  branch — pushes land on the same upstream ref the pipeline's merge
//	  machinery and PR drainer address), the head/base SHAs, the relay
//	  remote URL (empty = no git seam armed — pushes will fail loudly
//	  in-guest), and the commit identity (the host checkout's resolved
//	  user.name/user.email, so guest commits attribute like host panes).
//
//	The guest repo is created SHALLOW (the merge-base SHA written into
//	.git/shallow): fetch/push negotiation then only ever exchanges the
//	slice above the boundary — the guest never downloads main's history
//	through the relay, and pushing from a shallow repo whose boundary the
//	upstream holds is a supported git flow (box-verified: a shallow guest
//	committed on top of real main history and pushed a fast-forward).
package agentspawn

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/maquinista-labs/maquinista/internal/envmanifest"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// Stage artifact names under /stage (guest side) — also the firecracker
// stageDir basenames (host side).
const (
	StageTarName    = "worktree.tar"
	StageBundleName = "task.bundle"
	StagePackName   = "task.pack"
	StageMetaName   = "task.meta"
)

// guestWritebackRoles names the guest-capable roles whose deliverable is a
// PUSHED branch through the credentialed git relay (MAQ-302): implementor,
// fixer and merger. Their stage carries REAL-SHA git state (task.pack +
// task.meta); every other guest-capable role (the reviewer) gets the
// read-only replay bundle. Membership must stay a subset of
// GuestCapableRoles — these roles spawn on VMs only because that map says
// so; this one only picks the artifact family.
var guestWritebackRoles = map[string]bool{
	"implementor": true,
	"fixer":       true,
	"merger":      true,
}

// GuestWritebackRoles reports whether role delivers through git push
// (exported for the wiring: cmd_start arms the relay fatally for these
// roles and reconcile mirrors the rule on respawn).
func GuestWritebackRoles(role string) bool { return guestWritebackRoles[role] }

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

// BuildStageBundle produces the stage artifacts from the task worktree.
// The map is keyed by /stage basename; values are in-memory copies (the
// stage seam takes bytes — tens of MB transient per guest spawn). The role
// selects the family: RW roles (push through the git relay) get the
// real-SHA write-back pack; every other guest-capable role gets the
// read-only replay bundle. remoteURL is the git.relay URL the guest will
// push to (empty = no seam armed — legal only for RO roles; write-back
// callers must have refused the spawn before staging).
func BuildStageBundle(worktree, role, remoteURL string) (map[string][]byte, error) {
	if worktree == "" {
		return nil, fmt.Errorf("stage: no worktree")
	}
	if guestWritebackRoles[role] {
		return buildWritebackStage(worktree, remoteURL)
	}
	return buildReplayStage(worktree)
}
func buildReplayStage(worktree string) (map[string][]byte, error) {
	if inside, err := gitOut(worktree, "rev-parse", "--is-inside-work-tree"); err != nil || inside != "true" {
		return nil, fmt.Errorf("stage: %s is not a git worktree", worktree)
	}
	// The review surface is the task BRANCH, not the host worktree's local
	// HEAD: a guest implementor/fixer pushes through the relay and the host
	// worktree never receives those commits. Snapshot the authoritative tip
	// (origin/<branch> when strictly ahead) exactly like the write-back
	// family. A detached worktree has no branch to resolve and keeps HEAD.
	tip, err := gitOut(worktree, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("stage: rev-parse HEAD: %w", err)
	}
	if branch, berr := gitOut(worktree, "branch", "--show-current"); berr == nil && branch != "" {
		var fromOrigin bool
		tip, fromOrigin, err = authoritativeTip(worktree, branch)
		if err != nil {
			return nil, err
		}
		if fromOrigin {
			log.Printf("stage: %s: guest pushes detected — snapshotting origin/%s (%s), not the stale worktree HEAD", worktree, branch, tip)
		}
	}
	base, err := resolveBaseRefAt(worktree, tip)
	if err != nil {
		return nil, err
	}

	// 1. Committed tree tar. git archive reads the resolved tip only — the
	// untracked surface (and everything in it) stays host-side.
	tarBuf, err := gitBytes(worktree, "archive", "--format=tar", tip)
	if err != nil {
		return nil, fmt.Errorf("stage: archive %s: %w", tip, err)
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
	stageTip, err := commitTree(seed, stageIdent, baseTree, "", fmt.Sprintf("stage-in: base %s", base))
	if err != nil {
		return nil, err
	}
	baseRef := stageTip

	// Replay every task-branch commit in order: original tree, original
	// subject, linear chain.
	commits, err := gitOut(worktree, "rev-list", "--reverse", base+".."+tip)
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
		stageTip, err = commitTree(seed, stageIdent, tree, stageTip, subject)
		if err != nil {
			return nil, err
		}
	}

	if out, err := gitOut(seed, "update-ref", "refs/heads/task", stageTip); err != nil {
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

// authoritativeTip resolves the tip the RW stage snapshots: when the task
// branch already carries guest pushes the host worktree never received
// (the guest works a staged copy; its commits reach origin through the
// relay), origin/<branch> is strictly ahead of local HEAD and IS the truth
// the next leg must continue. Local HEAD stays the source when the remote
// is not ahead (never-pushed branch, or work the worktree already holds).
// The fetch is scoped to the task branch only — a full fetch would pull
// every sibling task branch's objects into the shared store. A failed
// fetch (offline host, nonexistent upstream ref) means "no guest pushes
// visible" — stage local HEAD, loudly.
func authoritativeTip(worktree, branch string) (tip string, fromOrigin bool, err error) {
	local, err := gitOut(worktree, "rev-parse", "HEAD")
	if err != nil {
		return "", false, fmt.Errorf("rev-parse HEAD: %w", err)
	}
	tracking := "refs/remotes/origin/" + branch
	if out, ferr := gitOut(worktree, "fetch", "--quiet", "origin",
		"+refs/heads/"+branch+":"+tracking); ferr != nil {
		log.Printf("stage: origin fetch for %s in %s failed (staging local HEAD): %v (%s)",
			branch, worktree, ferr, strings.TrimSpace(out))
		return local, false, nil
	}
	remote, err := gitOut(worktree, "rev-parse", "--verify", "--quiet", tracking+"^{commit}")
	if err != nil || remote == "" {
		return local, false, nil // ref vanished between fetch and read — local HEAD
	}
	if remote == local {
		return local, false, nil
	}
	if err := exec.Command("git", "-C", worktree, "merge-base", "--is-ancestor", local, remote).Run(); err != nil {
		// non-zero = not an ancestor (diverged or ahead): the worktree holds
		// something origin does not — host truth wins, loud log.
		log.Printf("stage: origin/%s not ahead of local HEAD in %s (diverged or host-only work) — staging local HEAD", branch, worktree)
		return local, false, nil
	}
	return remote, true, nil
}

// buildWritebackStage produces the push-capable artifact family: tar of the
// authoritative tip's committed tree, a thin REAL-SHA pack (tip tree +
// commit chain down to the merge-base), and the KEY=VALUE bootstrap meta.
// remoteURL is the guest-facing relay remote ("" = no seam armed).
func buildWritebackStage(worktree, remoteURL string) (map[string][]byte, error) {
	if inside, err := gitOut(worktree, "rev-parse", "--is-inside-work-tree"); err != nil || inside != "true" {
		return nil, fmt.Errorf("stage: %s is not a git worktree", worktree)
	}
	branch, err := gitOut(worktree, "branch", "--show-current")
	if err != nil || branch == "" {
		return nil, fmt.Errorf("stage: %s has no checked-out branch (detached HEAD?) — a write-back guest cannot know which upstream ref to push", worktree)
	}
	tip, fromOrigin, err := authoritativeTip(worktree, branch)
	if err != nil {
		return nil, err
	}
	if fromOrigin {
		log.Printf("stage: %s: guest pushes detected — snapshotting origin/%s (%s), not the stale worktree HEAD", worktree, branch, tip)
	}

	// Merge-base with the repo's base branch (the shallow boundary).
	base, err := resolveBaseRefAt(worktree, tip)
	if err != nil {
		return nil, err
	}
	// Commit-chain revs. The negative ref (base^) bounds the pack to the
	// slice above the shallow boundary; when the base IS a root commit the
	// pack degrades to full history and the Stager's byte caps refuse an
	// oversized one loudly (never a silent truncation).
	revs := []string{"rev-list", "--objects", tip, base}
	if parent, perr := gitOut(worktree, "rev-parse", "--verify", "--quiet", base+"^"); perr == nil && parent != "" {
		revs = append(revs, "^"+base+"^")
	}

	// 1. Thin pack (the ONLY bulk artifact — no tar: the tip tree inside the
	// pack is the content; the guest's reset --hard materializes /work from
	// it). Full tip tree via explicit ls-tree — rev-list's reachability
	// exclusion would silently drop tree objects shared with the base's
	// ancestry — unioned with the commit chain tip..base + the base commit
	// itself (the shallow root must EXIST so refs resolve; its parent stays
	// absent and .git/shallow names the boundary).
	objs, err := gitOut(worktree, revs...)
	if err != nil {
		return nil, fmt.Errorf("stage: commit-chain object list: %w", err)
	}
	treeObjs, err := gitOut(worktree, "ls-tree", "-r", "-t", tip)
	if err != nil {
		return nil, fmt.Errorf("stage: tip tree object list: %w", err)
	}
	var ids strings.Builder
	seen := map[string]bool{}
	add := func(block string) {
		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			sha := strings.Fields(line)[0]
			if seen[sha] {
				continue
			}
			seen[sha] = true
			ids.WriteString(sha + "\n")
		}
	}
	// ls-tree lines are "<mode> <type> <sha>\t<path>" — the sha is the third
	// field, not the first.
	addTreeObjs := func(block string) {
		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			sha := fields[2]
			if seen[sha] {
				continue
			}
			seen[sha] = true
			ids.WriteString(sha + "\n")
		}
	}
	add(objs)
	addTreeObjs(treeObjs)
	packBuf, err := packObjects(worktree, ids.String())
	if err != nil {
		return nil, err
	}

	// 3. Bootstrap meta (flat KEY=VALUE; the guest rc.sandbox `.`-sources
	// it). Identity resolves the SAME config a host pane would use, so
	// guest commits attribute like host ones; defaults keep the repo's
	// commit identity contract when the checkout carries none.
	name, err := gitOut(worktree, "config", "user.name")
	if err != nil || strings.TrimSpace(name) == "" {
		name = "maquinista-guest"
	}
	email, err := gitOut(worktree, "config", "user.email")
	if err != nil || strings.TrimSpace(email) == "" {
		email = "maquinista-guest@maquinista.invalid"
	}
	meta := "# maquinista guest write-back stage meta (MAQ-304) — sourced by rc.sandbox\n" +
		"stage_branch=" + shellQuote(branch) + "\n" +
		"stage_head=" + shellQuote(tip) + "\n" +
		"stage_base=" + shellQuote(base) + "\n" +
		"stage_remote=" + shellQuote(remoteURL) + "\n" +
		"stage_ident_name=" + shellQuote(name) + "\n" +
		"stage_ident_email=" + shellQuote(email) + "\n"

	return map[string][]byte{
		StagePackName: packBuf,
		StageMetaName: []byte(meta),
	}, nil
}

// packObjects feeds object ids (one per line) to git pack-objects --stdout.
// NO --revs: in revision mode every stdin line is a positive REV and the
// command traverses everything reachable from each — a 37 MB tip-tree pack
// became a 402 MB full-history pack on the box (live-found, MAQ-304 proof;
// invisible at fixture scale). Object-names mode packs EXACTLY the listed
// ids: the enumeration above already did the reachability reasoning.
func packObjects(worktree, ids string) ([]byte, error) {
	cmd := exec.Command("git", "-C", worktree, "pack-objects", "--stdout")
	cmd.Stdin = strings.NewReader(ids)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("stage: pack-objects: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// resolveBaseRefAt is resolveBaseRef against an arbitrary tip (the RW stage
// may snapshot origin/<branch>, not HEAD).
func resolveBaseRefAt(worktree, tip string) (string, error) {
	for _, ref := range baseRefCandidates {
		if _, err := gitOut(worktree, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
			continue
		}
		base, err := gitOut(worktree, "merge-base", tip, ref)
		if err != nil {
			return "", fmt.Errorf("stage: merge-base %s %s: %w", tip, ref, err)
		}
		return base, nil
	}
	return "", fmt.Errorf("stage: no base ref found (tried %s) — a guest without a base cannot rebase or diff", strings.Join(baseRefCandidates, ", "))
}

// shellQuote renders a value safe to `.`-source from a POSIX sh script.
func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "'\\''") + "'"
}

// StageWorktreeInto stages the task worktree for a guest-capable role.
// Called by SpawnFresh's firecracker branch and by reconcile respawnAgent
// (crashed VM = respawn = fresh stage). Every failure here is LOUD: a
// guest-capable role without its worktree would boot into an empty /work
// and fabricate output — exactly the failure ADR-0021's unblock 4 exists
// to prevent. There is no tmux fallback on this path. remoteURL is the
// armed git.relay remote for write-back roles (empty for RO roles).
func StageWorktreeInto(stager sandbox.Stager, agentID, worktree, role, remoteURL string) error {
	return StageWorktreeIntoWithManifest(stager, agentID, worktree, role, remoteURL, nil)
}

// StageWorktreeIntoWithManifest is StageWorktreeInto plus the generated guest
// environment manifest (MAQ-493). The manifest is a flat /stage file like the
// worktree artifacts; rc.sandbox installs it as .pi/APPEND_SYSTEM.md inside
// /work. A nil/empty manifest preserves the pre-MAQ-493 stage exactly.
func StageWorktreeIntoWithManifest(stager sandbox.Stager, agentID, worktree, role, remoteURL string, manifest []byte) error {
	files, err := BuildStageBundle(worktree, role, remoteURL)
	if err != nil {
		return fmt.Errorf("agentspawn: stage artifacts for %s (worktree %s): %w", agentID, worktree, err)
	}
	if len(manifest) > 0 {
		files[envmanifest.StageFileName] = manifest
	}
	if err := stager.StageIn(agentID, files); err != nil {
		return fmt.Errorf("agentspawn: stage-in for %s: %w", agentID, err)
	}
	log.Printf("agentspawn: staged task worktree %s into %s (role %s: %s)",
		worktree, agentID, role, stageSummary(files))
	return nil
}

// stageSummary renders the artifact map for the audit log line.
func stageSummary(files map[string][]byte) string {
	parts := make([]string, 0, len(files))
	for name, data := range files {
		parts = append(parts, fmt.Sprintf("%s %d B", name, len(data)))
	}
	// Deterministic order keeps the log greppable.
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}
