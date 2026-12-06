//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

const followPollInterval = 200 * time.Millisecond

// followChunk caps one data frame payload (well under protocol.MaxPayload:
// big transcript appends are split, never refused).
const followChunk = 64 << 10

// handleFollow serves one transcript-follow connection: request line, then a
// framed stream (FrameTranscriptFile header before the first byte of each
// file, FrameTranscriptData payloads with raw appended bytes) until the host
// closes the conn. v1 takes any path the host sends — the guest holds no
// credentials and the provider is the only client; confinement (e.g.
// session-dir prefix) is a hardening backlog item, not a P4 gate.
func handleFollow(cfd int) {
	conn, err := vsockConnFromFD(cfd, "vsock-follow")
	if err != nil {
		log.Printf("follow: conn: %v", err)
		return
	}
	defer conn.Close()
	followServe(conn)
}

// followServe is the transport-independent follow handler (net.Conn entry
// for the unit tests over net.Pipe).
//
// The request path may be a literal file or a glob. Runners create
// transcripts lazily and rotate them per session (claude: one JSONL under
// ~/.claude/projects/<project>/ per session), so the handler:
//
//  1. waits for the first glob match ("not there yet" is normal),
//  2. follows the NEWEST match by mtime, from req.Offset (clamped to the
//     file size — stale host offset after a VM restart means follow-from-now),
//  3. polls the glob and switches to a different, newer file when one shows
//     up (rotation / new session): emits a FrameTranscriptFile header before
//     the first byte of EVERY followed file so the host mirror re-opens the
//     right local file and offsets never mix across files.
//
// Everything is single-goroutine per conn: the fd and the current file are
// closed on the way out, and the poll loop is the only cancellation point
// (host gone ⇒ connAlive false ⇒ return, nothing left running).
func followServe(conn net.Conn) {
	line, err := bufio.NewReaderSize(conn, maxCmdLen).ReadString('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req protocol.FollowRequest
	if err := json.Unmarshal([]byte(trimNewline(line)), &req); err != nil || req.Path == "" {
		log.Printf("follow: bad request %q", trimNewline(line))
		return
	}
	pattern := expandHome(req.Path)
	log.Printf("follow open %s offset=%d", pattern, req.Offset)

	var cur *followTarget
	defer func() {
		if cur != nil {
			cur.file.Close()
		}
		log.Printf("follow done %s", pattern)
	}()

	var sent int64
	for {
		if !connAlive(conn) {
			return
		}

		// Rotation check: a DIFFERENT match whose mtime beats the file we
		// started following wins. cur.mtime is refreshed from the live stat
		// below, so plain appends to the current file never look like
		// rotations.
		if want, wantM := newestGlobMatch(pattern); want != "" && (cur == nil || (want != cur.path && wantM.After(cur.mtime))) {
			next, err := switchTo(conn, req, cur, want, wantM)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue // raced away; the next poll finds it (or not)
				}
				log.Printf("follow %s: %v", pattern, err)
				return
			}
			cur = next
		}

		if cur == nil {
			// No match yet: transcripts are created lazily; the host aborts
			// by closing the conn (checked at the top of the loop).
			time.Sleep(followPollInterval)
			continue
		}

		info, err := cur.file.Stat()
		if err != nil {
			// Followed file vanished (deleted mid-session): drop it and let
			// the next poll pick whatever the glob matches now.
			log.Printf("follow %s: stat: %v", cur.path, err)
			cur.file.Close()
			cur = nil
			continue
		}
		cur.mtime = info.ModTime() // live mtime: appends are not rotations
		if size := info.Size(); size > cur.offset {
			n, err := streamFrames(conn, cur.file, size-cur.offset)
			sent += n
			cur.offset += n
			if err != nil {
				log.Printf("follow %s: stream broke after %d bytes: %v", cur.path, sent, err)
				return // host closed or stream broke: done
			}
		} else if size < cur.offset {
			// Truncated/recreated in place: keep the mirror append-only, skip
			// what is gone (same clamp semantics as the stale-offset case).
			log.Printf("follow %s: size %d < offset %d, clamping", cur.path, size, cur.offset)
			cur.offset = size
		}
		time.Sleep(followPollInterval)
	}
}

// followTarget is the file currently being followed.
type followTarget struct {
	path   string
	file   *os.File
	offset int64
	mtime  time.Time // mtime when we started following this file
}

// switchTo opens the next file and emits its header frame before the first
// byte of it. The FIRST file honors req.Offset (clamped to its size); every
// rotation starts from zero — the header frame tells the host mirror to
// (re)open a fresh local file, so offsets must not carry over.
func switchTo(conn net.Conn, req protocol.FollowRequest, prev *followTarget, path string, mtime time.Time) (*followTarget, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	offset := int64(0)
	if prev == nil {
		offset = req.Offset
		if info, err := f.Stat(); err == nil && info.Size() < offset {
			log.Printf("follow %s: offset %d > size %d, clamping", path, offset, info.Size())
			offset = info.Size()
		}
		if offset > 0 {
			// Adopt case: the fd opens at 0 but the bookkeeping offset is
			// past the head. streamFrames reads sequentially from the fd's
			// position, so without this Seek the first send would replay
			// the file's HEAD into the fresh mirror (seen live in the P4-8
			// drive: mirror got the first 698 bytes instead of the tail).
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				f.Close()
				return nil, fmt.Errorf("seek %s to %d: %w", path, offset, err)
			}
		}
	}
	header, err := json.Marshal(protocol.TranscriptFilePayload{Path: path})
	if err == nil {
		err = writeFrame(conn, protocol.FrameTranscriptFile, header)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("header frame %s: %w", path, err)
	}
	if prev != nil {
		prev.file.Close()
	}
	log.Printf("follow: now following %s (offset=%d)", path, offset)
	return &followTarget{path: path, file: f, offset: offset, mtime: mtime}, nil
}

// newestGlobMatch polls the pattern and returns the newest regular file by
// mtime (ties: last stat'd wins — good enough; the next poll re-resolves).
// A literal path is just a one-element glob, so both request shapes share
// this code path.
func newestGlobMatch(pattern string) (string, time.Time) {
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return "", time.Time{}
	}
	best, bestT := "", time.Time{}
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil || info.IsDir() {
			continue
		}
		if info.ModTime().After(bestT) {
			best, bestT = m, info.ModTime()
		}
	}
	return best, bestT
}

// writeFrame writes one frame under a bounded deadline. Without it a host
// that stops draining wedges the follow goroutine silently forever — the
// P4-8 drive stall — because vsock writes block once the transport buffer
// fills and nothing in the loop ever notices. Ten seconds of no progress is
// a dead host: return the error and let the follow exit loudly.
func writeFrame(conn net.Conn, typ byte, payload []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err == nil {
		defer conn.SetWriteDeadline(time.Time{})
	}
	return protocol.WriteFrame(conn, typ, payload)
}

// streamFrames copies exactly n bytes from the file as FrameTranscriptData
// frames of at most followChunk each.
func streamFrames(conn net.Conn, f *os.File, n int64) (int64, error) {
	buf := make([]byte, followChunk)
	var written int64
	for written < n {
		chunk := int64(len(buf))
		if rem := n - written; rem < chunk {
			chunk = rem
		}
		m, rerr := f.Read(buf[:chunk])
		if m > 0 {
			if werr := writeFrame(conn, protocol.FrameTranscriptData, buf[:m]); werr != nil {
				return written, werr
			}
			written += int64(m)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return written, nil // size raced ahead of readable bytes; next poll continues
			}
			return written, rerr
		}
	}
	return written, nil
}

// expandHome resolves a leading "~/" against the runner user's home (the
// guest agent runs as the transcript owner). Paths without the prefix pass
// through unchanged. An unresolvable home is logged LOUDLY and the pattern
// passes through literal — which then simply matches no files; the follow
// open log line below is the place to look when a transcript never appears.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home := runnerHome()
		if home == "" {
			log.Printf("follow: cannot expand %q: no HOME and no passwd home", p)
			return p
		}
		return filepath.Join(home, strings.TrimPrefix(p[1:], "/"))
	}
	return p
}

// runnerHome resolves the transcript owner's home. The guest agent runs
// under busybox init, which exports HOME=/ for every child (seen on the box
// in the P4-7 gate: "follow open /.pi/agent/sessions/*/*.jsonl" — the pi
// session file existed under /root/.pi but the glob pointed at the root
// dir). So plain $HOME is not trusted: HOME unset or set to "/" (never a
// real transcript owner's home) falls through to the passwd database, which
// under CGO_ENABLED=0 os/user reads pure-Go from /etc/passwd (agent runs as
// root, home /root). Both layers failing returns "" and expandHome logs
// loudly — the follow open line is the place to look when a transcript
// never mirrors.
func runnerHome() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
		return home
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" && u.HomeDir != "/" {
		return u.HomeDir
	}
	return ""
}

// connAlive reports whether the host side is still there. The host sends
// nothing after the request line, so any readable byte would be a protocol
// violation and is treated as "still alive"; a timeout means alive, EOF or
// a real error means gone.
//
// SetReadDeadline's error is checked: on a conn whose deadlines silently
// fail (the P4-8 drive stall — the stale in-VM agent lacked the poller
// registration), an ignored error turns the probe read into a forever-block
// and the follow freezes right after its first send. A deadline-set failure
// means the conn is not healthy (closed pipe errors here too) — exit so the
// failure is loud ("follow done" in the serial log) instead of a silent
// wedge; writeFrame's bounded write deadline is the backstop for a host
// that dies mid-stream.
func connAlive(conn net.Conn) bool {
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		return false
	}
	_, err := conn.Read(make([]byte, 1))
	conn.SetReadDeadline(time.Time{})
	if err == nil {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}
