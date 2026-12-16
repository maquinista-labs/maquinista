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
	visualManifestMarkerRe = regexp.MustCompile(`<!--\s*visual-manifest:([A-Za-z0-9_-]+)\s*-->`)
	visualUIChangePrefix   = "maquinista-ui/"
)

// VisualManifestRoute is one route/viewport row in the manifest.
type VisualManifestRoute struct {
	Project string  `json:"project"`
	Route   string  `json:"route"`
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
	ThresholdRatio float64               `json:"threshold_ratio"`
	Routes         []VisualManifestRoute `json:"routes"`
	Videos         []VisualManifestVideo `json:"videos"`
}

// ParseVisualManifest extracts the embedded manifest from a PR body. found is
// false when the body carries no marker (the caller decides whether that is a
// missing-evidence failure). A malformed marker is an error, not a silent
// pass — corrupt evidence must never become an approve.
func ParseVisualManifest(body string) (manifest *VisualManifest, found bool, err error) {
	m := visualManifestMarkerRe.FindStringSubmatch(body)
	if m == nil {
		return nil, false, nil
	}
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
	if len(manifest.Routes) == 0 {
		return fmt.Errorf("visual manifest carries no route rows")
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
	threshold := visualThresholdRatio
	for _, r := range manifest.Routes {
		if strings.TrimSpace(r.Project) == "" || strings.TrimSpace(r.Route) == "" {
			return fmt.Errorf("visual manifest route row has no project/route: %+v", r)
		}
		status := strings.ToLower(strings.TrimSpace(r.Status))
		if status != "pass" && status != "changed" && status != "new" {
			return fmt.Errorf("route %s | %s has unknown status %q", r.Project, r.Route, r.Status)
		}
		if status != "pass" || r.Ratio > threshold {
			return fmt.Errorf(
				"%s | %s | %d px changed | %.2f%% > %.2f%% | diff: %s",
				r.Project, r.Route, r.Pixels, r.Ratio*100, threshold*100, r.Diff,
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
func visualEvidenceGate(ctx context.Context, g GhRunner, pr int) (ok bool, step, cmd, output string, err error) {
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
	return true, "", "", "", nil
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
