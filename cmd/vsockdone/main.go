//go:build linux

// Command vsockdone is the GUEST side of the MAQ-303 completion channel:
// the microVM's `maquinista-done` verb. A guest has no NIC and no
// DATABASE_URL (ADR-0014/0021 credential wall), so it cannot run the host
// script's Postgres writes — instead this wrapper dials AF_VSOCK CID 2
// (the host) on protocol.PortDone and sends ONE JSON envelope line:
//
//	{"type":"done","task":"<id>","proof":"<summary>","pr":"<url|>","seq":1}
//
// Firecracker lands the connection on the host unix socket
// <uds_path>_5005, where the provider serves the completion listener
// (internal/sandbox/firecracker completion.go → internal/completion). The
// guarded transition (db.MarkDone — task to 'review', claim released,
// result row) stays HOST-side; the envelope IS the verb (ADR-0008 as
// amended by MAQ-303 — the silent-success escape stays forbidden: if the
// envelope is refused, the agent's turn has not completed).
//
// Usage (the rootfs installs /usr/bin/maquinista-done as a shim calling
// this binary, so the pipeline soul contract reads verbatim):
//
//	vsockdone <task-id> "<proof summary>"
//	vsockdone --pr <url> <task-id> "<proof summary>"
//	vsockdone --pr-create [--title <t>] [--body <b>] <task-id>
//	vsockdone --seq <n> ... (idempotency: (task, agent, seq) — a RETRY of
//	                         the same signal reuses the seq; a corrected
//	                         new attempt increments it)
//
// Exit codes: 0 ok (ack ok:true — includes duplicate:true: the transition
// already fired for this seq), 3 connect failure (host listener absent /
// VM muxer down — vsockexec's convention), 4 refused (ack ok:false — the
// envelope was rejected host-side; Error explains), 2 usage. The ack JSON
// is echoed to stdout for the transcript.
//
// Like cmd/vsockexec's frozen copy of the muxer handshake, the vsock dial
// here is box-proven surface: the P4 egress probe proved the guest→host
// direction (AF_VSOCK CID 2), and the MAQ-303 box proof proves port 5005
// (docs/run-logs/2026-12-09-maq303-vsock-completion-proof.md).
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"golang.org/x/sys/unix"
)

const (
	exitOK      = 0
	exitUsage   = 2
	exitConnect = 3 // vsockexec convention: connect failed
	exitRefused = 4 // host refused the envelope (ack ok:false)
)

func main() {
	env, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "vsockdone: %v\n", err)
		usage()
	}
	line, merr := json.Marshal(env)
	if merr != nil {
		fmt.Fprintf(os.Stderr, "vsockdone: envelope marshal: %v\n", merr)
		os.Exit(exitUsage)
	}

	conn, err := dialDone()
	if err != nil {
		fmt.Fprintf(os.Stderr, "vsockdone: connect: %v\n", err)
		os.Exit(exitConnect)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "%s\n", line); err != nil {
		fmt.Fprintf(os.Stderr, "vsockdone: send: %v\n", err)
		os.Exit(exitConnect)
	}
	ackLine, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil && len(ackLine) == 0 {
		fmt.Fprintf(os.Stderr, "vsockdone: ack read: %v (transition state unknown — retry with --seq %d; the host dedupes)\n", err, env.Seq)
		os.Exit(exitConnect)
	}
	var ack protocol.DoneAck
	if jerr := json.Unmarshal([]byte(ackLine), &ack); jerr != nil {
		fmt.Fprintf(os.Stderr, "vsockdone: ack parse: %v\n", jerr)
		os.Exit(exitConnect)
	}
	os.Stdout.WriteString(ackLine)
	if !ack.OK {
		os.Exit(exitRefused)
	}
	os.Exit(exitOK)
}

// parseArgs builds the envelope from argv. Positional: <task-id> [proof].
// Flags: --pr, --seq, --pr-create, --title, --body.
func parseArgs(args []string) (protocol.DoneEnvelope, error) {
	env := protocol.DoneEnvelope{Type: protocol.EnvelopeDone}
	var rest []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--pr":
			if i+1 >= len(args) {
				return env, fmt.Errorf("--pr needs a url")
			}
			i++
			env.PR = args[i]
		case "--seq":
			if i+1 >= len(args) {
				return env, fmt.Errorf("--seq needs a number")
			}
			i++
			n, err := strconv.ParseInt(args[i], 10, 64)
			if err != nil || n <= 0 {
				return env, fmt.Errorf("--seq: want positive integer, got %q", args[i])
			}
			env.Seq = n
		case "--pr-create":
			env.Type = protocol.EnvelopePRCreate
		case "--title":
			if i+1 >= len(args) {
				return env, fmt.Errorf("--title needs a string")
			}
			i++
			env.Title = args[i]
		case "--body":
			if i+1 >= len(args) {
				return env, fmt.Errorf("--body needs a string")
			}
			i++
			env.Body = args[i]
		default:
			if len(args[i]) > 0 && args[i][0] == '-' && args[i] != "-" {
				return env, fmt.Errorf("unknown flag %q", args[i])
			}
			rest = append(rest, args[i])
		}
	}
	if len(rest) < 1 || len(rest) > 2 {
		return env, fmt.Errorf("want <task-id> [proof]")
	}
	// Seq defaults are per TYPE so the natural guest sequence — pr_create
	// (optional) then done — never collides on the (task, agent, seq)
	// dedupe key (live-found on the MAQ-303 box gate: a done after a
	// default-seq pr_create was answered duplicate and never enqueued).
	// Explicit --seq always wins.
	if env.Seq == 0 {
		if env.Type == protocol.EnvelopePRCreate {
			env.Seq = 2
		} else {
			env.Seq = 1
		}
	}
	env.Task = rest[0]
	if len(rest) == 2 {
		env.Proof = rest[1]
	}
	return protocol.ParseDoneEnvelope(mustJSON(env))
}

func mustJSON(env protocol.DoneEnvelope) []byte {
	b, err := json.Marshal(env)
	if err != nil {
		// Flat struct of scalars; cannot fail. Kept for parseArgs' single
		// error path honesty.
		return []byte("{}")
	}
	return b
}

// dialDone opens the guest side of the completion channel: raw AF_VSOCK
// socket + connect, then os.NewFile for the io.ReadWriteCloser wrapper
// (net.FileConn cannot wrap an AF_VSOCK fd — Go's resolver has no vsock
// network; the guest agent's conn.go carries the net.Conn wrapper for the
// channels that need deadlines, which this one-shot verb does not). CID 2
// is the host per the vsock spec — the same address the egress forwarder
// dials. No retry loop: a missing host listener surfaces as ECONNREFUSED
// immediately (FC connects on demand — probe run-log) and becomes exit 3,
// loudly; retry policy belongs to the agent, which owns its seq reuse.

func usage() {
	fmt.Fprintln(os.Stderr, `usage: vsockdone [--pr <url>] [--seq <n>] <task-id> "<proof>"
       vsockdone --pr-create [--title <t>] [--body <b>] <task-id>`)
	os.Exit(exitUsage)
}

func dialDone() (io.ReadWriteCloser, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	sa := &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: protocol.PortDone}
	if err := unix.Connect(fd, sa); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "vsock-done"), nil
}
