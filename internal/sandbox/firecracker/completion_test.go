package firecracker

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

// Socket-level tests for the MAQ-303 completion listener: one envelope
// line in, one ack line out, per-connection isolation, oversized-line and
// sink-panic refusals, socket file lifecycle. The vsock transport itself
// is proven on the box (docs/run-logs/2026-12-09-maq303-vsock-completion-
// proof.md); here the same listener code is driven over a unix socket.

func dialCompletion(t *testing.T, path string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func roundTrip(t *testing.T, conn net.Conn, line string) protocol.DoneAck {
	t.Helper()
	if _, err := conn.Write([]byte(line + "\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	ackLine, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("ack read: %v (got %q)", err, ackLine)
	}
	var ack protocol.DoneAck
	if err := json.Unmarshal([]byte(ackLine), &ack); err != nil {
		t.Fatalf("ack parse (%q): %v", ackLine, err)
	}
	return ack
}

func startCompletion(t *testing.T, sink CompletionSink) string {
	t.Helper()
	srv, err := serveCompletion(filepath.Join(shortTempDir(t), "vmux.sock"), "agent-under-test", sink)
	if err != nil {
		t.Fatalf("serveCompletion: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv.path
}

func TestCompletionServer_OK(t *testing.T) {
	var gotAgent string
	var gotEnvelope []byte
	path := startCompletion(t, func(agentID string, envelope []byte) []byte {
		gotAgent = agentID
		gotEnvelope = envelope
		ack, _ := json.Marshal(protocol.DoneAck{OK: true, Status: "review"})
		return ack
	})
	conn := dialCompletion(t, path)
	ack := roundTrip(t, conn, `{"type":"done","task":"t1","proof":"p","seq":1}`)
	if !ack.OK || ack.Status != "review" {
		t.Fatalf("ack = %+v, want ok review", ack)
	}
	if gotAgent != "agent-under-test" {
		t.Fatalf("sink agent = %q", gotAgent)
	}
	env, err := protocol.ParseDoneEnvelope(gotEnvelope)
	if err != nil || env.Task != "t1" {
		t.Fatalf("sink envelope = %q (%v)", gotEnvelope, err)
	}
}

func TestCompletionServer_SinkPanicRefused(t *testing.T) {
	path := startCompletion(t, func(agentID string, envelope []byte) []byte {
		panic("transition bug")
	})
	conn := dialCompletion(t, path)
	ack := roundTrip(t, conn, `{"type":"done","task":"t1","proof":"p","seq":1}`)
	if ack.OK || ack.Error == "" {
		t.Fatalf("ack = %+v, want refusal (recovered panic)", ack)
	}
	// The listener survives: a second connection still gets served.
	conn2 := dialCompletion(t, path)
	ack = roundTrip(t, conn2, `garbage`)
	if ack.OK || ack.Error == "" {
		t.Fatalf("ack = %+v, want refusal for garbage line", ack)
	}
}

func TestCompletionServer_OversizedLineRefused(t *testing.T) {
	path := startCompletion(t, func(agentID string, envelope []byte) []byte {
		t.Error("sink must not run for an oversized line")
		return mustAck(protocol.DoneAck{OK: true})
	})
	conn := dialCompletion(t, path)
	big := `{"type":"done","task":"t1","proof":"` + strings.Repeat("x", protocol.MaxDoneLine+1024) + `"}`
	ack := roundTrip(t, conn, big)
	if ack.OK || !strings.Contains(ack.Error, "exceeds cap") {
		t.Fatalf("ack = %+v, want cap refusal", ack)
	}
}

func TestCompletionServer_CloseRemovesSocket(t *testing.T) {
	srv, err := serveCompletion(filepath.Join(shortTempDir(t), "vmux.sock"), "a", func(agentID string, envelope []byte) []byte {
		return mustAck(protocol.DoneAck{OK: true})
	})
	if err != nil {
		t.Fatalf("serveCompletion: %v", err)
	}
	if _, err := os.Stat(srv.path); err != nil {
		t.Fatalf("socket file missing: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(srv.path); !os.IsNotExist(err) {
		t.Fatalf("socket file survived Close: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("double Close: %v", err)
	}
}

func TestCompletionUDSNaming(t *testing.T) {
	// The <uds>_<port> naming is the FC muxer contract (probe run-log);
	// port 5005 must follow the egress channel's precedent.
	if got, want := completionUDS("/run/vm.sock"), "/run/vm.sock_5005"; got != want {
		t.Fatalf("completionUDS = %q, want %q", got, want)
	}
}
