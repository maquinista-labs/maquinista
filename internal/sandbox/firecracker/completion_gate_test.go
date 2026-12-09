//go:build linux

// completion_gate_test.go — the MAQ-303 box gate: a REAL Firecracker VM's
// `maquinista-done` verb — vsockdone dialing AF_VSOCK CID 2 port 5005
// through the FC muxer — flips a REAL task row to 'review' through the
// guarded done transition. This is the guest→host completion channel
// end-to-end: guest shim → vsockdone → vsock → FC muxer → host listener →
// internal/completion → db.MarkDone.
//
// Shares TestMain (kvm_gate_test.go) with the P4/E2 gates: MAQUINISTA_KVM_GATE=1
// enables it, teardown-on-TERM included, one VM at a time.
//
// Run on the KVM host (boots ONE real microVM; needs Docker for the
// disposable migrated Postgres the handler transitions against):
//
//	MAQUINISTA_KVM_GATE=1 go test -run TestKVMGateCompletion -v ./internal/sandbox/firecracker
//
// Env:
//
//	MAQUINISTA_KVM_GATE=1            enable (absent ⇒ skip)
//	MAQUINISTA_KVM_GATE_ASSETS=dir   base assets (default ~/sandbox-assets);
//	                                 the gate derives a PROOF-LOCAL assets dir
//	                                 from it — the base image is never touched
//	                                 (a running e2e daemon may be booting VMs
//	                                 from it concurrently)
//	MAQUINISTA_KVM_GATE_RUNDIR=dir   default ~/sandbox-gate-run (never /tmp)
//
// Guest rootfs note: production images get /usr/bin/vsockdone + the
// maquinista-done shim from mkrootfs.sh (this PR). The gate does NOT
// require a rebuilt image — it injects both into a COPY of the base rootfs
// via debugfs (the ADR-0021 "pre-boot debugfs into disk.img" mechanism),
// so the proof runs against today's assets. Mode is set with set_inode_field
// and verified before boot.
package firecracker

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/completion"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

// gateExec (kvm_gate_test.go) runs one command in the guest over the
// frozen P3 exec channel and returns the output before __EXIT__:0 (a
// non-zero guest exit fails the test — every verb call here expects 0).

// injectCompletionVerb copies the base rootfs into a proof-local assets dir
// and debugfs-injects /usr/bin/vsockdone + /usr/bin/maquinista-done. The
// base image is NEVER opened for write.
func injectCompletionVerb(t *testing.T, baseAssets string) string {
	t.Helper()
	vsockdoneBin := filepath.Join(t.TempDir(), "vsockdone")
	build := exec.Command("go", "build", "-o", vsockdoneBin, "./cmd/vsockdone")
	build.Dir = moduleRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/vsockdone: %v: %s", err, out)
	}

	assetsDir := filepath.Join(t.TempDir(), "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatalf("assets dir: %v", err)
	}
	img := filepath.Join(assetsDir, "rootfs.img")
	cp := exec.Command("cp", "--sparse=always",
		filepath.Join(baseAssets, "rootfs.img"), img)
	if out, err := cp.CombinedOutput(); err != nil {
		t.Fatalf("rootfs copy: %v: %s", err, out)
	}
	// The base image carries needs_recovery (it was last written by a
	// running system): its journal replays on the guest's mount and
	// ROLLS BACK any debugfs injection done before the replay — live-found
	// on the box (inodes came up 'deleted inode referenced' / 'checksum
	// invalid' after a clean-looking debugfs write). e2fsck -f replays and
	// clears the journal first, so the injection lands on a quiet image.
	fsck := exec.Command(e2fsckBin(t), "-f", "-y", img)
	if out, err := fsck.CombinedOutput(); err != nil {
		t.Fatalf("e2fsck -f (journal clear before injection): %v: %s", err, out)
	}
	// The launcher globs the FC binary and kernel in AssetsDir: symlink
	// them in (never written by the gate — the base stays untouched; a
	// hardlink would be cross-device from /tmp). The launcher executes
	// through the link and only reads the kernel, so symlink semantics
	// are exactly the shared-base semantics.
	for _, pattern := range []string{"firecracker-v*-x86_64", "vmlinux-*"} {
		matches, err := filepath.Glob(filepath.Join(baseAssets, pattern))
		if err != nil || len(matches) == 0 {
			t.Fatalf("base assets missing %s: %v", pattern, err)
		}
		src := matches[len(matches)-1] // the launcher takes the sort-max too
		if err := os.Symlink(src, filepath.Join(assetsDir, filepath.Base(src))); err != nil {
			t.Fatalf("link %s: %v", src, err)
		}
	}

	debugfs := debugfsBin(t)
	shim := filepath.Join(t.TempDir(), "maquinista-done")
	if err := os.WriteFile(shim, []byte(`#!/bin/sh
# Guest completion verb (MAQ-303): wraps vsockdone — no DB in the guest.
exec /usr/bin/vsockdone "$@"
`), 0o755); err != nil {
		t.Fatalf("shim write: %v", err)
	}
	for _, inj := range [][2]string{
		{vsockdoneBin, "usr/bin/vsockdone"},
		{shim, "usr/bin/maquinista-done"},
	} {
		write := exec.Command(debugfs, "-w", "-R",
			fmt.Sprintf("write %s %s", inj[0], inj[1]), img)
		if out, err := write.CombinedOutput(); err != nil {
			t.Fatalf("debugfs write %s: %v: %s", inj[1], err, out)
		}
		mode := exec.Command(debugfs, "-w", "-R",
			fmt.Sprintf("sif %s mode 0100755", inj[1]), img)
		if out, err := mode.CombinedOutput(); err != nil {
			t.Fatalf("debugfs sif %s: %v: %s", inj[1], err, out)
		}
		stat := exec.Command(debugfs, "-R", fmt.Sprintf("stat %s", inj[1]), img)
		out, err := stat.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "Mode:  0755") {
			t.Fatalf("mode verify %s: %v: %s", inj[1], err, out)
		}
		log.Printf("GATE completion: injected %s into proof rootfs (mode 755 verified)", inj[1])
	}
	return assetsDir
}

// debugfsBin locates debugfs (e2fsprogs): on PATH, else the sbin default —
// barceloneta's operator PATH does not carry /usr/sbin.
func debugfsBin(t *testing.T) string {
	t.Helper()
	return sbinTool(t, "debugfs")
}

// e2fsckBin locates e2fsck (same e2fsprogs package).
func e2fsckBin(t *testing.T) string {
	t.Helper()
	return sbinTool(t, "e2fsck")
}

// sbinTool resolves a tool from PATH or the well-known sbin locations.
func sbinTool(t *testing.T, name string) string {
	t.Helper()
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, p := range []string{"/usr/sbin/" + name, "/sbin/" + name} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Fatalf("%s not found (e2fsprogs required for the proof-rootfs injection)", name)
	return ""
}

// moduleRoot walks up from the package dir to the dir containing go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above test dir")
		}
		dir = parent
	}
}

func TestKVMGateCompletion(t *testing.T) {
	if os.Getenv("MAQUINISTA_KVM_GATE") == "" {
		t.Skip("MAQ-303 box gate: set MAQUINISTA_KVM_GATE=1 (boots one real Firecracker microVM; KVM + Docker required)")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	baseAssets := gateEnvOr("MAQUINISTA_KVM_GATE_ASSETS", filepath.Join(home, "sandbox-assets"))
	runBase := gateEnvOr("MAQUINISTA_KVM_GATE_RUNDIR", filepath.Join(home, "sandbox-gate-run"))

	// ── The state the verb completes against: a disposable, FULLY migrated
	// Postgres (dbtest.PgContainer). NOT the e2e DB: maquinista_e2e predates
	// the MAQ-320 schema (no task_outbox, no migrations table) and is owned
	// by the still-running p4e2e daemon — migrating it out from under that
	// binary is off-limits. The container is the migrated equivalent; the
	// channel under proof (guest→vsock→listener→handler) is identical.
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	ctx := context.Background()

	agentID := fmt.Sprintf("maq303proof%d", time.Now().UnixNano())
	taskID := "maq303-proof-" + fmt.Sprintf("%d", time.Now().UnixNano())
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}
	mustExec(`INSERT INTO tasks (id, title, status, claimed_by, metadata, worktree_path)
		VALUES ($1, '[MAQ-303] box proof task', 'claimed', $2, '{"ticket_issue_id":"linear-proof-1"}', '')`,
		taskID, "@"+agentID)
	mustExec(`INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type)
		VALUES ($1, 'gate', $1, 'working', 'implementor', 'pi')`, agentID)
	t.Logf("GATE completion: seeded task %s claimed by @%s", taskID, agentID)

	// ── Provider with the REAL sink wiring the daemon uses (cmd_start:
	// p.Completion = completion.NewHandler(pool).HandleLine).
	assets := injectCompletionVerb(t, baseAssets)
	cfg := DefaultConfig(assets, runBase)
	p := NewProvider(cfg, nil)
	p.Completion = completion.NewHandler(pool).HandleLine

	t.Cleanup(func() {
		gateKillAll()
	})

	var uds string
	t.Run("boot_with_completion_listener", func(t *testing.T) {
		if err := p.EnsureSession("gate"); err != nil {
			t.Fatalf("EnsureSession: %v", err)
		}
		t0 := time.Now()
		h, err := p.Spawn("gate", agentID, "/work", "sh -i", gateEnv())
		if err != nil {
			t.Fatalf("Spawn: %v\nserial tail: %s", err, gateSerialTail(filepath.Join(runBase, agentID)))
		}
		inst := h.(*Instance)
		gateTrack(inst)
		uds = filepath.Join(runBase, agentID, "vmux.sock")
		t.Logf("GATE completion: VM up in %dms, muxer at %s", time.Since(t0).Milliseconds(), uds)
		if _, err := os.Stat(uds + "_5005"); err != nil {
			t.Fatalf("completion listener socket %s_5005 missing: %v", uds, err)
		}
		t.Log("GATE completion: host listener socket <uds>_5005 present ✓")
	})

	t.Run("guest_verb_signals_done_task_reaches_review", func(t *testing.T) {
		t0 := time.Now()
		// THE gate: the real verb, inside the real guest, over real vsock.
		proof := "proof: MAQ-303 box gate — done signaled from inside a firecracker VM via vsock port 5005"
		out := gateExec(t, uds,
			fmt.Sprintf("/usr/bin/maquinista-done %s %q", taskID, proof))
		verbMs := time.Since(t0).Milliseconds()
		var ack protocol.DoneAck
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &ack); err != nil {
			t.Fatalf("ack parse (%q): %v", out, err)
		}
		if !ack.OK || ack.Duplicate || ack.Status != "review" {
			t.Fatalf("ack = %+v, want ok fresh review", ack)
		}
		t.Logf("GATE completion: verb round trip %dms, ack ok status=review ✓", verbMs)

		// The guarded transition's durable effects.
		var status string
		var claimedBy *string
		if err := pool.QueryRow(ctx,
			`SELECT status, claimed_by FROM tasks WHERE id=$1`, taskID).
			Scan(&status, &claimedBy); err != nil {
			t.Fatalf("task read: %v", err)
		}
		if status != "review" || claimedBy != nil {
			t.Fatalf("task = (%s, %v), want (review, NULL)", status, claimedBy)
		}
		var content string
		if err := pool.QueryRow(ctx, `
			SELECT content FROM task_context
			WHERE task_id=$1 AND kind='result' ORDER BY created_at DESC LIMIT 1`, taskID).
			Scan(&content); err != nil {
			t.Fatalf("result row: %v", err)
		}
		if !strings.Contains(content, proof) {
			t.Fatalf("result row = %q, want the proof carried", content)
		}
		t.Log("GATE completion: task review + claim released + proof row green ✓")
	})

	t.Run("guest_verb_retry_is_duplicate", func(t *testing.T) {
		// Same seq (the wrapper defaults to 1): a lost-ack retry must be
		// answered duplicate with NO second transition.
		out := gateExec(t, uds,
			fmt.Sprintf("/usr/bin/maquinista-done %s %q", taskID, "retry same seq"))
		var ack protocol.DoneAck
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &ack); err != nil {
			t.Fatalf("ack parse (%q): %v", out, err)
		}
		if !ack.OK || !ack.Duplicate {
			t.Fatalf("ack = %+v, want ok duplicate", ack)
		}
		var n int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM task_context WHERE task_id=$1 AND kind='result'`, taskID).
			Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 1 {
			t.Fatalf("result rows = %d, want 1 (exactly-once held on the box)", n)
		}
		t.Log("GATE completion: retry answered duplicate, exactly-once held ✓")
	})

	t.Run("guest_verb_pr_create_queues_intent", func(t *testing.T) {
		out := gateExec(t, uds,
			fmt.Sprintf("/usr/bin/maquinista-done --pr-create --title %q %s",
				"[MAQ-303] box proof PR", taskID))
		var ack protocol.DoneAck
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &ack); err != nil {
			t.Fatalf("ack parse (%q): %v", out, err)
		}
		if !ack.OK || ack.PR != "" {
			t.Fatalf("ack = %+v, want ok queued (pr empty — drainer owns gh)", ack)
		}
		var kind, status string
		if err := pool.QueryRow(ctx, `
			SELECT kind, status FROM task_outbox WHERE task_id=$1`, taskID).
			Scan(&kind, &status); err != nil {
			t.Fatalf("intent row: %v", err)
		}
		if kind != "guest_open_pr" || status != "pending" {
			t.Fatalf("intent = (%s, %s), want (guest_open_pr, pending)", kind, status)
		}
		t.Log("GATE completion: pr_create queued durable guest_open_pr intent ✓")
	})
}
