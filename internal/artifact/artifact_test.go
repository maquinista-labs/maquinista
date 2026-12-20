package artifact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSlugifyAndValidate(t *testing.T) {
	cases := map[string]string{
		"Twin Lab — launch plan": "twin-lab-launch-plan",
		"  hello___world  ":      "hello-world",
		"MAQ-382":                 "maq-382",
		"!!!":                     "artifact",
	}
	for in, want := range cases {
		if got := Slugify(in); got != want {
			t.Errorf("Slugify(%q) = %q; want %q", in, got, want)
		}
	}
	if err := ValidateSlug("twin-lab"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "Upper", "-lead", "trail-", "a--b", "with space", "../x"} {
		if err := ValidateSlug(bad); err == nil {
			t.Errorf("ValidateSlug(%q) accepted", bad)
		}
	}
}

func TestStubIsWrittenForBothHostingStates(t *testing.T) {
	if got := URLStub("", "deck--atlas"); got != "/hosted/deck--atlas" {
		t.Errorf("local stub = %q", got)
	}
	if got := URLStub("https://apps.example.com/", "deck--atlas"); got != "https://apps.example.com/deck--atlas" {
		t.Errorf("public stub = %q", got)
	}
	if got := HostedSlug("atlas", "deck"); got != "deck--atlas" {
		t.Errorf("hosted slug = %q", got)
	}
	if got := HostedSlug("artifact", "deck"); got != "deck--artifact" {
		t.Errorf("literal artifact agent hosted slug = %q", got)
	}
	if got := HostedSlug("t-123:thread", "deck"); got != "deck--t-123-thread" {
		t.Errorf("sanitized hosted slug = %q", got)
	}
}

func TestWriteMirrorWritesBundleAndURLStub(t *testing.T) {
	dir := t.TempDir()
	html := `<!doctype html><html><body><h1>twin lab</h1></body></html>`
	stub := "/hosted/twin-lab--atlas"
	if err := writeMirror(dir, "twin-lab--atlas", html, stub); err != nil {
		t.Fatalf("writeMirror: %v", err)
	}

	gotHTML, err := os.ReadFile(filepath.Join(dir, "twin-lab--atlas.html"))
	if err != nil {
		t.Fatalf("read mirrored bundle: %v", err)
	}
	if string(gotHTML) != html {
		t.Errorf("mirrored bundle = %q; want %q", gotHTML, html)
	}

	gotStub, err := os.ReadFile(filepath.Join(dir, "twin-lab--atlas.url"))
	if err != nil {
		t.Fatalf("read mirrored URL stub: %v", err)
	}
	if string(gotStub) != stub+"\n" {
		t.Errorf("mirrored URL stub = %q; want %q", gotStub, stub+"\n")
	}
}

func TestSandboxCSPBlocksHostOrigin(t *testing.T) {
	csp := SandboxCSP()
	for _, want := range []string{
		"sandbox allow-scripts",
		"default-src 'none'",
		"connect-src 'none'",
		"frame-src 'none'",
		"base-uri 'none'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %s", want, csp)
		}
	}
	if strings.Contains(csp, "unsafe-eval") {
		t.Error("CSP permits unsafe-eval")
	}
}
