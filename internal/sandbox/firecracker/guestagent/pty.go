//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"golang.org/x/sys/unix"
)

// drainTimeout bounds how long supervise waits for the pty buffer to flush
// after the child exits before forcing the master closed.
const drainTimeout = 500 * time.Millisecond

// ptyMu guards the single-session registry. Lock order: ptyMu before any
// session mu (the supervise goroutine takes both in that order at exit).
var (
	ptyMu  sync.Mutex
	active *ptySession
)

// ptySession is this VM's one agent process. The child survives host
// disconnects: we keep the pty master open and rebind on attach. Output
// produced while no conn is bound is dropped — the transcript mirror
// (follow channel) is the durable record, the pane stream is ephemeral,
// exactly like tmux scrollback vs. the transcript on the tmux backend.
type ptySession struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	master   *os.File
	conn     net.Conn // current bound host conn (nil = detached)
	exited   bool     // child has exited; exitCode is final
	exitCode int
	exitSent bool // terminal exit frame already written to a conn
}

// handlePTY serves one PTY-channel connection: request line → status frame
// → bidirectional frame stream until exit or detach.
func handlePTY(cfd int) {
	f := os.NewFile(uintptr(cfd), "vsock-pty")
	defer f.Close()
	conn, err := net.FileConn(f)
	if err != nil {
		log.Printf("pty: fileconn: %v", err)
		return
	}
	defer conn.Close()
	ptyServe(conn)
}

// ptyServe is the transport-independent PTY handler (net.Conn entry, so the
// unit tests exercise the same logic over net.Pipe that runs over vsock).
func ptyServe(conn net.Conn) {
	line, err := bufio.NewReaderSize(conn, maxCmdLen).ReadString('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req protocol.PTYRequest
	if err := json.Unmarshal([]byte(trimNewline(line)), &req); err != nil {
		writeStatus(conn, false, false, fmt.Sprintf("bad request: %v", err))
		return
	}

	s, attached, err := bindPTY(&req, conn)
	if err != nil {
		log.Printf("pty bind refused: %v", err)
		writeStatus(conn, false, false, err.Error())
		return
	}
	writeStatus(conn, true, attached, "")
	if attached {
		log.Printf("pty attach (session pid=%d)", s.cmd.Process.Pid)
	} else {
		log.Printf("pty spawn %v cwd=%q", s.cmd.Args, s.cmd.Dir)
		// Pump only now: the conn is already bound and the status frame is
		// out, so a child that writes and exits instantly (sh -c echo) can't
		// have its output dropped or reordered ahead of the status.
		s.start()
	}
	s.attach(conn)
}

// bindPTY validates the request against the registry and either returns the
// live session (attach) or spawns a fresh one (spawn). Holding ptyMu makes
// the check-then-act on the single slot race-free.
func bindPTY(req *protocol.PTYRequest, conn net.Conn) (*ptySession, bool, error) {
	ptyMu.Lock()
	defer ptyMu.Unlock()

	if req.Attach {
		s := active
		if s == nil || s.isExited() {
			return nil, false, fmt.Errorf("no active session to attach")
		}
		if req.Rows > 0 && req.Cols > 0 {
			unix.IoctlSetWinsize(int(s.master.Fd()), unix.TIOCSWINSZ,
				&unix.Winsize{Row: uint16(req.Rows), Col: uint16(req.Cols)})
		}
		return s, true, nil
	}

	if active != nil && !active.isExited() {
		return nil, false, fmt.Errorf("session already active (attach or restart the VM)")
	}
	if len(req.Cmd) == 0 {
		return nil, false, fmt.Errorf("cmd required for spawn")
	}
	s, err := spawnPTY(req, conn)
	if err != nil {
		return nil, false, err
	}
	active = s
	return s, false, nil
}

func (s *ptySession) isExited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited
}

// spawnPTY opens the pty pair and starts the child with a controlling
// terminal (Setsid+Setctty). Pumping is started separately by start() so the
// caller can emit the status frame and bind the host conn first.
func spawnPTY(req *protocol.PTYRequest, conn net.Conn) (*ptySession, error) {
	master, slave, err := openPTY()
	if err != nil {
		return nil, err
	}
	rows, cols := req.Rows, req.Cols
	if rows <= 0 {
		rows = 24
	}
	if cols <= 0 {
		cols = 80
	}
	if err := unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ,
		&unix.Winsize{Row: uint16(rows), Col: uint16(cols)}); err != nil {
		master.Close()
		slave.Close()
		return nil, fmt.Errorf("set winsize: %w", err)
	}

	cmd := exec.Command(req.Cmd[0], req.Cmd[1:]...)
	if req.Cwd != "" {
		cmd.Dir = req.Cwd
	}
	if req.Env != nil {
		// Provider sends a COMPLETE environment (PATH, HOME, TERM, keys);
		// guests hold no credentials of their own by plan design.
		env := make([]string, 0, len(req.Env))
		for k, v := range req.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	// Own session + controlling tty on fd 0 (the slave): job control and
	// isatty(true) for the TUI. No SIGHUP path back into the agent.
	cmd.SysProcAttr = &unix.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		return nil, fmt.Errorf("start %v: %w", req.Cmd, err)
	}
	slave.Close() // parent keeps only the master
	s := &ptySession{cmd: cmd, master: master, conn: conn}
	return s, nil
}

// start launches the pumping goroutines. Called by the spawn path only after
// the status frame is written and the host conn is bound, so no output can be
// lost or reordered; the attach path joins an already-running session.
func (s *ptySession) start() { go s.supervise() }

// attach binds conn to the session and serves it until the conn dies, the
// session is rebound to a newer conn, or the child exits. If the child has
// already exited, the terminal exit frame is delivered immediately — a
// reconnect after completion sees the final state exactly once.
func (s *ptySession) attach(conn net.Conn) {
	s.mu.Lock()
	if s.exited {
		code, sent := s.exitCode, s.exitSent
		s.exitSent = true
		s.mu.Unlock()
		if !sent {
			writeExit(conn, code)
		}
		return
	}
	old := s.conn
	s.conn = conn
	s.mu.Unlock()
	if old != nil && old != conn {
		old.Close() // unblocks the previous attach loop's pumpStdin
	}
	s.pumpStdin(conn)

	// pumpStdin returned: conn died, was closed by a rebind, or the child
	// exited (supervise closed master → write fails). Decide by state.
	s.mu.Lock()
	exited := s.exited
	mine := s.conn == conn
	if s.conn == conn {
		s.conn = nil
	}
	s.mu.Unlock()
	if !exited && mine {
		log.Printf("pty host conn lost; child keeps running (attach to resume)")
	}
	// If exited, supervise already wrote the exit frame to this conn while
	// it was bound. If a rebind took over, the newer attach owns delivery.
}

// pumpStdin reads stdin frames from conn into the pty master until the conn
// dies or the master closes (child exit / teardown).
func (s *ptySession) pumpStdin(conn net.Conn) {
	r := bufio.NewReaderSize(conn, protocol.MaxPayload+protocol.HeaderLen)
	for {
		typ, payload, err := protocol.ReadFrame(r)
		if err != nil {
			return
		}
		if typ != protocol.FrameStdin {
			continue // no C→G control frames in v1; tolerate and skip
		}
		if _, err := s.master.Write(payload); err != nil {
			return
		}
	}
}

// pumpOutput reads the pty master and forwards output frames to whichever
// conn is bound; with no conn bound, output is dropped. Ends when the
// master closes (child exit or supervise teardown).
func (s *ptySession) pumpOutput() {
	buf := make([]byte, 16<<10)
	for {
		n, err := s.master.Read(buf)
		if n > 0 {
			s.mu.Lock()
			conn := s.conn
			s.mu.Unlock()
			if conn != nil {
				if werr := protocol.WriteFrame(conn, protocol.FrameOutput, buf[:n]); werr != nil {
					// Host conn died mid-stream: detach, child keeps running.
					s.mu.Lock()
					if s.conn == conn {
						s.conn = nil
					}
					s.mu.Unlock()
					conn.Close()
					log.Printf("pty host conn lost on output; child keeps running")
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// supervise waits for the child, drains what the pty still holds, publishes
// the terminal state, unbinds the registry slot, and delivers the exit frame
// to the bound conn (if any).
func (s *ptySession) supervise() {
	done := make(chan struct{})
	go func() { s.pumpOutput(); close(done) }()
	waitErr := s.cmd.Wait()
	code := 0
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	// The child's last write may still sit in the pty buffer: read it out to
	// the conn BEFORE publishing exit (closing the master first would discard
	// it — the fast-exit case: sh -c 'echo x'). A stray grandchild holding the
	// slave open can't stall us: bounded wait, then force the master closed.
	select {
	case <-done:
	case <-time.After(drainTimeout):
		s.master.Close()
		<-done
	}

	ptyMu.Lock()
	if active == s {
		active = nil
	}
	ptyMu.Unlock()

	s.mu.Lock()
	s.exited = true
	s.exitCode = code
	conn := s.conn
	s.conn = nil
	s.exitSent = conn != nil
	s.mu.Unlock()

	s.master.Close()
	if conn != nil {
		writeExit(conn, code)
		conn.Close()
	}
	log.Printf("pty exit code=%d", code)
}

// openPTY opens the classic /dev/ptmx → /dev/pts/N pair. O_NOCTTY on both
// opens keeps the AGENT from acquiring a controlling terminal; the CHILD
// takes the slave as its ctty via Setctty (fd 0).
func openPTY() (master, slave *os.File, err error) {
	mfd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w (devpts mounted?)", err)
	}
	n, err := unix.IoctlGetInt(mfd, unix.TIOCGPTN)
	if err != nil {
		unix.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCGPTN: %w", err)
	}
	// TIOCSPTLCK takes a POINTER to int (unlike TIOCSWINSZ-style value ioctls);
	// IoctlSetInt would pass 0 as an address → EFAULT.
	if err := unix.IoctlSetPointerInt(mfd, unix.TIOCSPTLCK, 0); err != nil {
		unix.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCSPTLCK: %w", err)
	}
	sfd, err := unix.Open(fmt.Sprintf("/dev/pts/%d", n), unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		unix.Close(mfd)
		return nil, nil, fmt.Errorf("open /dev/pts/%d: %w", n, err)
	}
	return os.NewFile(uintptr(mfd), "pty-master"), os.NewFile(uintptr(sfd), "pty-slave"), nil
}

func writeStatus(conn net.Conn, ok, attached bool, errMsg string) {
	b, _ := json.Marshal(protocol.StatusPayload{OK: ok, Attached: attached, Error: errMsg})
	if err := protocol.WriteFrame(conn, protocol.FrameStatus, b); err != nil {
		log.Printf("pty status write: %v", err)
	}
}

func writeExit(conn net.Conn, code int) {
	b, _ := json.Marshal(protocol.ExitPayload{Code: code})
	if err := protocol.WriteFrame(conn, protocol.FrameExit, b); err != nil {
		log.Printf("pty exit write: %v", err)
	}
}
