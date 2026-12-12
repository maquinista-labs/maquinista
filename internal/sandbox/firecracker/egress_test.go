package firecracker

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/egress"
)

// fakeEgressStore is the minimum egress.Store the proxy needs: one allowed
// host and an in-memory audit log.
type fakeEgressStore struct {
	rules []egress.Rule
	audit []egress.AuditEntry
}

func (f *fakeEgressStore) RulesForAgent(_ context.Context, agentID string) ([]egress.Rule, error) {
	out := make([]egress.Rule, 0, len(f.rules))
	for _, r := range f.rules {
		if r.AgentID == agentID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeEgressStore) InsertAudit(_ context.Context, e egress.AuditEntry) error {
	f.audit = append(f.audit, e)
	return nil
}

type noCreds struct{}

func (noCreds) Credential(context.Context, string) (string, error) { return "", nil }

// TestServeEgressUDSNaming pins the socket naming the box probe established:
// Firecracker lands guest-initiated port 5004 on "<muxer uds>_5004". Getting
// this wrong is silent — the guest's forwarder just gets ECONNREFUSED — so the
// name is asserted here, next to the code that depends on it.
func TestServeEgressUDSNaming(t *testing.T) {
	got := egressUDS("/run/maquinista/a1/vmux.sock")
	if want := "/run/maquinista/a1/vmux.sock_5004"; got != want {
		t.Fatalf("egressUDS = %q, want %q", got, want)
	}
}

// TestServeEgressProxyOverUDS: the host listener actually answers proxy
// requests coming over the unix socket, the make-or-break path for git inside
// the VM. Also proves Close drops the socket file and that a second start on
// the same path succeeds (the stale-socket case after a hard kill).
func TestServeEgressProxyOverUDS(t *testing.T) {
	dir := shortTempDir(t)
	uds := filepath.Join(dir, "vmux.sock")

	store := &fakeEgressStore{rules: []egress.Rule{{AgentID: "a1", Host: "allowed.test", Scheme: "http"}}}
	proxy := egress.NewProxy("a1", store, noCreds{}, log.New(io.Discard, "", 0))

	srv, err := serveEgress(uds, proxy)
	if err != nil {
		t.Fatalf("serveEgress: %v", err)
	}

	path := egressUDS(uds)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("socket %s not created: %v", path, err)
	}

	// Upstream the proxy is allowed to reach: a plain host-side server.
	upstream := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "from-upstream")
	})}
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("upstream listen: %v", err)
	}
	go upstream.Serve(upLn)
	defer upstream.Close()
	store.rules[0].Host = strings.Split(upLn.Addr().String(), ":")[0]

	// Proxy is set so the transport speaks proxy-form (absolute-URI request
	// line) — that is what the guest's forwarder produces too. The dial target
	// is overridden to the unix socket the way Firecracker bridges port 5004.
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "egress.invalid"}),
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
	resp, err := client.Get("http://" + upLn.Addr().String() + "/x")
	if err != nil {
		t.Fatalf("proxy request over uds: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "from-upstream" {
		t.Fatalf("got %d %q, want 200 from-upstream", resp.StatusCode, body)
	}
	if len(store.audit) != 1 || !store.audit[0].Allowed {
		t.Fatalf("audit rows = %+v, want one allowed row", store.audit)
	}

	// Close must stop serving AND drop the socket file.
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("socket file still there after Close: %v", err)
	}
	if again, err := serveEgress(uds, proxy); err != nil {
		t.Fatalf("restart after Close: %v", err)
	} else {
		again.Close()
	}
}

// TestEgressEnv: children get the proxy variables and keep everything the
// caller passed; the caller's map is not mutated (the same env map can be
// reused for a second, egress-less spawn).
func TestEgressEnv(t *testing.T) {
	base := map[string]string{"RUNNER_TYPE": "pi", "HOME": "/root"}
	out := egressEnv(base)

	if base["HTTP_PROXY"] != "" {
		t.Fatalf("caller map mutated: %v", base)
	}
	if out["RUNNER_TYPE"] != "pi" || out["HOME"] != "/root" {
		t.Fatalf("profile env lost: %v", out)
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if out[k] != "http://127.0.0.1:3128" {
			t.Fatalf("%s = %q, want the guest loopback proxy", k, out[k])
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if out[k] != "127.0.0.1,localhost" {
			t.Fatalf("%s = %q, want loopback bypass", k, out[k])
		}
	}
}
