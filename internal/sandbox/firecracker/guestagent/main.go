//go:build linux

// Command guestagent is the microVM guest-side channel set.
//
// The guest has NO NIC — a unix vsock socket is the only way in. Three
// listeners (P4; port numbers live in the shared protocol package):
//
//	5001 exec    unchanged P3 semantics: one line = /bin/sh -c <cmd>,
//	             stdout+stderr streamed live (head) and capped head+tail
//	             for large output (MAQ-495), terminal marker
//	             "__EXIT__:<code>\n", one command per connection,
//	             handled sequentially.
//	5002 pty     the agent-process channel: one JSON PTYRequest line, then
//	             binary frames (protocol.Frame*). Runs ONE long-lived child
//	             (the claude/pi runner) under a real pty with a controlling
//	             terminal. The child SURVIVES host disconnects; a later
//	             {"attach":true} request rebinds to it. Exactly one active
//	             session per VM: spawn-while-active is refused, and the
//	             whole session state is restartable by restarting the VM.
//	5003 follow  the transcript egress: one JSON FollowRequest line, then
//	             raw appended bytes of the runner's transcript file streamed
//	             to the host mirror. Waits for the file to exist (pi/claude
//	             create transcripts lazily); the host aborts by closing.
//
// Plus the P4-6 egress forwarder (plain TCP, no vsock listener): 127.0.0.1:
// 3128 pipes each accepted connection to the host over a GUEST-initiated
// vsock conn (AF_VSOCK CID 2, port 5004), which Firecracker lands on the
// host unix socket <uds_path>_5004 — the egress HTTP proxy (internal/egress)
// serves there. Best-effort: the guest stays operable without it.
//
// Driven by busybox init (/etc/inittab: "::respawn:/sbin/guest-agent"), so
// a crashed agent is respawned; the respawn closes our pty master, the
// orphaned child gets SIGHUP and dies — no orphan processes by construction.
package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"golang.org/x/sys/unix"
)

const (
	execPort   = protocol.PortExec   // 5001
	ptyPort    = protocol.PortPTY    // 5002
	followPort = protocol.PortFollow // 5003
	cidAny     = unix.VMADDR_CID_ANY
	maxCmdLen  = 1 << 20 // 1 MiB request-line cap
)

func fatal(f string, args ...any) {
	log.Fatalf("guest-agent: "+f, args...)
}

func main() {
	log.SetPrefix("guest-agent: ")
	log.SetFlags(log.Lmicroseconds)

	// MAQ-463: make a broken rootfs loud on the serial console at boot rather
	// than only when the host's readiness probe or a later exec reveals it.
	if _, err := os.Stat("/bin/sh"); err != nil {
		log.Printf("WARNING: /bin/sh missing or unusable at boot: %v", err)
	}

	// P4-6 egress: start the loopback forwarder before anything can need
	// it. A failure to start is logged inside startEgressForwarder and must
	// NOT take PID 1 down — the guest stays fully operable (exec/PTY/
	// follow) without egress.
	startEgressForwarder(realEgressDial)
	go serve(execPort, handleExec, false) // sequential: P3 gate semantics
	go serve(ptyPort, handlePTY, true)    // concurrent: reconnects must never queue
	go serve(followPort, handleFollow, true)
	select {} // init respawns us on crash; we never exit on our own
}

// serve binds one vsock port and loops accept → handler. Sequential handlers
// run inline (accept loop waits); concurrent handlers take a goroutine per
// connection and own closing their fd.
func serve(port uint32, h func(int), concurrent bool) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	if err != nil {
		fatal("socket: %v", err)
	}
	sa := &unix.SockaddrVM{CID: cidAny, Port: port}
	if err := unix.Bind(fd, sa); err != nil {
		fatal("bind vsock:%d: %v", port, err)
	}
	if err := unix.Listen(fd, 8); err != nil {
		fatal("listen vsock:%d: %v", port, err)
	}
	log.Printf("listening on vsock port %d", port)
	for {
		cfd, _, err := unix.Accept(fd)
		if err != nil {
			log.Printf("accept vsock:%d: %v", port, err)
			continue
		}
		if concurrent {
			go h(cfd)
		} else {
			h(cfd)
			unix.Close(cfd)
		}
	}
}

// handleExec serves exactly one command per connection (verbatim P3 body,
// frozen: the box gate and cmd/vsockexec depend on the exact wire shape).
func handleExec(cfd int) {
	f := os.NewFile(uintptr(cfd), "vsock")
	defer f.Close()

	line, err := bufio.NewReaderSize(f, maxCmdLen).ReadString('\n')
	if err != nil && len(line) == 0 {
		fmt.Fprintf(f, "__EXIT__:-1\n")
		return
	}
	cmdline := trimNewline(line)
	if len(cmdline) == 0 || len(cmdline) > maxCmdLen {
		fmt.Fprintf(f, "__EXIT__:-1\n")
		return
	}
	log.Printf("exec: %q", cmdline)

	cmd := exec.Command("/bin/sh", "-c", cmdline)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintf(f, "pipe: %v\n__EXIT__:-1\n", err)
		return
	}
	cmd.Stderr = cmd.Stdout // merge — host sees one interleaved stream
	if err := cmd.Start(); err != nil {
		// MAQ-463: a missing /bin/sh (torn rootfs copy) used to surface only
		// as a per-tick reconcile failure. Make the boot-time cause explicit
		// both on the serial console and on the exec channel.
		log.Printf("exec start failed for %q: %v", cmdline, err)
		fmt.Fprintf(f, "start: %v\n__EXIT__:-1\n", err)
		return
	}
	out := newCappedExecWriter(f)
	_, copyErr := io.Copy(out, stdout)
	finishErr := out.Finish()
	waitErr := cmd.Wait()
	code := 0
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	if copyErr != nil {
		log.Printf("stream copy: %v", copyErr)
	}
	if finishErr != nil {
		log.Printf("output finish: %v", finishErr)
	}
	fmt.Fprintf(f, "__EXIT__:%d\n", code)
	log.Printf("done exit=%d output=%d", code, out.total)
}

func trimNewline(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
