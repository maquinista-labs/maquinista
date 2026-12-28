//go:build linux

package main

import (
	"fmt"
	"io"
)

// Guest command output is capped so a bulk read cannot re-enter the agent's
// context on every remaining turn (MAQ-495). The cap is deliberately small:
// the MAQ-483 resolve leg spent 196k chars on 17 full-file/`--help`/`ls`
// dumps, and the built-in runner tools' own 50 KB limits are far above the
// ~6k-per-command threshold that dominated that traffic.
//
// Output up to execOutputCap bytes is passed through unchanged. Larger output
// keeps exactly the first execHeadBytes and the last execTailBytes, with a
// marker in between that names the cut size and how to read a narrow range.
const (
	execOutputCap  = 8 << 10 // 8192 bytes total, marker excluded
	execHeadBytes  = execOutputCap / 2
	execTailBytes  = execOutputCap - execHeadBytes
	execMarkerHint = "Read a narrower range instead: rg -n '<pattern>' <file>, then sed -n '<start>,<end>p' <file>"
)

// cappedExecWriter streams the head as it arrives and keeps a fixed-size ring
// of the tail, so arbitrarily large command output costs only the cap in
// memory. Write never fails just because the output is large: middle bytes are
// counted and discarded, not buffered.
type cappedExecWriter struct {
	dst      io.Writer
	headLeft int
	total    int64
	tail     []byte
	tailPos  int
	tailLen  int
}

func newCappedExecWriter(dst io.Writer) *cappedExecWriter {
	return &cappedExecWriter{
		dst:      dst,
		headLeft: execHeadBytes,
		tail:     make([]byte, execTailBytes),
	}
}

func (w *cappedExecWriter) Write(p []byte) (int, error) {
	originalLen := len(p)
	w.total += int64(originalLen)

	if w.headLeft > 0 {
		n := len(p)
		if n > w.headLeft {
			n = w.headLeft
		}
		if _, err := w.dst.Write(p[:n]); err != nil {
			return 0, err
		}
		w.headLeft -= n
		p = p[n:]
	}
	if len(p) > 0 {
		w.appendTail(p)
	}
	return originalLen, nil
}

// appendTail keeps the last execTailBytes of everything written after the
// head, in order, using a circular buffer.
func (w *cappedExecWriter) appendTail(p []byte) {
	if len(p) >= execTailBytes {
		copy(w.tail, p[len(p)-execTailBytes:])
		w.tailPos = 0
		w.tailLen = execTailBytes
		return
	}
	if w.tailLen+len(p) > execTailBytes {
		drop := w.tailLen + len(p) - execTailBytes
		w.tailPos = (w.tailPos + drop) % execTailBytes
		w.tailLen -= drop
	}
	end := (w.tailPos + w.tailLen) % execTailBytes
	n := copy(w.tail[end:], p)
	copy(w.tail, p[n:])
	w.tailLen += len(p)
}

func (w *cappedExecWriter) tailBytes() []byte {
	out := make([]byte, w.tailLen)
	n := copy(out, w.tail[w.tailPos:])
	copy(out[n:], w.tail[:w.tailPos])
	return out
}

// Finish flushes the buffered tail and, for truncated output, the marker
// between head and tail. It is idempotent enough for the handleExec path (one
// call after the child exits) and must run after all stdout bytes were fed.
func (w *cappedExecWriter) Finish() error {
	if w.total <= execHeadBytes {
		return nil // the whole command output already went out live
	}
	if w.total > execOutputCap {
		omitted := w.total - int64(execHeadBytes) - int64(execTailBytes)
		marker := fmt.Sprintf(
			"\n\n[guest exec output truncated: %d bytes total; kept first %d and last %d bytes; %d bytes omitted. %s]\n\n",
			w.total, execHeadBytes, execTailBytes, omitted, execMarkerHint,
		)
		if _, err := io.WriteString(w.dst, marker); err != nil {
			return err
		}
	}
	_, err := w.dst.Write(w.tailBytes())
	return err
}
