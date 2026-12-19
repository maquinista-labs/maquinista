package pipeline

// MAQ-376: visual evidence is a merge-gate input, not a reviewer courtesy.
//
// The UI slice's e2e suite captures every dashboard route in two viewports
// and publishes a per-run manifest as a base64 marker in the PR body's
// `## Evidence` section (maquinista-ui/scripts/visual-report.mjs). A PR that
// touches maquinista-ui/** must carry that marker; a changed/new route above
// the 0.10% pixel threshold blocks the merge leg exactly like a red test leg.
//
// Parsing is intentionally narrow: one HTML marker carrying the JSON manifest
// already rendered in the PR body. No zip downloads, no out-of-band state.
// GitHub remains optional at the GhRunner seam: a runner without PRView (test
// stubs, local mode) skips the check rather than inventing a verdict.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	gitrepo "github.com/maquinista-labs/maquinista/internal/git"
)

const (
	visualManifestSchema = "maquinista.visual/v1"
	visualGateStep       = "visual"
	// visualThresholdRatio is the documented pixel budget: 0.10% of pixels.
	visualThresholdRatio = 0.001
)

var (
	visualManifestMarkerRe  = regexp.MustCompile(`<!--\s*visual-manifest:(\S*)\s*-->`)
	visualEvidenceHeadingRe = regexp.MustCompile(`(?m)^##[ \t]+Evidence[ \t]*$`)
	visualAnyHeadingRe      = regexp.MustCompile(`(?m)^##[ \t]+`)
	visualUIChangePrefix    = "maquinista-ui/"

	// Evidence files are committed by the report after capture. Excluding them
	// from the tree binding keeps a published manifest bound to the UI source
	// it actually proves instead of invalidating itself on every publish.
	visualEvidenceTreeExcludes = []string{
		"maquinista-ui/tests/e2e/.artifacts",
		"maquinista-ui/tests/e2e/__screenshots__",
	}
)

// The evidence contract is a fixed matrix, not merely "some rows": every
// dashboard route in every configured Playwright project. These are the same
// ten labels as VISUAL_ROUTES in maquinista-ui/tests/e2e/support/visual.ts.
var (
	visualExpectedProjects = []string{"chromium-desktop", "mobile-safari"}
	visualExpectedRoutes   = []string{
		"/", "/jobs", "/operator", "/agents", "/agents/[id]",
		"/channels", "/channels/[slug]", "/dms/[id]", "/inbox", "/auth",
	}
)

// VisualManifestRoute is one route/viewport row in the manifest.
type VisualManifestRoute struct {
	Project  string  `json:"project"`
	Route    string  `json:"route"`
	Path     string  `json:"path"`
	SHA      string  `json:"sha"`
	Ratio    float64 `json:"ratio"`
	Pixels   int     `json:"pixels"`
	Status   string  `json:"status"`
	Baseline string  `json:"baseline"`
	Shot     string  `json:"screenshot"`
	Diff     string  `json:"diff"`
}

// VisualManifestVideo is one recorded flow.
type VisualManifestVideo struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	SHA     string `json:"sha"`
}

// VisualManifest is the on-disk / in-body evidence manifest.
type VisualManifest struct {
	Schema         string                `json:"schema"`
	SHA            string                `json:"sha"`
	UITree         string                `json:"ui_tree"`
	ThresholdRatio float64               `json:"threshold_ratio"`
	Routes         []VisualManifestRoute `json:"routes"`
	Videos         []VisualManifestVideo `json:"videos"`
}

// ParseVisualManifest extracts the embedded manifest from a PR body. found is
// false when the body carries no marker (the caller decides whether that is a
// missing-evidence failure). A malformed marker is an error, not a silent
// pass — corrupt evidence must never become an approve.
func ParseVisualManifest(body string) (manifest *VisualManifest, found bool, err error) {
	locs := visualManifestMarkerRe.FindAllStringIndex(body, -1)
	if len(locs) == 0 {
		return nil, false, nil
	}
	if len(locs) > 1 {
		return nil, true, fmt.Errorf("visual manifest: %d markers in PR body, want exactly one", len(locs))
	}
	sectionStart, sectionEnd, ok := visualEvidenceSection(body)
	if !ok || locs[0][0] < sectionStart || locs[0][1] > sectionEnd {
		return nil, true, fmt.Errorf("visual manifest marker must appear inside the `## Evidence` section")
	}
	m := visualManifestMarkerRe.FindStringSubmatch(body[locs[0][0]:locs[0][1]])
	raw, err := base64.RawURLEncoding.DecodeString(m[1])
	if err != nil {
		return nil, true, fmt.Errorf("visual manifest: base64: %w", err)
	}
	var parsed VisualManifest
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, true, fmt.Errorf("visual manifest: json: %w", err)
	}
	return &parsed, true, nil
}

// visualEvidenceSection returns the byte range of the `## Evidence` section
// body: after its heading and before the next level-2 heading.
func visualEvidenceSection(body string) (start, end int, ok bool) {
	head := visualEvidenceHeadingRe.FindStringIndex(body)
	if head == nil {
		return 0, 0, false
	}
	start = head[1]
	rest := body[start:]
	if next := visualAnyHeadingRe.FindStringIndex(rest); next != nil {
		end = start + next[0]
	} else {
		end = len(body)
	}
	return start, end, true
}

// VisualEvidenceTouchesUI reports whether the branch changed the UI slice.
func VisualEvidenceTouchesUI(files []string) bool {
	for _, f := range files {
		if strings.HasPrefix(f, visualUIChangePrefix) {
			return true
		}
	}
	return false
}

// CheckVisualManifest enforces the evidence contract. A changed or new route
// above threshold blocks: the fix is either a real UI fix (fresh pass) or an
// explicit baseline refresh committed in the same PR (also a fresh pass).
func CheckVisualManifest(manifest *VisualManifest) error {
	if manifest == nil {
		return fmt.Errorf("no visual manifest in the PR body — run `make e2e-visual-report` after `make e2e-visual`")
	}
	if manifest.Schema != visualManifestSchema {
		return fmt.Errorf("visual manifest schema %q, want %q", manifest.Schema, visualManifestSchema)
	}
	if strings.TrimSpace(manifest.SHA) == "" {
		return fmt.Errorf("visual manifest carries no source SHA")
	}
	if strings.TrimSpace(manifest.UITree) == "" {
		return fmt.Errorf("visual manifest carries no maquinista-ui tree hash")
	}
	expectedRows := len(visualExpectedProjects) * len(visualExpectedRoutes)
	if len(manifest.Routes) != expectedRows {
		return fmt.Errorf(
			"visual manifest has %d route rows, want the full %d × %d = %d matrix",
			len(manifest.Routes), len(visualExpectedRoutes), len(visualExpectedProjects), expectedRows,
		)
	}
	// The threshold is the repo's fixed pixel budget, never a value the
	// manifest can raise for itself. A manifest that wants a different budget
	// must change this constant in reviewable code; otherwise a single bad
	// `threshold_ratio` field could turn any regression into a pass.
	if manifest.ThresholdRatio > 0 && manifest.ThresholdRatio != visualThresholdRatio {
		return fmt.Errorf(
			"visual manifest threshold %.4f, want %.4f",
			manifest.ThresholdRatio, visualThresholdRatio,
		)
	}
	projects := make(map[string]bool, len(visualExpectedProjects))
	for _, p := range visualExpectedProjects {
		projects[p] = true
	}
	routes := make(map[string]bool, len(visualExpectedRoutes))
	for _, r := range visualExpectedRoutes {
		routes[r] = true
	}
	threshold := visualThresholdRatio
	seen := make(map[string]bool, expectedRows)
	for _, r := range manifest.Routes {
		project := strings.TrimSpace(r.Project)
		route := strings.TrimSpace(r.Route)
		if project == "" || route == "" {
			return fmt.Errorf("visual manifest route row has no project/route: %+v", r)
		}
		if !projects[project] {
			return fmt.Errorf("visual manifest has unexpected project %q", project)
		}
		if !routes[route] {
			return fmt.Errorf("visual manifest has unexpected route %q", route)
		}
		key := project + "|" + route
		if seen[key] {
			return fmt.Errorf("visual manifest repeats route %s | %s", project, route)
		}
		seen[key] = true
		status := strings.ToLower(strings.TrimSpace(r.Status))
		if status != "pass" && status != "changed" && status != "new" {
			return fmt.Errorf("route %s | %s has unknown status %q", project, route, r.Status)
		}
		// The pixel budget is the single rule: a row above 0.10% blocks,
		// whatever status label the manifest chose for itself. `new` rows
		// carry ratio 1, so a missing baseline also blocks. A changed/new
		// row at or below the threshold is accepted anti-aliasing jitter.
		// Corrupt evidence must not pass, so a negative, non-finite or
		// over-100% ratio is rejected before the budget comparison.
		if math.IsNaN(r.Ratio) || math.IsInf(r.Ratio, 0) || r.Ratio < 0 || r.Ratio > 1 {
			return fmt.Errorf(
				"%s | %s has an invalid pixel ratio %v (want a finite value in [0,1])",
				project, route, r.Ratio,
			)
		}
		if r.Pixels < 0 {
			return fmt.Errorf("%s | %s has negative changed-pixel count %d", project, route, r.Pixels)
		}
		if r.Ratio > threshold {
			return fmt.Errorf(
				"%s | %s | %s | %d px changed | %.2f%% > %.2f%% | diff: %s",
				project, route, status, r.Pixels, r.Ratio*100, threshold*100, r.Diff,
			)
		}
	}
	return nil
}

// prViewer is the optional PR-read seam (production gh.Runner implements it;
// the shared test fake does not, so old merge tests keep their behavior).
type prViewer interface {
	PRView(ctx context.Context, pr int) (PRSnapshot, error)
}

// visualEvidenceGate reads the PR body and validates the embedded manifest.
// ok=false carries the exact route/project/diff payload in output. err is
// infrastructure trouble (gh read failure), never a branch verdict.
func visualEvidenceGate(ctx context.Context, g GhRunner, pr int, gatedTree string) (ok bool, step, cmd, output string, err error) {
	if g == nil {
		return true, "", "", "", nil
	}
	viewer, supportsView := g.(prViewer)
	if !supportsView {
		// Local/test runners may not expose PRView; GitHub is optional on
		// this seam (same posture as MAQ-16 comment reads).
		return true, "", "", "", nil
	}
	snap, err := viewer.PRView(ctx, pr)
	if err != nil {
		return false, visualGateStep, "gh pr view --json body", "", fmt.Errorf("visual evidence: %w", err)
	}
	manifest, found, err := ParseVisualManifest(snap.Body)
	if err != nil {
		return false, visualGateStep, "visual-manifest.json", err.Error(), nil
	}
	if !found {
		return false, visualGateStep, "visual-manifest.json",
			"PR body has no `## Evidence` visual-manifest marker; run `make e2e-visual` then `make e2e-visual-report`", nil
	}
	if err := CheckVisualManifest(manifest); err != nil {
		return false, visualGateStep, "visual-manifest.json", err.Error(), nil
	}
	if manifest.UITree != gatedTree {
		return false, visualGateStep, "visual-manifest.json", fmt.Sprintf(
			"visual manifest ui_tree %s does not match the gated maquinista-ui source tree %s — rerun `make e2e-visual` after the final UI commit",
			manifest.UITree, gatedTree,
		), nil
	}
	return true, "", "", "", nil
}

// visualUITree resolves the retained source tree for maquinista-ui at ref.
// Evidence paths are excluded so the report can publish screenshots, diffs,
// videos and baseline refreshes without moving the tree the manifest proved.
// Binding to a tree (rather than the commit SHA) survives a rebase while still
// rejecting screenshots captured before the final UI change.
func visualUITree(worktree, ref string) (string, error) {
	tree, err := gitrepo.TreeHashExcluding(worktree, ref, "maquinista-ui", visualEvidenceTreeExcludes)
	if err != nil {
		return "", fmt.Errorf("visual gate: resolve maquinista-ui source tree at %s: %w", ref, err)
	}
	return tree, nil
}

// branchTouchesVisualUI diffs the branch's own commits against the base. A
// git read failure is returned to the caller (infrastructure, not a verdict).
func branchTouchesVisualUI(worktree, ref, baseRef string) (bool, error) {
	mb, err := gitrepo.MergeBase(worktree, baseRef, ref)
	if err != nil {
		return false, fmt.Errorf("visual gate: merge-base %s…%s: %w", baseRef, ref, err)
	}
	files, err := gitrepo.DiffNameOnly(worktree, mb, ref)
	if err != nil {
		return false, fmt.Errorf("visual gate: diff %s…%s: %w", mb, ref, err)
	}
	return VisualEvidenceTouchesUI(files), nil
}
