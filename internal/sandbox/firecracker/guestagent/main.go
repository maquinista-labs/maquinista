//go:build linux

// Command guestagent is the microVM guest-side exec channel.
//
// The guest has NO NIC — a unix vsock socket is the only way in. The agent
// listens on vsock port 5001; for each connection the host sends one line
// (the command), the agent runs it under /bin/sh, streams stdout+stderr
// back live, and finishes with the terminal marker "__EXIT__:<code>\n".
// One command per connection; the listener loops forever.
//
// It is driven by busybox init (/etc/inittab: "::respawn:/sbin/guest-agent"),
// so a crashed agent is respawned instead of dead-ending the VM. P4 grows
// this into the PTY/transcript channel; the protocol keeps one-command-per-
// connection on purpose (stateless, restartable).
package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

const (
	listenPort = 5001
	cidAny     = unix.VMADDR_CID_ANY
	maxCmdLen  = 1 << 20 // 1 MiB command-line cap
)

func fatal(f string, args ...any) {
	log.Fatalf("guest-agent: "+f, args...)
}

func main() {
	log.SetPrefix("guest-agent: ")
	log.SetFlags(log.Lmicroseconds)

	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	if err != nil {
		fatal("socket: %v", err)
	}
	sa := &unix.SockaddrVM{CID: cidAny, Port: listenPort}
	if err := unix.Bind(fd, sa); err != nil {
		fatal("bind vsock:%d: %v", listenPort, err)
	}
	if err := unix.Listen(fd, 8); err != nil {
		fatal("listen: %v", err)
	}
	log.Printf("listening on vsock port %d", listenPort)

	for {
		cfd, _, err := unix.Accept(fd)
		if err != nil {
			log.Printf("accept: %v", err)
			continue
		}
		handle(cfd)
		unix.Close(cfd)
	}
}

// handle serves exactly one command per connection.
func handle(cfd int) {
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
		fmt.Fprintf(f, "start: %v\n__EXIT__:-1\n", err)
		return
	}
	_, copyErr := io.Copy(f, stdout)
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
	fmt.Fprintf(f, "__EXIT__:%d\n", code)
	log.Printf("done exit=%d", code)
}

func trimNewline(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
