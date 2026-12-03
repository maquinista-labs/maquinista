// mirror.go — host-side egress of the guest transcript (plan P4: "file RPC +
// transcript stream"). The guest agent streams its runner's JSONL over the
// follow channel; the mirror keeps <RunDir>/<agentID>/transcript/ a local,
// byte-identical copy of the guest transcript files, which is what the
// existing monitor parsers consume. The pane ring is ephemeral host memory —
// this mirror is the durable record.
package firecracker

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// transcriptMirror implements TranscriptSink. It writes one local file per
// guest transcript file, named by the guest basename; a rotation (header
// frame) closes the current file and opens/truncates the next. Appends go to
// the file named by the most recent header.
//
// Single-writer contract: TailTranscript's reader goroutine is the only
// caller, so the mutex only guards Kill-time Close against in-flight
// appends. Basename collisions across guest dirs collapse to one local file
// (claude/pi session files carry unique ids — accepted P4 limitation).
type transcriptMirror struct {
	dir string

	mu   sync.Mutex
	f    *os.File
	name string
}

// newTranscriptMirror creates the mirror dir (best effort — the mirror file
// open still fails loudly per rotation).
func newTranscriptMirror(dir string) (*transcriptMirror, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("mirror dir: %w", err)
	}
	return &transcriptMirror{dir: dir}, nil
}

// StartFile implements TranscriptSink: (re)open the local mirror for the
// guest file. A malformed guest basename is dropped (our own agent sent it;
// this is corruption defense, not an API).
func (m *transcriptMirror) StartFile(guestPath string) {
	base := filepath.Base(guestPath)
	if base == "" || base == "." || base == string(filepath.Separator) {
		log.Printf("mirror %s: bad guest path %q, ignoring", m.dir, guestPath)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.f != nil {
		m.f.Close()
		m.f = nil
	}
	f, err := os.OpenFile(filepath.Join(m.dir, base), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("mirror %s: open %s: %v", m.dir, base, err)
		return
	}
	m.f = f
	m.name = base
}

// Append implements TranscriptSink: append bytes to the current mirror file.
// Bytes before any header frame are a protocol violation and are dropped —
// the guest always sends a header first.
func (m *transcriptMirror) Append(chunk []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.f == nil {
		if len(chunk) > 0 {
			log.Printf("mirror %s: %d bytes before any header frame, dropped", m.dir, len(chunk))
		}
		return
	}
	if _, err := m.f.Write(chunk); err != nil {
		log.Printf("mirror %s: write %s: %v", m.dir, m.name, err)
	}
}

// Close releases the current mirror file. Idempotent: the follow goroutine
// closes on stream end and Instance.Kill may close again.
func (m *transcriptMirror) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.f == nil {
		return nil
	}
	err := m.f.Close()
	m.f = nil
	return err
}
