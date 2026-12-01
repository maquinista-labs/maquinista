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
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

const followPollInterval = 200 * time.Millisecond

// handleFollow serves one transcript-follow connection: request line, then
// raw appended bytes of the guest file until the host closes the conn.
// v1 takes any path the host sends — the guest holds no credentials and the
// provider is the only client; confinement (e.g. session-dir prefix) is a
// hardening backlog item, not a P4 gate.
func handleFollow(cfd int) {
	f := os.NewFile(uintptr(cfd), "vsock-follow")
	defer f.Close()
	conn, err := net.FileConn(f)
	if err != nil {
		log.Printf("follow: fileconn: %v", err)
		return
	}
	defer conn.Close()
	followServe(conn)
}

// followServe is the transport-independent follow handler (net.Conn entry
// for the unit tests over net.Pipe).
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
	log.Printf("follow open %s offset=%d", req.Path, req.Offset)

	file, err := waitFile(conn, req.Path)
	if err != nil {
		log.Printf("follow %s: %v", req.Path, err)
		return
	}
	defer file.Close()

	// Stale host offset after a VM restart: clamp to current size (follow
	// from now); the mirror protocol is append-only so nothing is corrupted.
	offset := req.Offset
	if info, err := file.Stat(); err == nil && info.Size() < offset {
		log.Printf("follow %s: offset %d > size %d, clamping", req.Path, offset, info.Size())
		offset = info.Size()
	}

	var sent int64
	for {
		if !connAlive(conn) {
			break
		}
		info, err := file.Stat()
		if err != nil {
			log.Printf("follow %s: stat: %v", req.Path, err)
			return
		}
		if size := info.Size(); size > offset {
			n, err := io.CopyN(conn, file, size-offset)
			sent += n
			offset += n
			if err != nil {
				break // host closed or stream broke: done
			}
		}
		time.Sleep(followPollInterval)
	}
	log.Printf("follow done %s sent=%d", req.Path, sent)
}

// waitFile polls until the transcript exists. pi/claude create transcripts
// lazily (pi observed ~26s after pane start), so "not there yet" is normal
// and the host aborts by closing the conn — detected via a deadline read.
func waitFile(conn net.Conn, path string) (*os.File, error) {
	for i := 0; ; i++ {
		if file, err := os.Open(path); err == nil {
			return file, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if i%25 == 0 { // ~every 5s, keep serial.log readable
			log.Printf("follow: waiting for %s", path)
		}
		time.Sleep(followPollInterval)
		if !connAlive(conn) {
			return nil, fmt.Errorf("host went away while waiting for %s", path)
		}
	}
}

// connAlive reports whether the host side is still there. The host sends
// nothing after the request line, so any readable byte would be a protocol
// violation and is treated as "still alive"; a timeout means alive, EOF or
// a real error means gone.
func connAlive(conn net.Conn) bool {
	conn.SetReadDeadline(time.Now().Add(1 * time.Millisecond))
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
