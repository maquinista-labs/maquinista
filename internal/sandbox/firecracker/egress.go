// Host side of the P4-6 egress channel.
//
// The guest has no NIC. Its agent runs a loopback forwarder on 127.0.0.1:3128
// (guestagent/egress.go) that pipes each accepted connection over a
// GUEST-initiated vsock connection — AF_VSOCK CID 2, port protocol.PortEgress.
// Firecracker bridges each of those to the host unix socket
// <uds_path>_<port>, i.e. "<runDir>/vmux.sock_5004" for the muxer UDS this
// provider already uses. We listen there and answer HTTP (internal/egress
// does the allowlisting and the credential injection), so TLS and every
// secret stay on this side of the boundary.
//
// That direction and the socket naming are not assumptions: they were probed
// on barceloneta against FC v1.17 before this code existed — see
// docs/run-logs/2026-12-02-sandbox-p4-egress-probe.md.
package firecracker

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/maquinista-labs/maquinista/internal/egress"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

// EgressFactory returns the proxy bound to one agent's identity (its allowlist
// and audit rows are per agent), or nil when this agent gets no egress. It is
// a factory rather than a *egress.Proxy because the proxy needs the agent id,
// which is only known at spawn time.
//
// Injected on purpose: this package must not import a database driver, so the
// wiring that owns the pgx pool decides who gets egress.
type EgressFactory func(agentID string) *egress.Proxy

// egressUDS derives the host socket Firecracker lands guest-initiated port
// 5004 on: the muxer UDS path plus "_<port>" (proven by the probe run-log,
// not documented behaviour we could rely on blindly).
func egressUDS(uds string) string {
	return fmt.Sprintf("%s_%d", uds, protocol.PortEgress)
}

// egressServer owns the listener and its socket file. The socket file has to
// be removed explicitly on Close: a stale unix socket would make the next boot
// of the same instance fail to bind, which the no-orphan P4 gate would catch
// as a leaked artefact rather than as the stale socket it really is.
type egressServer struct {
	srv  *http.Server
	path string
}

// serveEgress starts the host proxy listener for one VM. ReadHeaderTimeout is
// set because the guest is untrusted: a half-open connection must not be able
// to pin a goroutine forever.
func serveEgress(uds string, proxy *egress.Proxy) (*egressServer, error) {
	path := egressUDS(uds)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("firecracker: egress socket %s: %w", path, err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("firecracker: egress listen %s: %w", path, err)
	}
	srv := &http.Server{
		Handler:           proxy,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		// Serve returns when Close is called; any other error means the
		// listener died under us, which must be visible, never silent.
		if serr := srv.Serve(ln); serr != nil && serr != http.ErrServerClosed {
			log.Printf("firecracker: egress serve %s: %v", path, serr)
		}
	}()
	return &egressServer{srv: srv, path: path}, nil
}

// Close stops the proxy and drops the socket file. Both steps are attempted
// even if the first fails: leaving the file behind breaks the next boot.
func (e *egressServer) Close() error {
	serr := e.srv.Close()
	rerr := os.Remove(e.path)
	if rerr != nil && os.IsNotExist(rerr) {
		rerr = nil
	}
	if serr != nil {
		return serr
	}
	return rerr
}

// egressEnv is the proxy configuration every child in the VM inherits. The
// guest's own env is replaced at spawn, so this is the only way the runner
// (git, curl, an SDK) learns that outbound traffic must go through the host.
//
// NO_PROXY keeps loopback direct — the guest's own services (and a future
// in-VM test upstream) must never be routed through the proxy, which would
// turn a local call into a policy decision.
func egressEnv(base map[string]string) map[string]string {
	out := make(map[string]string, len(base)+6)
	for k, v := range base {
		out[k] = v
	}
	proxyURL := "http://" + protocol.EgressLoopback
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		out[k] = proxyURL
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		out[k] = "127.0.0.1,localhost"
	}
	return out
}
