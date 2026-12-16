package pipeline

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
	return VisualManifest{
		Schema:         visualManifestSchema,
		SHA:            "abc123",
		ThresholdRatio: visualThresholdRatio,
		Routes: []VisualManifestRoute{{
			Project: "chromium-desktop",
			Route:   "/agents",
			Status:  "pass",
			Ratio:   0,
		}},
	}
}

func TestParseVisualManifest_RoundTrip(t *testing.T) {
	body := visualBody(t, baseVisualManifest())
	m, found, err := ParseVisualManifest(body)
	if err != nil || !found {
		t.Fatalf("ParseVisualManifest = %+v, %v, %v", m, found, err)
	}
	if m.Schema != visualManifestSchema || len(m.Routes) != 1 || m.Routes[0].Route != "/agents" {
		t.Fatalf("manifest = %+v", m)
	}
	if err := CheckVisualManifest(m); err != nil {
		t.Fatalf("passing manifest rejected: %v", err)
	}
}

func TestParseVisualManifest_MissingAndMalformed(t *testing.T) {
	if _, found, err := ParseVisualManifest("## What?\n\nNo evidence"); err != nil || found {
		t.Fatalf("missing marker = found %v err %v", found, err)
	}
	if _, found, err := ParseVisualManifest("<!-- visual-manifest:not-base64!! -->"); !found || err == nil {
		t.Fatalf("malformed marker must be an error, found=%v err=%v", found, err)
	}
}

func TestCheckVisualManifest_BlocksChangedAndNew(t *testing.T) {
	for _, status := range []string{"changed", "new"} {
		m := baseVisualManifest()
		m.Routes[0].Status = status
		m.Routes[0].Ratio = 0.02
		m.Routes[0].Pixels = 42
		m.Routes[0].Diff = "maquinista-ui/tests/e2e/.artifacts/abc/diff/chromium-desktop/agents.png"
		err := CheckVisualManifest(&m)
		if err == nil {
			t.Fatalf("%s route was accepted", status)
		}
		for _, want := range []string{"chromium-desktop", "/agents", "42 px", "2.00%", ".artifacts"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s error %q missing %q", status, err, want)
			}
		}
	}
}

func TestCheckVisualManifest_PassAboveThresholdStillBlocks(t *testing.T) {
	m := baseVisualManifest()
	m.Routes[0].Ratio = 0.002 // a bad manifest must not be able to lie about status
	if err := CheckVisualManifest(&m); err == nil {
		t.Fatal("pass status above threshold was accepted")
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

func TestCheckVisualManifest_RequiresRowsAndSchema(t *testing.T) {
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
	ok, step, _, out, err := visualEvidenceGate(context.Background(), gh, 376)
	if !ok || err != nil {
		t.Fatalf("gate = ok %v step %q out %q err %v", ok, step, out, err)
	}

	gh.snap.Body = "## What?\n\nNo evidence.\n\n## Why?\n\n[MAQ-376]\n"
	ok, step, _, out, err = visualEvidenceGate(context.Background(), gh, 376)
	if ok || err != nil || step != visualGateStep || !strings.Contains(out, "visual-manifest") {
		t.Fatalf("missing evidence = ok %v step %q out %q err %v", ok, step, out, err)
	}

	m.Routes[0].Status = "changed"
	m.Routes[0].Ratio = 0.1
	gh.snap.Body = visualBody(t, m)
	ok, step, _, out, err = visualEvidenceGate(context.Background(), gh, 376)
	if ok || err != nil || step != visualGateStep || !strings.Contains(out, "/agents") {
		t.Fatalf("changed route = ok %v step %q out %q err %v", ok, step, out, err)
	}
}
