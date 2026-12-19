package pipeline

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func visualBody(t *testing.T, m VisualManifest) string {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return "## What?\n\nChange.\n\n## Why?\n\nImplements [MAQ-376].\n\n## Evidence\n\n" +
		"<!-- visual-manifest:" + base64.RawURLEncoding.EncodeToString(raw) + " -->\n"
}

func baseVisualManifest() VisualManifest {
	m := VisualManifest{
		Schema:         visualManifestSchema,
		SHA:            "abc123",
		UITree:         "tree123",
		ThresholdRatio: visualThresholdRatio,
	}
	for _, project := range visualExpectedProjects {
		for _, route := range visualExpectedRoutes {
			m.Routes = append(m.Routes, VisualManifestRoute{
				Project: project,
				Route:   route,
				Status:  "pass",
			})
		}
	}
	return m
}

func TestParseVisualManifest_RoundTrip(t *testing.T) {
	body := visualBody(t, baseVisualManifest())
	m, found, err := ParseVisualManifest(body)
	if err != nil || !found {
		t.Fatalf("ParseVisualManifest = %+v, %v, %v", m, found, err)
	}
	if m.Schema != visualManifestSchema || len(m.Routes) != 2*len(visualExpectedRoutes) || m.Routes[0].Route != "/" {
		t.Fatalf("manifest = %+v", m)
	}
	if err := CheckVisualManifest(m); err != nil {
		t.Fatalf("passing manifest rejected: %v", err)
	}
}

func TestParseVisualManifest_MissingMalformedAndAmbiguous(t *testing.T) {
	if _, found, err := ParseVisualManifest("## What?\n\nNo evidence"); err != nil || found {
		t.Fatalf("missing marker = found %v err %v", found, err)
	}

	outside := "## What?\n\n<!-- visual-manifest:not-base64!! -->\n\n## Evidence\n\nnone\n"
	if _, found, err := ParseVisualManifest(outside); !found || err == nil ||
		!strings.Contains(err.Error(), "## Evidence") {
		t.Fatalf("marker outside Evidence = found %v err %v", found, err)
	}

	malformed := "## Evidence\n\n<!-- visual-manifest:not-base64!! -->\n"
	if _, found, err := ParseVisualManifest(malformed); !found || err == nil {
		t.Fatalf("malformed marker must be an error, found=%v err=%v", found, err)
	}

	raw, err := json.Marshal(baseVisualManifest())
	if err != nil {
		t.Fatal(err)
	}
	marker := "<!-- visual-manifest:" + base64.RawURLEncoding.EncodeToString(raw) + " -->"
	ambiguous := "## Evidence\n\n" + marker + "\n\n" + marker + "\n"
	if _, found, err := ParseVisualManifest(ambiguous); !found || err == nil ||
		!strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("multiple markers = found %v err %v", found, err)
	}
}

func TestCheckVisualManifest_BlocksChangedAndNew(t *testing.T) {
	for _, status := range []string{"changed", "new"} {
		m := baseVisualManifest()
		m.Routes[0].Status = status
		m.Routes[0].Ratio = 0.02
		m.Routes[0].Pixels = 42
		m.Routes[0].Diff = "maquinista-ui/tests/e2e/.artifacts/abc/diff/chromium-desktop/root.png"
		err := CheckVisualManifest(&m)
		if err == nil {
			t.Fatalf("%s route was accepted", status)
		}
		for _, want := range []string{"chromium-desktop", "/", "42 px", "2.00%", ".artifacts"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s error %q missing %q", status, err, want)
			}
		}
	}
}

func TestCheckVisualManifest_ChangedBelowThresholdPasses(t *testing.T) {
	m := baseVisualManifest()
	m.Routes[0].Status = "changed"
	m.Routes[0].Ratio = visualThresholdRatio
	if err := CheckVisualManifest(&m); err != nil {
		t.Fatalf("sub-threshold jitter rejected: %v", err)
	}
}

func TestCheckVisualManifest_PassAboveThresholdStillBlocks(t *testing.T) {
	m := baseVisualManifest()
	m.Routes[0].Ratio = 0.002 // a bad manifest must not be able to lie about status
	if err := CheckVisualManifest(&m); err == nil {
		t.Fatal("pass status above threshold was accepted")
	}
}

func TestCheckVisualManifest_RejectsCorruptRatios(t *testing.T) {
	cases := []struct {
		name   string
		ratio  float64
		pixels int
	}{
		{"negative ratio", -0.01, 10},
		{"ratio above 100%", 1.01, 10},
		{"not-a-number ratio", math.NaN(), 10},
		{"infinite ratio", math.Inf(1), 10},
		{"negative pixel count", 0, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := baseVisualManifest()
			m.Routes[0].Ratio = tc.ratio
			m.Routes[0].Pixels = tc.pixels
			if err := CheckVisualManifest(&m); err == nil {
				t.Fatalf("corrupt ratio %v / pixels %d was accepted", tc.ratio, tc.pixels)
			}
		})
	}
}

func TestCheckVisualManifest_RejectsRaisedThreshold(t *testing.T) {
	m := baseVisualManifest()
	m.ThresholdRatio = 0.5 // a manifest must not widen its own budget
	m.Routes[0].Ratio = 0.2
	if err := CheckVisualManifest(&m); err == nil {
		t.Fatal("manifest-raised threshold was accepted")
	}
	m = baseVisualManifest()
	m.Routes[0].Project = "" // every row must name the viewport it proves
	if err := CheckVisualManifest(&m); err == nil {
		t.Fatal("row without a project was accepted")
	}
}

func TestCheckVisualManifest_RequiresRowsSchemaAndTree(t *testing.T) {
	if err := CheckVisualManifest(nil); err == nil {
		t.Fatal("nil manifest accepted")
	}
	m := baseVisualManifest()
	m.Routes = nil
	if err := CheckVisualManifest(&m); err == nil {
		t.Fatal("empty manifest accepted")
	}
	m = baseVisualManifest()
	m.Schema = "other"
	if err := CheckVisualManifest(&m); err == nil {
		t.Fatal("wrong schema accepted")
	}
	m = baseVisualManifest()
	m.UITree = ""
	if err := CheckVisualManifest(&m); err == nil {
		t.Fatal("manifest without a UI tree accepted")
	}
}

func TestCheckVisualManifest_RequiresFullRouteProjectMatrix(t *testing.T) {
	m := baseVisualManifest()
	m.Routes = m.Routes[:len(m.Routes)-1]
	if err := CheckVisualManifest(&m); err == nil {
		t.Fatal("incomplete matrix was accepted")
	}

	// A full row count with one duplicate still leaves a route uncovered.
	m = baseVisualManifest()
	m.Routes[len(m.Routes)-1] = m.Routes[0]
	if err := CheckVisualManifest(&m); err == nil ||
		!strings.Contains(err.Error(), "repeats") {
		t.Fatalf("duplicate route = %v", err)
	}

	m = baseVisualManifest()
	m.Routes[0].Project = "firefox"
	if err := CheckVisualManifest(&m); err == nil ||
		!strings.Contains(err.Error(), "unexpected project") {
		t.Fatalf("unexpected project = %v", err)
	}
}

func TestVisualEvidenceTouchesUI(t *testing.T) {
	if !VisualEvidenceTouchesUI([]string{"internal/relay/x.go", "maquinista-ui/src/app/page.tsx"}) {
		t.Fatal("UI change not detected")
	}
	if VisualEvidenceTouchesUI([]string{"internal/relay/x.go", "README.md"}) {
		t.Fatal("non-UI change detected as UI")
	}
}

func TestVisualEvidenceGate_UsesPRBody(t *testing.T) {
	m := baseVisualManifest()
	gh := &hygieneGh{fakeGh: &fakeGh{}, snap: PRSnapshot{Body: visualBody(t, m)}}
	ok, step, _, out, err := visualEvidenceGate(context.Background(), gh, 376, m.UITree)
	if !ok || err != nil {
		t.Fatalf("gate = ok %v step %q out %q err %v", ok, step, out, err)
	}

	gh.snap.Body = "## What?\n\nNo evidence.\n\n## Why?\n\n[MAQ-376]\n"
	ok, step, _, out, err = visualEvidenceGate(context.Background(), gh, 376, m.UITree)
	if ok || err != nil || step != visualGateStep || !strings.Contains(out, "visual-manifest") {
		t.Fatalf("missing evidence = ok %v step %q out %q err %v", ok, step, out, err)
	}

	m.Routes[0].Status = "changed"
	m.Routes[0].Ratio = 0.1
	gh.snap.Body = visualBody(t, m)
	ok, step, _, out, err = visualEvidenceGate(context.Background(), gh, 376, m.UITree)
	if ok || err != nil || step != visualGateStep || !strings.Contains(out, "/") {
		t.Fatalf("changed route = ok %v step %q out %q err %v", ok, step, out, err)
	}

	// The same manifest captured from a different UI tree is stale evidence,
	// even when every row says pass.
	m = baseVisualManifest()
	gh.snap.Body = visualBody(t, m)
	ok, step, _, out, err = visualEvidenceGate(context.Background(), gh, 376, "different-tree")
	if ok || err != nil || step != visualGateStep || !strings.Contains(out, "ui_tree") {
		t.Fatalf("stale tree = ok %v step %q out %q err %v", ok, step, out, err)
	}
}
