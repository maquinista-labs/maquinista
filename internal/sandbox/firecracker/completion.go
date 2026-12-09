// Host side of the MAQ-303 guest→host completion channel (port 5005).
//
// A guest process dials AF_VSOCK CID 2 (the host) on protocol.PortDone —
// the same GUEST-initiated direction as the egress channel — and
// Firecracker bridges the connection to the host unix socket
// <uds_path>_5005. We listen there, read ONE envelope line, hand it to the
// injected sink (internal/completion — the guarded transitions), and reply
// ONE ack line before closing. The DB and the transition semantics stay
// out of this package: like Egress, the sink is injected by the wiring
// that owns the pool, and a nil Completion means the channel is off (guest
// dials fail fast with ECONNREFUSED — FC connects on demand).
//
// The direction and the <uds>_<port> naming are not assumptions: they were
// probed on barceloneta against FC v1.17 for port 5004 (P4 egress probe,
// docs/run-logs/2026-12-02-sandbox-p4-egress-probe.md) and re-proven for
// 5005 by the MAQ-303 box proof
// (docs/run-logs/2026-12-09-maq303-vsock-completion-proof.md).
package firecracker

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

// CompletionSink handles one guest completion envelope for the VM owned by
// agentID; returns the ack line (JSON — the listener appends the newline).
// Injected like Egress: this package stays free of the database; nil
// Completion means the channel is off for every VM.
type CompletionSink func(agentID string, envelope []byte) []byte

// completionConnTimeout bounds one guest connection: the envelope read and
// the ack write together. The guest is untrusted — a half-open connection
// must not pin a goroutine forever.
const completionConnTimeout = 15 * time.Second

// completionUDS derives the host socket Firecracker lands guest-initiated
// port 5005 on: the muxer UDS path plus "_<port>" (same naming as the
// egress channel, proven by the probe run-log).
func completionUDS(uds string) string {
	return fmt.Sprintf("%s_%d", uds, protocol.PortDone)
}

// completionServer owns the listener and its socket file. The socket file
// is removed explicitly on Close — a stale socket would break the next
// boot of the same instance (the egress server's rule). Close is
// idempotent: instance teardown and test cleanups may both call it.
type completionServer struct {
	ln     net.Listener
	path   string
	closed bool
}

// serveCompletion starts the completion listener for one VM. Read errors
// are per-connection: a bad guest writes one refusal and gets dropped,
// never wedging the accept loop.
func serveCompletion(uds, agentID string, sink CompletionSink) (*completionServer, error) {
	path := completionUDS(uds)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("firecracker: completion socket %s: %w", path, err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("firecracker: completion listen %s: %w", path, err)
	}
	s := &completionServer{ln: ln, path: path}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				// Listener closed (Close) — the loop's only normal end.
				return
			}
			go serveCompletionConn(conn, agentID, sink)
		}
	}()
	return s, nil
}

// serveCompletionConn serves ONE envelope: read line (buffered to the line
// cap), sink, ack, close. A sink panic is recovered into a refusal — a
// transition bug must never take the listener (or the goroutine) down.
func serveCompletionConn(conn net.Conn, agentID string, sink CompletionSink) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(completionConnTimeout))
	// Buffer one byte over the cap: a line at the cap reads clean; a longer
	// one surfaces as ErrBufferFull BEFORE the rest is ever buffered
	// (ReadSlice is buffer-bounded — ReadString/ReadBytes would accumulate
	// the oversized line happily; the guest is untrusted, never buffer
	// unbounded input).
	r := bufio.NewReaderSize(conn, protocol.MaxDoneLine+1)
	line, err := r.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		writeAck(conn, protocol.DoneAck{OK: false, Error: "envelope line exceeds cap"})
		return
	}
	if err != nil && len(line) == 0 {
		writeAck(conn, protocol.DoneAck{OK: false, Error: fmt.Sprintf("read envelope: %v", err)})
		return
	}
	ack := func() (ack []byte) {
		defer func() {
			if r := recover(); r != nil {
				ack = mustAck(protocol.DoneAck{OK: false, Error: "internal error"})
				log.Printf("firecracker: completion sink panic for %s: %v", agentID, r)
			}
		}()
		return sink(agentID, trimDoneLine(line))
	}()
	writeAck(conn, readAck(ack))
}

// trimDoneLine strips the trailing newline (and a stray CR) from the
// envelope line.
func trimDoneLine(line []byte) []byte {
	for len(line) > 0 && (line[len(line)-1] == '\n' || line[len(line)-1] == '\r') {
		line = line[:len(line)-1]
	}
	return line
}

// writeAck writes the ack line. Best-effort: a guest that vanished before
// its ack gets a closed connection — its retry carries the same seq and is
// answered duplicate by the ledger, which is exactly the lost-ack path the
// protocol is designed for.
func writeAck(conn net.Conn, a protocol.DoneAck) {
	b, err := json.Marshal(a)
	if err != nil {
		b = []byte(`{"ok":false,"error":"ack marshal failed"}`)
	}
	conn.Write(append(b, '\n'))
}

// readAck re-materializes the sink's ack bytes as a DoneAck (for the panic
// path's uniform writeAck). A sink that returned garbage falls back to a
// refusal — the guest sees an honest failure instead of protocol garbage.
func readAck(b []byte) (a protocol.DoneAck) {
	if err := json.Unmarshal(b, &a); err != nil {
		return protocol.DoneAck{OK: false, Error: "internal error"}
	}
	return a
}

// mustAck marshals or falls back to the refusal line (never nil).
func mustAck(a protocol.DoneAck) []byte {
	b, err := json.Marshal(a)
	if err != nil {
		return []byte(`{"ok":false,"error":"ack marshal failed"}`)
	}
	return b
}

// Close stops the listener and drops the socket file. Both steps are
// attempted on the first call (the egress server's rule); repeat calls
// are no-ops.
func (s *completionServer) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	lerr := s.ln.Close()
	rerr := os.Remove(s.path)
	if rerr != nil && os.IsNotExist(rerr) {
		rerr = nil
	}
	if lerr != nil {
		return lerr
	}
	return rerr
}
