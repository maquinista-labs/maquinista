//go:build linux

// gitrelay_proof_test.go — the MAQ-302 box proof: a REAL microVM fetches and
// pushes the task branch through the credentialed git relay with ZERO
// credentials in the guest.
//
// Full production path, every hop real except the token's env value (a
// proof-scoped fake, never a real PAT):
//
//	guest git (clone/push http://git.relay/acme/widget.git)
//	  → guest loopback forwarder 127.0.0.1:3128 (guestagent, baked in rootfs)
//	  → vsock port 5004 → host unix socket (FC muxer bridge)
//	  → egress.Proxy (allowlist row host='git.relay' in the fake store)
//	  → LocalRoutes mount → gitrelay.Relay (rewrites + injects the host token)
//	  → authenticated `git http-backend` upstream (TestUpstream, local)
//
// What the proof asserts:
//   - clone lands in the guest (fetch: upload-pack roundtrip through 5 hops);
//   - a commit made IN THE GUEST pushes to a scratch branch (receive-pack,
//     streaming through the same chain) and the branch is verifiable on the
//     upstream bare repo from the host;
//   - the upstream never saw a bare request (no silent empty-auth);
//   - a clone of a repo OUTSIDE the agent's scope is refused (403) — the
//     relay is scoped, not an open proxy over the host-held PAT.
//
// Gated like the P4 gate (kvm_gate_test.go — shares its TestMain, extended
// for this gate var): a plain `go test ./...` never boots a VM.
//
// Run on the KVM host (driver script does exactly this):
//
//	MAQUINISTA_GITRELAY_PROOF=1 go test -run TestGitRelayVMProof -v ./internal/sandbox/firecracker
//
// Env:
//
//	MAQUINISTA_GITRELAY_PROOF=1        enable the proof (absent ⇒ skip)
//	MAQUINISTA_KVM_GATE_ASSETS=dir     default ~/sandbox-assets
//	MAQUINISTA_GITRELAY_PROOF_RUNDIR=dir  default ~/sandbox-gitrelay-run
package firecracker

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/egress"
	"github.com/maquinista-labs/maquinista/internal/sandbox/gitrelay"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/vsockdial"
)

const (
	proofAgent = "relayproof"
	proofSlug  = "acme/widget"
	proofToken = "gitrelay-proof-token"
)

func TestGitRelayVMProof(t *testing.T) {
	if os.Getenv("MAQUINISTA_GITRELAY_PROOF") == "" {
		t.Skip("MAQ-302 box proof: set MAQUINISTA_GITRELAY_PROOF=1 (boots a real Firecracker microVM; KVM host required)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not on PATH — the proof's upstream and ground truth need it")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	assets := gateEnvOr("MAQUINISTA_KVM_GATE_ASSETS", filepath.Join(home, "sandbox-assets"))
	runBase := gateEnvOr("MAQUINISTA_GITRELAY_PROOF_RUNDIR", filepath.Join(home, "sandbox-gitrelay-run"))

	// ---- host-side leg: scratch origin + authenticated upstream + relay
	reposDir := t.TempDir()
	gitrelay.SetProjectRoot(reposDir)
	seedWorktree := filepath.Join(reposDir, "-seed")
	if out, err := exec.Command("git", "init", "-q", "-b", "main", seedWorktree).CombinedOutput(); err != nil {
		t.Fatalf("seed init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(seedWorktree, "README.md"), []byte("proof seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"git", "-C", dir}, args...)
		if out, err := exec.Command(full[0], full[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	gitOut(seedWorktree, "add", ".")
	gitOut(seedWorktree, "-c", "user.email=proof@maquinista.dev", "-c", "user.name=proof", "commit", "-q", "-m", "seed")
	bare := filepath.Join(reposDir, proofSlug+".git")
	gitOut(seedWorktree, "clone", "-q", "--bare", ".", bare)
	gitOut(bare, "symbolic-ref", "HEAD", "refs/heads/main")

	up := gitrelay.NewTestUpstream(t, reposDir, proofToken)
	relay := gitrelay.MustNew(gitrelay.Config{
		UpstreamBase: up.Base,
		Creds:        proofCreds{header: "Basic eC1hY2Nlc3MtdG9rZW46Z2l0cmVsYXktcHJvb2YtdG9rZW4="}, // x-access-token:<proofToken>; value never logged
		AllowedRepos: map[string]bool{proofSlug: true},
		Logger:       log.New(io.Discard, "", 0),
	})

	// Production-shape egress wiring: rules decide the proxy; the git.relay
	// rule mounts the scoped relay as a LocalRoute (egressFactory's shape,
	// minus the DB).
	store := &fakeEgressStore{rules: []egress.Rule{
		{AgentID: proofAgent, Host: gitrelay.Host, Scheme: "https"},
	}}
	cfg := DefaultConfig(assets, runBase)
	p := NewProvider(cfg, nil)
	p.Egress = func(agentID string) *egress.Proxy {
		rules, err := store.RulesForAgent(context.Background(), agentID)
		if err != nil || len(rules) == 0 {
			return nil
		}
		px := egress.NewProxy(agentID, store, nil, log.New(io.Discard, "", 0))
		px.LocalRoutes = map[string]http.Handler{gitrelay.Host: relay}
		return px
	}

	t.Cleanup(func() {
		gateKillAll()
		if left := gateFCMatching(runBase); left != "" {
			t.Logf("cleanup: FC process still alive under %s: %s", runBase, left)
		}
	})

	if err := p.EnsureSession("proof"); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	env := gateEnv()
	env["RUNNER_TYPE"] = "generic"
	h, err := p.Spawn("proof", proofAgent, "/work", "", env)
	if err != nil {
		t.Fatalf("spawn %s: %v\nserial tail: %s", proofAgent, err, gateSerialTail(filepath.Join(runBase, proofAgent)))
	}
	inst := h.(*Instance)
	gateTrack(inst)
	uds := inst.vmuxUDS()
	gateWaitFor(t, 30*time.Second, "guest exec channel", func() bool {
		conn, derr := vsockdial.DialUDS(uds, protocol.PortExec)
		if derr != nil {
			return false
		}
		conn.Close()
		return true
	})
	t.Logf("PROOF boot: %s up, exec channel answering", proofAgent)

	// Guest git identity: a commit made IN THE GUEST must carry something.
	gitIdentity := "git -c user.email=proof@maquinista.dev -c user.name=proof"
	// Proxy env inline: the exec channel carries the guest agent's env, not
	// the PTY's — a guest implementor's pane would have egressEnv()'s values
	// already; the proof states them explicitly instead.
	proxyEnv := "HTTP_PROXY=http://127.0.0.1:3128 http_proxy=http://127.0.0.1:3128 GIT_TERMINAL_PROMPT=0"

	// (1) FETCH: clone the scoped repo through the chain.
	cloneOut, _ := gateTryExec(uds, proxyEnv+" git clone http://"+gitrelay.Host+"/"+proofSlug+".git /work/widget 2>&1")
	cloneOK := false
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := gateTryFile(uds, "/work/widget/.git/HEAD"); ok {
			cloneOK = true
			break
		}
		cloneOut, _ = gateTryExec(uds, proxyEnv+" git clone http://"+gitrelay.Host+"/"+proofSlug+".git /work/widget 2>&1")
		time.Sleep(500 * time.Millisecond)
	}
	if !cloneOK {
		pane, _ := inst.CapturePane(true)
		t.Fatalf("clone through the relay never landed; exec out: %q; pane: %q", gateTail(string(cloneOut), 400), gateTail(pane, 400))
	}
	t.Logf("PROOF fetch: guest cloned %s through the relay (%d bytes output)", proofSlug, len(cloneOut))

	// (2) PUSH: commit in the guest, push a scratch branch through the chain.
	gateExec(t, uds, "cd /work/widget && echo proof-work > proof.txt && "+gitIdentity+" add . && "+gitIdentity+" commit -q -m 'proof push from guest'")
	pushOut := gateExec(t, uds, "cd /work/widget && "+proxyEnv+" git push http://"+gitrelay.Host+"/"+proofSlug+".git HEAD:refs/heads/scratch-proof 2>&1")
	if !strings.Contains(string(pushOut), "scratch-proof") {
		t.Fatalf("push output lost the branch ref (push failed?): %q", gateTail(string(pushOut), 300))
	}
	// Ground truth on the host: the upstream bare repo carries the branch.
	out, err := exec.Command("git", "--git-dir", bare, "rev-parse", "--verify", "refs/heads/scratch-proof").CombinedOutput()
	if err != nil {
		t.Fatalf("upstream bare repo missing refs/heads/scratch-proof after guest push: %v\n%s\npush out: %q", err, out, gateTail(string(pushOut), 300))
	}
	t.Logf("PROOF push: guest commit landed as refs/heads/scratch-proof on the upstream (%s)", strings.TrimSpace(string(out))[:12])

	// (3) No silent empty-auth: every request the upstream accepted was
	// authenticated.
	reqs, unauth, _, _, _ := up.Stats()
	if unauth != 0 {
		t.Fatalf("%d bare requests reached the upstream — the relay let one through without the token", unauth)
	}
	if reqs == 0 {
		t.Fatal("upstream saw no requests — the proof exercised nothing")
	}
	t.Logf("PROOF no-empty-auth: %d authenticated requests, 0 bare", reqs)

	// (4) Scope: a repo outside the agent's set is refused pre-contact.
	seedOther := filepath.Join(reposDir, "-seed2")
	_ = exec.Command("git", "init", "-q", "-b", "main", seedOther).Run()
	gitOut(seedOther, "add", ".")
	bare2 := filepath.Join(reposDir, "secret/other.git")
	_ = os.MkdirAll(filepath.Dir(bare2), 0o755)
	gitOut(seedOther, "clone", "-q", "--bare", ".", bare2)
	// The refused clone exits non-zero (the exec channel reports that), so
	// the diagnostic is captured by a command that SUCCEEDS: the clone's
	// stderr plus its rc echoed by a trailing echo.
	denyOut, _ := gateTryExec(uds, proxyEnv+" git clone http://"+gitrelay.Host+"/secret/other.git /work/denied 2>&1; echo DENY_RC=$?")
	if _, ok := gateTryFile(uds, "/work/denied/.git/HEAD"); ok {
		t.Fatal("out-of-scope clone SUCCEEDED — the relay leaked beyond the agent's repo scope")
	}
	if !strings.Contains(string(denyOut), "not allowed") {
		t.Fatalf("scope refusal lost its diagnostic: %q", gateTail(string(denyOut), 300))
	}
	if !strings.Contains(string(denyOut), "DENY_RC=128") {
		t.Fatalf("refused clone did not fail git-side (want DENY_RC=128): %q", gateTail(string(denyOut), 300))
	}
	t.Log("PROOF scope: out-of-scope clone refused with the diagnostic")

	if err := inst.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	gateUntrack(inst)
	gateAssertNoFC(t, filepath.Join(runBase, proofAgent), 5*time.Second)
	t.Log("PROOF teardown: VM killed, no orphans — MAQ-302 box proof GREEN")
}

// proofCreds is the CredentialSource for the proof: one fixed, ready-to-use
// header. The value is a proof-scoped token, never a real PAT, and is never
// logged by the relay (CheckCredential logs the ref, not the value).
type proofCreds struct{ header string }

func (c proofCreds) Credential(context.Context, string) (string, error) { return c.header, nil }
