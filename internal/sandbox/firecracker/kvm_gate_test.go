//go:build linux

// kvm_gate_test.go — the P4 box gate: the REAL firecracker backend against a
// REAL microVM on a KVM host (barceloneta). Every other test in this package
// runs against the fake guest agent; this file is the opposite — real kernel,
// real vsock, real FC process tree. Gated by env so a plain
// `go test ./...` never boots a VM (plan P4: gates run on the box, one
// suite/VM at a time, sequential boots — the rootfs image is shared).
//
// Run on the KVM host:
//
//	MAQUINISTA_KVM_GATE=1 go test -run TestKVMGate -v ./internal/sandbox/firecracker
//
// Reproducibility (two full lifecycles in one binary):
//
//	MAQUINISTA_KVM_GATE=1 go test -run TestKVMGate -v -count=2 ./internal/sandbox/firecracker
//
// Harness-kill proof: MAQUINISTA_KVM_GATE_HOLDSECONDS holds the VM alive
// after the gates so an external `timeout -s TERM` can kill the test binary
// mid-session; TestMain tears every tracked VM down (Kill = SIGTERM→wait→
// SIGKILL, synchronous) and exits 99, and the driver script re-verifies with
// pgrep that no firecracker process survived. SIGKILL is NOT handled — a VM
// outliving a SIGKILLed host process is the designed adoption scenario
// (provider Attach docs; DB reconcile is P5+), so the gate covers TERM only.
//
// Env:
//
//	MAQUINISTA_KVM_GATE=1              enable the gate (absent ⇒ skip)
//	MAQUINISTA_KVM_GATE_ASSETS=dir     default ~/sandbox-assets
//	MAQUINISTA_KVM_GATE_RUNDIR=dir     default ~/sandbox-gate-run (plan gate 8: never /tmp)
//	MAQUINISTA_KVM_GATE_HOLDSECONDS=n  hold window for the abort run (default 0)
//
// The E2 gate (e2_gate_test.go, MAQUINISTA_E2_GATE=1) and the gitrelay proof
// (gitrelay_proof_test.go, MAQUINISTA_GITRELAY_PROOF=1) share this TestMain:
// setting any of the three env vars installs the signal handler, so
// `timeout -s TERM` against the test binary tears down ALL gates' tracked VMs.
package firecracker

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/egress"
	"github.com/maquinista-labs/maquinista/internal/monitor"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/vsockdial"
	"github.com/maquinista-labs/maquinista/internal/state"
)

// ---------------------------------------------------------------- harness

// gateLive tracks the instances this gate owns so a harness kill (TERM) can
// still honor the no-orphan rule: Kill is synchronous for provider-owned VMs
// (proc.Stop waits for the FC process to be reaped).
var gateLive struct {
	mu    sync.Mutex
	insts map[string]*Instance
}

func gateTrack(inst *Instance) {
	gateLive.mu.Lock()
	defer gateLive.mu.Unlock()
	if gateLive.insts == nil {
		gateLive.insts = make(map[string]*Instance)
	}
	gateLive.insts[inst.ID()] = inst
}

func gateUntrack(inst *Instance) {
	gateLive.mu.Lock()
	defer gateLive.mu.Unlock()
	delete(gateLive.insts, inst.ID())
}

func gateKillAll() {
	gateLive.mu.Lock()
	insts := gateLive.insts
	gateLive.insts = make(map[string]*Instance)
	gateLive.mu.Unlock()
	for id, inst := range insts {
		log.Printf("gate teardown: killing %s", id)
		inst.Kill()
	}
}

// TestMain gives the gate an orderly death path: `timeout -s TERM` against
// the test binary mid-session must not leave an FC process behind. Non-gate
// runs (unit tests) keep the stock behavior — no signal handler installed.
func TestMain(m *testing.M) {
	if os.Getenv("MAQUINISTA_KVM_GATE") != "" || os.Getenv("MAQUINISTA_E2_GATE") != "" || os.Getenv("MAQUINISTA_GITRELAY_PROOF") != "" || os.Getenv("MAQUINISTA_SIZING_GATE") != "" {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
		done := make(chan int, 1)
		go func() { done <- m.Run() }()
		select {
		case code := <-done:
			os.Exit(code)
		case s := <-ch:
			log.Printf("GATE harness killed by %v: tearing VMs down before exit", s)
			gateKillAll()
			log.Printf("GATE teardown done; exiting 99")
			os.Exit(99)
		}
	}
	os.Exit(m.Run())
}

func gateEnvOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// gateEnv is the COMPLETE guest child environment (the pty channel replaces
// the environment wholesale; guests hold no credentials of their own).
// PS1 is exported so the prompt assertion is deterministic.
func gateEnv() map[string]string {
	return map[string]string{
		"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME": "/root",
		"TERM": "xterm-256color",
		"PS1":  "gate$ ",
	}
}

// ---------------------------------------------------------------- the gate

func TestKVMGate(t *testing.T) {
	if os.Getenv("MAQUINISTA_KVM_GATE") == "" {
		t.Skip("P4 box gate: set MAQUINISTA_KVM_GATE=1 (boots real Firecracker microVMs; KVM host required)")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	assets := gateEnvOr("MAQUINISTA_KVM_GATE_ASSETS", filepath.Join(home, "sandbox-assets"))
	runBase := gateEnvOr("MAQUINISTA_KVM_GATE_RUNDIR", filepath.Join(home, "sandbox-gate-run"))
	hold, _ := strconv.Atoi(gateEnvOr("MAQUINISTA_KVM_GATE_HOLDSECONDS", "0"))

	cfg := DefaultConfig(assets, runBase) // 2 vCPU / 512 MiB / 60s boot — the P3 shape
	p := NewProvider(cfg, nil)            // nil ⇒ the real Firecracker launcher

	// Last-resort cleanup: even a failed gate must not leak a VM.
	t.Cleanup(func() {
		gateKillAll()
		if left := gateFCMatching(runBase); left != "" {
			t.Logf("cleanup: FC process still alive under %s: %s", runBase, left)
		}
	})

	var (
		inst  *Instance
		sink  *gateSink
		runID = fmt.Sprintf("r%d", time.Now().UnixNano())
	)

	// (a) BOOT: EnsureSession + Spawn with cwd /work; the PTY must answer and
	// show the prompt. Timing: Spawn→handle and Spawn→first command executed.
	t.Run("a_boot_pty_ready", func(t *testing.T) {
		t0 := time.Now()
		if err := p.EnsureSession("gate"); err != nil {
			t.Fatalf("EnsureSession: %v", err)
		}
		t.Logf("GATE ensure_session_ms=%d", time.Since(t0).Milliseconds())

		t0 = time.Now()
		h, err := p.Spawn("gate", "gate1", "/work", "sh -i", gateEnv())
		if err != nil {
			t.Fatalf("Spawn: %v\nserial tail: %s", err, gateSerialTail(filepath.Join(runBase, "gate1")))
		}
		bootMs := time.Since(t0).Milliseconds()
		inst = h.(*Instance)
		gateTrack(inst)
		t.Logf("GATE boot: spawn_ms=%d", bootMs)

		// PTY answers: type a marker command; the pane must show its OUTPUT
		// (the typed line reads READY_$((40+2)) — only the executed output can
		// contain READY_42, so the match cannot be the echo of the input).
		if err := inst.SendKeysWithDelay("echo READY_$((40+2))", 100); err != nil {
			t.Fatalf("SendKeysWithDelay: %v", err)
		}
		pane := gateWaitPane(t, inst, "READY_42", 10*time.Second)
		t.Logf("GATE boot: pty_ready_ms=%d (Spawn→first command executed)", time.Since(t0).Milliseconds())
		if !strings.Contains(pane, "gate$") {
			t.Fatalf("pane has no prompt (want PS1=gate$): tail %q", gateTail(pane, 400))
		}
		t.Logf("GATE boot: prompt ok, pane tail %q", gateTail(pane, 160))
	})

	// (b) PTY fidelity: raw escape sequences pass through uninterpreted;
	// Ctrl-C interrupts a blocked shell; the pty size is what was requested.
	t.Run("b_pty_fidelity", func(t *testing.T) {
		gateHasVM(t, inst)

		// Raw escape: printf emits REAL 0x1b bytes — the ring must carry them
		// (CapturePane(true) is the tmux capture-pane -e analog).
		if err := inst.SendKeysWithDelay(`printf '\033[1;31mR\033[0m\n'`, 100); err != nil {
			t.Fatalf("SendKeysWithDelay: %v", err)
		}
		raw := gateWaitPane(t, inst, "\x1b[1;31mR\x1b[0m", 5*time.Second)
		t.Logf("GATE pty escape: raw ESC[1;31mR ESC[0m present uninterpreted (pane %d bytes)", len(raw))
		clean, err := inst.CapturePane(false)
		if err != nil {
			t.Fatalf("CapturePane(stripped): %v", err)
		}
		if strings.Contains(clean, "\x1b[1;31m") {
			t.Fatalf("stripped pane still carries the escape sequence: %q", gateTail(clean, 200))
		}
		t.Log("GATE pty escape: stripped capture has no ESC sequence ✓")

		// Signal gate: block the shell on sleep 100, prove it is really
		// blocked (a second command produces no output), send raw \x03,
		// prove the shell executes again.
		if err := inst.SendKeysWithDelay("sleep 100", 100); err != nil {
			t.Fatalf("SendKeysWithDelay(sleep): %v", err)
		}
		time.Sleep(300 * time.Millisecond) // sleep is now the foreground job
		if err := inst.SendKeysWithDelay("echo PONG_$((30+3))", 50); err != nil {
			t.Fatalf("SendKeysWithDelay(pong): %v", err)
		}
		time.Sleep(1200 * time.Millisecond)
		if pane := gatePane(t, inst); strings.Contains(pane, "PONG_33") {
			t.Fatalf("shell answered while sleep 100 was running — Ctrl-C gate would be meaningless: %q", gateTail(pane, 300))
		}
		t.Log("GATE pty signal: shell confirmed blocked on sleep 100")
		if err := inst.SendKeys("\x03"); err != nil { // raw Ctrl-C
			t.Fatalf("SendKeys(Ctrl-C): %v", err)
		}
		time.Sleep(500 * time.Millisecond)
		if err := inst.SendKeysWithDelay("echo ALIVE_$((50+7))", 50); err != nil {
			t.Fatalf("SendKeysWithDelay(alive): %v", err)
		}
		gateWaitPane(t, inst, "ALIVE_57", 10*time.Second)
		t.Log("GATE pty signal: Ctrl-C (raw 0x03) interrupted sleep; shell executes again ✓")

		// Resize: v1 has no C→G resize frame (protocol doc) — the pty size is
		// fixed at spawn from PTYRequest.Rows/Cols (24x80). Gate: the size is
		// real inside the guest. A live-resize channel stays out of scope.
		if err := inst.SendKeysWithDelay("echo SIZE:$(stty size)", 50); err != nil {
			t.Fatalf("SendKeysWithDelay(stty): %v", err)
		}
		gateWaitPane(t, inst, "SIZE:24 80", 5*time.Second)
		t.Log("GATE pty resize: stty size = 24 80 (spawn size honored); live resize frame out of scope in v1")
	})

	// (c) TRANSCRIPT STREAM: write claude-format JSONL inside the guest,
	// follow the glob, mirror on disk via the PRODUCTION transcriptMirror,
	// and require byte identity guest⇄mirror with the header frame first.
	t.Run("c_transcript_stream", func(t *testing.T) {
		gateHasVM(t, inst)
		uds := inst.vmuxUDS()
		line1 := `{"type":"assistant","message":{"content":[{"type":"text","text":"gate-ok"}]}}`
		line2 := `{"type":"user","message":{"content":[{"type":"text","text":"second line"}]}}`
		t1want := []byte(line1 + "\n" + line2 + "\n")

		out := gateExec(t, uds, fmt.Sprintf("printf '%%s\\n' '%s' '%s' > /work/t1.jsonl", line1, line2))
		t.Logf("GATE transcript: guest /work/t1.jsonl written (%d bytes, exec out %q)", len(t1want), out)

		mirror, err := newTranscriptMirror(filepath.Join(runBase, "gate1", "transcript-gate-"+runID))
		if err != nil {
			t.Fatalf("mirror: %v", err)
		}
		sink = &gateSink{mirror: mirror, buf: make(map[string][]byte)}
		t0 := time.Now()
		if err := inst.TailTranscript("/work/*.jsonl", sink); err != nil {
			t.Fatalf("TailTranscript: %v", err)
		}
		gateWaitFor(t, 10*time.Second, "t1 header frame", func() bool { return sink.headerCount() >= 1 })
		t.Logf("GATE transcript: first header after %d ms", time.Since(t0).Milliseconds())
		gateWaitFor(t, 10*time.Second, "t1 fully mirrored", func() bool { return sink.bytesOf("/work/t1.jsonl") == len(t1want) })

		headers, badSeq := sink.snapshot()
		if badSeq {
			t.Fatal("follow stream carried data bytes BEFORE any header frame")
		}
		if len(headers) != 1 || headers[0] != "/work/t1.jsonl" {
			t.Fatalf("header frames = %v, want [/work/t1.jsonl]", headers)
		}
		got := gateReadMirror(filepath.Join(runBase, "gate1", "transcript-gate-"+runID, "t1.jsonl"))
		if !bytes.Equal(got, t1want) {
			t.Fatalf("mirror t1.jsonl = %d bytes %q, want byte-identical %q", len(got), got, t1want)
		}
		guestBytes := gateGuestFile(t, uds, "/work/t1.jsonl")
		if !bytes.Equal(guestBytes, got) {
			t.Fatalf("guest file (%d bytes) != mirror (%d bytes) — not byte-identical", len(guestBytes), len(got))
		}
		t.Logf("GATE transcript: header-before-data ✓; mirror==guest byte-identical, %d bytes ✓", len(got))
	})

	// (d) ROTATION: a newer file under the same glob must emit a SECOND
	// header frame and stream the new file from zero, byte-identical.
	t.Run("d_transcript_rotation", func(t *testing.T) {
		gateHasVM(t, inst)
		if sink == nil {
			t.Fatal("transcript phase did not produce a sink")
		}
		uds := inst.vmuxUDS()
		lineA := `{"type":"assistant","message":{"content":[{"type":"text","text":"rotated-ok"}]}}`
		lineB := `{"type":"user","message":{"content":[{"type":"text","text":"post rotation"}]}}`
		lineC := `{"type":"assistant","message":{"content":[{"type":"text","text":"third line, larger payload than t1"}]}}`
		t2want := []byte(lineA + "\n" + lineB + "\n" + lineC + "\n")

		gateExec(t, uds, fmt.Sprintf("printf '%%s\\n' '%s' '%s' '%s' > /work/t2.jsonl", lineA, lineB, lineC))
		t.Logf("GATE rotation: guest /work/t2.jsonl written (%d bytes, newer mtime)", len(t2want))
		gateWaitFor(t, 10*time.Second, "second header frame", func() bool { return sink.headerCount() >= 2 })
		gateWaitFor(t, 10*time.Second, "t2 fully mirrored", func() bool { return sink.bytesOf("/work/t2.jsonl") == len(t2want) })

		headers, badSeq := sink.snapshot()
		if badSeq {
			t.Fatal("follow stream carried data bytes BEFORE any header frame")
		}
		if len(headers) != 2 || headers[0] != "/work/t1.jsonl" || headers[1] != "/work/t2.jsonl" {
			t.Fatalf("header frames = %v, want [/work/t1.jsonl /work/t2.jsonl]", headers)
		}
		got2 := gateReadMirror(filepath.Join(runBase, "gate1", "transcript-gate-"+runID, "t2.jsonl"))
		if !bytes.Equal(got2, t2want) {
			t.Fatalf("mirror t2.jsonl = %d bytes %q, want byte-identical %q", len(got2), got2, t2want)
		}
		guest2 := gateGuestFile(t, uds, "/work/t2.jsonl")
		if !bytes.Equal(guest2, got2) {
			t.Fatalf("guest t2 (%d bytes) != mirror t2 (%d bytes)", len(guest2), len(got2))
		}
		// Rotation must not have corrupted file one: its mirror still matches.
		got1 := gateReadMirror(filepath.Join(runBase, "gate1", "transcript-gate-"+runID, "t1.jsonl"))
		if len(got1) != sink.bytesOf("/work/t1.jsonl") {
			t.Fatalf("t1 mirror changed across rotation: %d bytes on disk, %d streamed", len(got1), sink.bytesOf("/work/t1.jsonl"))
		}
		t.Logf("GATE rotation: second header ✓; mirror t2==guest byte-identical, %d bytes ✓; t1 mirror intact (%d bytes) ✓", len(got2), len(got1))
	})

	// Abort-run window: VM alive, transcript following, nothing pending.
	if hold > 0 {
		t.Logf("GATE hold window: %ds with VM alive (harness-kill run)", hold)
		time.Sleep(time.Duration(hold) * time.Second)
	}

	// (e) NO-ORPHAN: Kill must reap the FC process (≤5s), leave no live
	// api.sock / vsock muxer socket.
	t.Run("e_no_orphan_kill", func(t *testing.T) {
		gateHasVM(t, inst)
		if err := inst.Kill(); err != nil {
			t.Fatalf("Kill: %v", err)
		}
		gateUntrack(inst)
		inst = nil
		gateAssertNoFC(t, filepath.Join(runBase, "gate1"), 5*time.Second)
		t.Log("GATE kill: FC process gone ≤5s; api.sock and vmux.sock dead or absent ✓")
	})

	// (f) 3 spawn/kill cycles: no VM, CID or FC-process accumulation.
	t.Run("f_kill_cycles", func(t *testing.T) {
		for i := 1; i <= 3; i++ {
			id := fmt.Sprintf("gatec%d", i)
			t0 := time.Now()
			h, err := p.Spawn("gate", id, "/work", "sh -i", gateEnv())
			if err != nil {
				t.Fatalf("cycle %d spawn: %v\nserial tail: %s", i, err, gateSerialTail(filepath.Join(runBase, id)))
			}
			ci := h.(*Instance)
			gateTrack(ci)
			if err := ci.SendKeysWithDelay(fmt.Sprintf("echo CYCLE_OK_$((%d*11))", i), 100); err != nil {
				t.Fatalf("cycle %d sendkeys: %v", i, err)
			}
			gateWaitPane(t, ci, fmt.Sprintf("CYCLE_OK_%d", i*11), 10*time.Second)
			up := time.Since(t0).Milliseconds()
			cid := gateCID(filepath.Join(runBase, id))
			if err := ci.Kill(); err != nil {
				t.Fatalf("cycle %d kill: %v", i, err)
			}
			gateUntrack(ci)
			gateAssertNoFC(t, filepath.Join(runBase, id), 5*time.Second)
			t.Logf("GATE cycle %d: vm=%s cid=%s up+answered=%dms kill=clean ✓", i, id, cid, up)
		}
		if left := gateFCMatching(runBase); left != "" {
			t.Fatalf("FC processes alive under %s after 3 cycles: %s", runBase, left)
		}
		t.Log("GATE cycles: 3× spawn/kill, zero FC processes left under the gate run dir ✓")
	})

	// (g)+(h) EGRESS + PI-ZAI (P4-7, Otavio 03/12: pi instead of
	// claude/anthropic). A second provider with the egress factory wired:
	// git clone through the allowlisted CONNECT tunnel, a 403 + audit row
	// for a non-allowlisted host, Authorization injection for the
	// credentialed z.ai host, then a REAL pi session on z.ai GLM whose
	// transcript lands in the provider mirror and parses through VMSource
	// exactly the way the daemon will. Hermetic store: the fake egress
	// store carries the per-agent rules and captures audit rows; the
	// DB-backed store is unit-tested separately and wired in cmd_start.
	store := &fakeEgressStore{rules: []egress.Rule{
		{AgentID: "gate2", Host: "github.com", Scheme: "https"},
		{AgentID: "gate2", Host: "api.z.ai", Scheme: "https", CredentialRef: "ZAI"},
		{AgentID: "gate3", Host: "github.com", Scheme: "https"},
		{AgentID: "gate3", Host: "api.z.ai", Scheme: "https", CredentialRef: "ZAI"},
	}}
	p2 := NewProvider(cfg, nil)
	p2.Egress = func(agentID string) *egress.Proxy {
		// Same shape as cmd_start's egressFactory; the hermetic store is
		// the only delta. An agent with no rules gets nil → no proxy env.
		rules, rerr := store.RulesForAgent(context.Background(), agentID)
		if rerr != nil || len(rules) == 0 {
			return nil
		}
		return egress.NewProxy(agentID, store, egress.NewEnvCredentialSource(), log.New(io.Discard, "", 0))
	}

	// gateExecUp blocks until the guest agent answers the exec channel
	// (boot takes a couple of seconds; gateExec itself Fatals on dial
	// errors, so readiness is polled here first).
	gateExecUp := func(t *testing.T, uds string) {
		t.Helper()
		gateWaitFor(t, 30*time.Second, "guest exec channel", func() bool {
			conn, derr := vsockdial.DialUDS(uds, protocol.PortExec)
			if derr != nil {
				return false
			}
			conn.Close()
			return true
		})
	}

	t.Run("g_egress_clone_403_audit", func(t *testing.T) {
		env := gateEnv()
		env["RUNNER_TYPE"] = "generic"
		h2, serr := p2.Spawn("gate", "gate2", "/work", "", env)
		if serr != nil {
			t.Fatalf("gate2 spawn: %v\nserial tail: %s", serr, gateSerialTail(filepath.Join(runBase, "gate2")))
		}
		gi := h2.(*Instance)
		gateTrack(gi)
		uds := gi.vmuxUDS()
		gateExecUp(t, uds)

		// The proxy env lives on the PTY child only (the P3 exec channel
		// shows the guest-agent's own env), so drive the shell in the pane
		// and land results in /work files that exec can read back.
		send := func(cmdLine, marker string, within time.Duration) {
			t.Helper()
			if kerr := gi.SendKeysWithDelay(cmdLine, 100); kerr != nil {
				t.Fatalf("sendkeys %q: %v", cmdLine, kerr)
			}
			gateWaitPane(t, gi, marker, within)
		}

		// Proxy env reached the PTY child (output-only marker: the typed
		// command line can't contain the expanded value).
		send("echo PROXY=$HTTPS_PROXY", "PROXY=http://127.0.0.1:3128", 10*time.Second)

		// Non-allowlisted host: 403 fail-closed + an audit row. Fire via
		// the pane, poll the result file via exec — pane markers would
		// match the echoed command text, not the output.
		_ = gi.SendKeysWithDelay("curl --max-time 10 -s -o /dev/null -w '%{http_code}' http://example.com/ > /work/ex.code", 100)
		exCode := pollGuestCode(t, uds, "/work/ex.code", "403", 25*time.Second)
		if exCode != "403" {
			pane, _ := gi.CapturePane(true)
			t.Fatalf("example.com via proxy = %q, want 403; pane tail: %q", exCode, gateTail(pane, 300))
		}
		gateWaitFor(t, 5*time.Second, "audit row for example.com", func() bool {
			for _, a := range store.audit {
				if a.Host == "example.com" && a.Status == 403 && !a.Allowed {
					return true
				}
			}
			return false
		})

		// Allowlisted CONNECT tunnel: git clone works end to end.
		_ = gi.SendKeysWithDelay("git clone --depth 1 https://github.com/octocat/Hello-World /work/hw", 100)
		cloneOK := false
		cloneDeadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(cloneDeadline) {
			if _, ok := gateTryFile(uds, "/work/hw/.git/HEAD"); ok {
				cloneOK = true
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !cloneOK {
			pane, _ := gi.CapturePane(true)
			t.Fatalf("git clone via CONNECT tunnel never landed; pane tail: %q", gateTail(pane, 300))
		}

		// Credentialed host: the proxy replaces the guest placeholder with
		// the real key host-side. A 401 would mean the placeholder leaked.
		if cred := os.Getenv("MAQUINISTA_EGRESS_CRED_ZAI"); cred != "" {
			_ = gi.SendKeysWithDelay("curl --max-time 15 -s -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' -d '{}' http://api.z.ai/api/coding/paas/v4/chat/completions > /work/zai.code", 100)
			code := pollGuestCode(t, uds, "/work/zai.code", "!401", 30*time.Second)
			if code == "401" || code == "" || code == "000" {
				t.Fatalf("z.ai credentialed call failed (http %q) — Authorization injection broken", code)
			}
			t.Logf("GATE egress: z.ai accepted the injected credential (http %s — body rejected, auth fine)", code)
		} else {
			t.Log("z.ai leg skipped: MAQUINISTA_EGRESS_CRED_ZAI not set in gate env")
		}

		_ = gi.Kill()
		gateUntrack(gi)
		gateAssertNoFC(t, filepath.Join(runBase, "gate2"), 5*time.Second)
		t.Logf("GATE egress: proxy env in PTY ✓; example.com 403 + audit ✓ (%d audit rows); git clone via CONNECT ✓; kill clean", len(store.audit))
	})

	t.Run("h_pi_zai_transcript", func(t *testing.T) {
		if os.Getenv("MAQUINISTA_EGRESS_CRED_ZAI") == "" {
			t.Skip("P4-7 pi leg needs MAQUINISTA_EGRESS_CRED_ZAI (real z.ai key) in the gate env")
		}
		env := gateEnv()
		env["RUNNER_TYPE"] = "pi" // profile: pi binary + placeholder key + transcript glob
		h3, serr := p2.Spawn("gate", "gate3", "/work", "", env)
		if serr != nil {
			t.Fatalf("gate3 spawn: %v\nserial tail: %s", serr, gateSerialTail(filepath.Join(runBase, "gate3")))
		}
		gi := h3.(*Instance)
		gateTrack(gi)
		uds := gi.vmuxUDS()
		gateExecUp(t, uds)

		// Health check first: pi + node + the baked openrouter config must load
		// non-interactively (any breakage shows here, not as a silent
		// mirror timeout).
		ver := gateExec(t, uds, "pi --version 2>&1 | head -1")
		t.Logf("pi --version: %q", gateTail(strings.TrimSpace(ver), 80))

		// Readiness signal: the pi footer shows the model from the baked
		// settings.json. Type only after it paints — keys sent during the
		// TUI's terminal setup are swallowed.
		gateWaitPane(t, gi, "deepseek-v4.1-flash", 30*time.Second)
		time.Sleep(1 * time.Second)
		if kerr := gi.SendKeysWithDelay("responda exatamente: PI_ZAI_GATE_OK", 60); kerr != nil {
			t.Fatalf("sendkeys: %v", kerr)
		}
		// Confirm the text landed in the input (TUIs can eat early keys —
		// retry once, then fail with the pane).
		typed := func() bool {
			pane, _ := gi.CapturePane(true)
			return strings.Contains(pane, "PI_ZAI_GATE_OK")
		}
		dl := time.Now().Add(6 * time.Second)
		for !typed() && time.Now().Before(dl) {
			time.Sleep(300 * time.Millisecond)
		}
		if !typed() {
			_ = gi.SendKeysWithDelay("responda exatamente: PI_ZAI_GATE_OK", 60)
			dl = time.Now().Add(6 * time.Second)
			for !typed() && time.Now().Before(dl) {
				time.Sleep(300 * time.Millisecond)
			}
		}
		if !typed() {
			pane, _ := gi.CapturePane(true)
			t.Fatalf("typed text never showed in the pi input; pane tail: %q", gateTail(pane, 400))
		}
		// Explicit submit: a fast char burst may end in bracketed-paste
		// mode (?2026) — a clean CR after it closes the input. This is the
		// exact MAQ-342 seam the sidecar retries through (Submit = bare CR,
		// no empty paste framing); the mirror growth below proves the first
		// submit started a real turn.
		time.Sleep(300 * time.Millisecond)
		if kerr := gi.Submit(); kerr != nil {
			t.Fatalf("submit CR: %v", kerr)
		}

		// Ground truth inside the guest: pi creates the session file on
		// submit (proved on the box — placeholder key → 401 + session file
		// even on auth failure). No file ⇒ the submit never landed.
		sessOK := false
		sessDeadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(sessDeadline) {
			if b, ok := gateTryExec(uds, "ls /root/.pi/agent/sessions/*/*.jsonl 2>/dev/null | head -1"); ok && strings.TrimSpace(string(b)) != "" {
				t.Logf("GATE pi: guest session file: %s", strings.TrimSpace(string(b)))
				sessOK = true
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !sessOK {
			pane, _ := gi.CapturePane(true)
			t.Fatalf("pi session file never appeared in the guest (submit failed); pane tail: %q", gateTail(pane, 500))
		}

		// pi writes the session under ~/.pi/agent/sessions in the guest;
		// the provider mirror lands it at <runBase>/gate3/transcript. On
		// timeout, dump the pane — a crashed pi shows there.
		mirrorDir := filepath.Join(runBase, "gate3", "transcript")
		mirrorUp := func() bool {
			es, rerr := os.ReadDir(mirrorDir)
			return rerr == nil && len(es) > 0
		}
		mirrorDeadline := time.Now().Add(45 * time.Second)
		for !mirrorUp() {
			if time.Now().After(mirrorDeadline) {
				pane, _ := gi.CapturePane(true)
				t.Fatalf("pi mirror never appeared; pane tail: %q", gateTail(pane, 600))
			}
			time.Sleep(200 * time.Millisecond)
		}

		// Parse through VMSource exactly like the daemon does (pi-format
		// sniff + parsePiLine), polling until the answer arrives.
		vms := monitor.NewVMSource(runBase, state.NewMonitorState())
		sess := monitor.ActiveSession{Key: "vm:gate3", WindowID: "gate3"}
		var got string
		var off int64
		gateWaitFor(t, 180*time.Second, "pi/z.ai assistant answer", func() bool {
			entries, newOff, rerr := vms.ReadNewEntries(sess, off)
			if rerr != nil {
				return false
			}
			off = newOff
			for _, e := range entries {
				if e.Role == "assistant" && strings.Contains(e.Text, "PI_ZAI_GATE_OK") {
					got = e.Text
					return true
				}
			}
			return false
		})
		t.Logf("GATE pi-zai: real GLM-5.3-Flash answer through the egress proxy ✓: %q", gateTail(got, 120))

		_ = gi.Kill()
		gateUntrack(gi)
		gateAssertNoFC(t, filepath.Join(runBase, "gate3"), 5*time.Second)
	})
}

// ---------------------------------------------------------------- helpers

// gateHasVM guards the phases that need the instance from phase (a).
func gateHasVM(t *testing.T, inst *Instance) {
	t.Helper()
	if inst == nil {
		t.Fatal("boot phase did not produce an instance")
	}
	if !inst.alive() {
		t.Fatal("instance already dead")
	}
}

func gatePane(t *testing.T, inst *Instance) string {
	t.Helper()
	s, err := inst.CapturePane(true)
	if err != nil {
		t.Fatalf("CapturePane: %v", err)
	}
	return s
}

// gateWaitPane polls the RAW pane until want appears (or fails with the
// pane tail plus the guest serial log for diagnosis).
func gateWaitPane(t *testing.T, inst *Instance, want string, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		s := gatePane(t, inst)
		if strings.Contains(s, want) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane never showed %q within %v; pane tail: %q; serial tail: %s",
				want, within, gateTail(s, 400), gateSerialTail(inst.runDir))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func gateTail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func gateWaitFor(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out (%v) waiting for %s", within, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// gateExec runs one command in the guest over the frozen P3 exec channel
// (port 5001): deterministic, no PTY echo to pollute assertions. Requires
// the __EXIT__:0 marker and returns the merged output before it.
func gateExec(t *testing.T, uds, cmd string) string {
	t.Helper()
	conn, err := vsockdial.DialUDS(uds, protocol.PortExec)
	if err != nil {
		t.Fatalf("exec dial (%s): %v", cmd, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := fmt.Fprintf(conn, "%s\n", cmd); err != nil {
		t.Fatalf("exec write (%s): %v", cmd, err)
	}
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 2048)
	for {
		n, rerr := conn.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if i := lastExitMarker(buf); i >= 0 {
				if string(buf[i:]) != "__EXIT__:0\n" {
					t.Fatalf("exec (%s): %q", cmd, string(buf[i:]))
				}
				return string(buf[:i])
			}
		}
		if rerr != nil {
			t.Fatalf("exec (%s): read: %v", cmd, rerr)
		}
	}
}

// gateGuestFile reads a guest file via base64 over the exec channel — the
// independent reference the mirror is compared against.
func gateGuestFile(t *testing.T, uds, path string) []byte {
	t.Helper()
	out := gateExec(t, uds, "base64 "+path)
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, out)
	b, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		t.Fatalf("base64 decode %s: %v (out %q)", path, err, gateTail(out, 120))
	}
	return b
}

// gateTryExec runs one command on the guest exec channel, tolerating
// dial/exit failures — for polling (gateExec Fatals, killing poll loops).
func gateTryExec(uds, cmd string) ([]byte, bool) {
	conn, err := vsockdial.DialUDS(uds, protocol.PortExec)
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(conn, "%s\n", cmd); err != nil {
		return nil, false
	}
	buf := make([]byte, 0, 256)
	tmp := make([]byte, 256)
	for {
		n, rerr := conn.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if i := lastExitMarker(buf); i >= 0 {
				if string(buf[i:]) != "__EXIT__:0\n" {
					return nil, false
				}
				return buf[:i], true
			}
		}
		if rerr != nil {
			return nil, false
		}
	}
}

// gateTryFile reads a guest file via exec, tolerating absence/errors — for
// polling (gateGuestFile Fatals, which kills a poll loop).
func gateTryFile(uds, path string) ([]byte, bool) {
	return gateTryExec(uds, "cat "+path)
}

// pollGuestCode polls a guest status-code file until it holds want (or,
// with want=="!401", any non-empty code other than 401/000), returning the
// last value seen when the deadline passes.
func pollGuestCode(t *testing.T, uds, path, want string, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	var last string
	for time.Now().Before(deadline) {
		if b, ok := gateTryFile(uds, path); ok {
			last = strings.TrimSpace(string(b))
			if want == "!401" && last != "" && last != "000" && last != "401" {
				return last
			}
			if want != "!401" && last == want {
				return last
			}
		}
		time.Sleep(400 * time.Millisecond)
	}
	return last
}

func gateReadMirror(path string) []byte {
	b, err := os.ReadFile(path)
	if err != nil {
		log.Printf("GATE read mirror %s: %v", path, err)
		return nil
	}
	return b
}

// gateFCMatching lists host FC processes whose cmdline mentions dir. The
// match requires the real FC process shape — a firecracker-v* binary invoked
// with --api-sock/--config-file — because the bare "firecracker" substring
// false-positives on the harness itself (P3 pitfall: the driver/test-binary
// path may contain "firecracker"; pgrep matches any process whose cmdline
// carries the pattern, and the E2 driver runs firecracker-e2.test from
// inside the run dir). pgrep exit 1 = no match = clean.
func gateFCMatching(dir string) string {
	out, err := exec.Command("pgrep", "-fa", "firecracker-v.+(--api-sock|--config-file)").Output()
	if err != nil {
		return "" // none (exit 1) or pgrep missing — sockets are checked separately
	}
	var hits []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" && strings.Contains(line, dir) {
			hits = append(hits, line)
		}
	}
	return strings.Join(hits, "; ")
}

// gateAssertNoFC: (i) no FC process for that VM within the window;
// (ii) api.sock not alive; (iii) vsock muxer socket not alive. A socket file
// left on disk by a dead process is fine — what must not exist is something
// that still ACCEPTS connections.
func gateAssertNoFC(t *testing.T, dir string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		left := gateFCMatching(dir)
		if left == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("FC process still alive for %s after %v: %s", dir, within, left)
		}
		time.Sleep(200 * time.Millisecond)
	}
	gateSockDead(t, filepath.Join(dir, "api.sock"))
	gateSockDead(t, filepath.Join(dir, "vmux.sock"))
}

func gateSockDead(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		return // absent — cleanest outcome
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		conn.Close()
		t.Fatalf("socket %s still accepts connections — live process behind it", path)
	}
}

// gateCID extracts the guest_cid the launcher wrote into config.json (evidence
// for the no-CID-leak claim: cycles must show distinct, increasing CIDs).
func gateCID(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return "?"
	}
	i := strings.Index(string(b), `"guest_cid":`)
	if i < 0 {
		return "?"
	}
	s := string(b)[i+len(`"guest_cid":`):]
	if j := strings.IndexAny(s, ",}"); j >= 0 {
		s = s[:j]
	}
	return strings.TrimSpace(s)
}

// gateSerialTail is a diagnosis aid for boot failures.
func gateSerialTail(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "serial.log"))
	if err != nil {
		return "(no serial.log)"
	}
	s := string(b)
	if len(s) > 600 {
		s = s[len(s)-600:]
	}
	return s
}

// ---------------------------------------------------------------- sink

// gateSink records the follow stream (header order, per-file bytes in memory
// for assertions, data-before-header violations) and passes every frame
// through the PRODUCTION transcriptMirror so the disk mirror is written by
// exactly the code path production uses.
type gateSink struct {
	mirror *transcriptMirror

	mu      sync.Mutex
	headers []string
	cur     string
	buf     map[string][]byte
	badSeq  bool
}

func (s *gateSink) StartFile(guestPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headers = append(s.headers, guestPath)
	s.cur = guestPath
	s.mirror.StartFile(guestPath)
}

func (s *gateSink) Append(chunk []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == "" {
		s.badSeq = true
		return
	}
	s.buf[s.cur] = append(s.buf[s.cur], chunk...)
	s.mirror.Append(chunk)
}

// Close implements io.Closer (TailTranscript flushes the mirror on stream end).
func (s *gateSink) Close() error { return s.mirror.Close() }

func (s *gateSink) headerCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.headers)
}

func (s *gateSink) bytesOf(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.buf[path])
}

func (s *gateSink) snapshot() (headers []string, badSeq bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.headers...), s.badSeq
}
