package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/artifact"
)

// TestArtifactPublishViewerAndHosting pins the S-1a contract at the HTTP
// edge: the viewer works with hosting off, the response CSP is the isolation
// proof, the URL stub exists, and the hosted GET only comes alive when the
// explicit switch is enabled.
func TestArtifactPublishViewerAndHosting(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	ctx := context.Background()

	html := `<!doctype html><html><body><h1>twin lab</h1><script>document.body.dataset.ok="1"</script></body></html>`
	dir := t.TempDir()
	a, err := artifact.Publish(ctx, pool, artifact.PublishRequest{
		AgentID:        "atlas",
		Title:          "Twin Lab",
		Slug:           "twin-lab",
		HTML:           html,
		HostingEnabled: false,
		Dir:            dir,
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if a.Contract != artifact.Contract || a.URLStub == "" {
		t.Fatalf("artifact contract = %+v", a)
	}

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})

	resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/agents/atlas/artifacts", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list artifacts = %d (%v)", resp.StatusCode, body)
	}
	rows, _ := body["artifacts"].([]any)
	if len(rows) != 1 {
		t.Fatalf("artifacts = %v; want one", body["artifacts"])
	}

	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/artifacts/"+a.ID, token, nil)
	if resp.StatusCode != http.StatusOK || body["slug"] != "twin-lab" {
		t.Fatalf("metadata = %d (%v)", resp.StatusCode, body)
	}

	viewer := fetchRaw(t, srv.URL+"/api/artifacts/"+a.ID+"/html", token)
	if viewer.status != http.StatusOK {
		t.Fatalf("viewer = %d", viewer.status)
	}
	if viewer.body != html {
		t.Fatalf("viewer body = %q", viewer.body)
	}
	csp := viewer.header.Get("Content-Security-Policy")
	for _, want := range []string{"sandbox allow-scripts", "default-src 'none'", "connect-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("viewer CSP missing %q: %q", want, csp)
		}
	}

	// Hosting disabled by default: the forecast stub is a 404, the viewer
	// above still worked. This is the viewer-first acceptance criterion.
	t.Setenv(artifact.EnvArtifactHosting, "")
	hosted := fetchRaw(t, srv.URL+a.URLStub, "")
	if hosted.status != http.StatusNotFound {
		t.Fatalf("hosted with switch off = %d; want 404", hosted.status)
	}

	// Enabled: the same stub GET serves the same bundle.
	t.Setenv(artifact.EnvArtifactHosting, "1")
	hosted = fetchRaw(t, srv.URL+a.URLStub, "")
	if hosted.status != http.StatusOK || hosted.body != html {
		t.Fatalf("hosted with switch on = %d %q", hosted.status, hosted.body)
	}
	if !strings.Contains(hosted.header.Get("Content-Security-Policy"), "sandbox allow-scripts") {
		t.Fatalf("hosted CSP missing sandbox: %q", hosted.header.Get("Content-Security-Policy"))
	}
}

type rawResponse struct {
	status int
	body   string
	header http.Header
}

func fetchRaw(t *testing.T, url, token string) rawResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return rawResponse{status: resp.StatusCode, body: string(b), header: resp.Header}
}
