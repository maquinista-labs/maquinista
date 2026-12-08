//go:build linux

// e2_gate_test.go — the E2 box gate (MAQ-300): the per-VM disk copy
// (launcher.materializeDisk, PRs #87/#88) under CONCURRENT cold boots, on a
// real Firecracker host. The KVM gate (kvm_gate_test.go) boots one VM at a
// time — "sequential boots: the rootfs image is shared" was exactly the
// assumption the per-VM disk fix retired, so the sequential gate could never
// challenge the new one. This gate does: N kernels journal-replaying one
// shared ext4 was the original failure (second mount saw mid-replay
// metadata, `/bin/sh` resolved to garbage, every guest exec ENOENT'd) and
// the fix gives each boot its own sparse copy — here we prove it holds when
// two boots race the same base image, and that a crashed previous run (stale
// disk.img / config.json / serial.log / sockets) cannot poison the next boot.
//
// Gates (Linear MAQ-300):
//
//	E2.1  two cold boots CONCURRENTLY — each VM's config.json (the config
//	      FC actually booted, not what we hoped) names a DISTINCT disk.img
//	      under its own run dir, never the shared base rootfs; both images
//	      on disk while both VMs are up; guest CIDs distinct
//	E2.2  no `Device or resource busy` anywhere — neither serial console
//	      carries the shared-rootfs symptom (nor ext4 errors / panic)
//	E2.3  both VMs answer the exec channel WHILE BOTH ARE UP — concurrent
//	      exec roundtrips, output-only markers (the typed line cannot
//	      contain the expansion)
//	E2.4  ORPHAN_CHECK=clean after teardown — both FC processes reaped,
//	      api.sock / vmux.sock dead or absent, nothing alive under the run
//	      base
//	E2.5  stale run-dir recovery — a previous crash leaves a garbage
//	      disk.img, stale config.json/serial.log, a dead api.sock file and
//	      a LIVE vmux.sock listener; the next boot must remove/replace the
//	      stale img (marker gone, size == base), rewrite the config, boot
//	      to a working exec channel, and tear down clean
//
// Run on the KVM host (boots TWO real microVMs; ~2×512 MiB RAM, ~2×1 GiB
// sparse disk):
//
//	MAQUINISTA_E2_GATE=1 go test -run TestE2ConcurrentBoot -v ./internal/sandbox/firecracker
//
// or scripts/sandbox-e2-gate.sh, which builds the test binary and wraps it
// in `timeout -s TERM` — TestMain (kvm_gate_test.go, shared) tears every
// tracked VM down on TERM.
//
// Env:
//
//	MAQUINISTA_E2_GATE=1            enable the gate (absent ⇒ skip)
//	MAQUINISTA_KVM_GATE_ASSETS=dir  default ~/sandbox-assets
//	MAQUINISTA_E2_GATE_RUNDIR=dir   default ~/sandbox-e2-run (plan gate 8: never /tmp)
package firecracker

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/vsockdial"
)

// e2StaleMarker plants identifiable garbage in the stale disk.img; after a
// healthy boot the marker must be gone from the replaced image.
const e2StaleMarker = "MAQ300-STALE-DISK-7f33f8aa"

// e2BusyPatterns: what a boot sharing one rootfs (or booting garbage) looks
// like on the serial console. None of these may appear in a passing gate.
var e2BusyPatterns = []string{
	"Device or resource busy", // two kernels mounting/replaying one ext4
	"EXT4-fs error",           // mid-replay metadata corruption
	"Kernel panic",            // rootfs never mounted; nothing to exec into
}

func TestE2ConcurrentBoot(t *testing.T) {
	if os.Getenv("MAQUINISTA_E2_GATE") == "" {
		t.Skip("E2 box gate: set MAQUINISTA_E2_GATE=1 (boots two real Firecracker microVMs concurrently; KVM host required)")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	assets := gateEnvOr("MAQUINISTA_KVM_GATE_ASSETS", filepath.Join(home, "sandbox-assets"))
	runBase := gateEnvOr("MAQUINISTA_E2_GATE_RUNDIR", filepath.Join(home, "sandbox-e2-run"))
	if err := os.MkdirAll(runBase, 0o755); err != nil {
		t.Fatalf("run dir %s: %v", runBase, err)
	}

	base, err := (&firecrackerLauncher{assetsDir: assets}).rootfs()
	if err != nil {
		t.Skipf("assets: %v", err)
	}
	baseFi, err := os.Stat(base)
	if err != nil {
		t.Fatalf("base rootfs %s: %v", base, err)
	}

	cfg := DefaultConfig(assets, runBase) // 2 vCPU / 512 MiB / 60s boot — the P3 shape
	p := NewProvider(cfg, nil)            // nil ⇒ the real Firecracker launcher

	// Last-resort cleanup: even a failed gate must not leak a VM (same rule
	// as the KVM gate; TestMain's TERM handler also walks these).
	t.Cleanup(func() {
		gateKillAll()
		if left := gateFCMatching(runBase); left != "" {
			t.Logf("cleanup: FC process still alive under %s: %s", runBase, left)
		}
	})

	var (
		instA, instB *Instance // the concurrent pair, shared across phases
		staleInst    *Instance // the stale-rundir VM, phase (e)
		// staleLst keeps the phase-(e) crash-remnant listener REACHABLE for
		// the whole test: netFD's GC finalizer Close() would unlink whatever
		// file sits at vmux.sock — the muxer's fresh one, once boot replaces
		// the stale path.
		staleLst net.Listener
	)

	// (a) E2.1 — two cold boots CONCURRENTLY, distinct per-VM disks.
	t.Run("a_concurrent_boots_distinct_disks", func(t *testing.T) {
		type bootRes struct {
			id      string
			inst    *Instance
			spawnMs int64
			err     error
		}
		ids := []string{"e2a", "e2b"}
		res := make([]bootRes, len(ids))
		t0 := time.Now()
		var wg sync.WaitGroup
		for i := range ids {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				res[i].id = ids[i]
				s := time.Now()
				h, err := p.Spawn("e2", ids[i], "/work", "sh -i", gateEnv())
				res[i].spawnMs = time.Since(s).Milliseconds()
				if err != nil {
					res[i].err = err
					return
				}
				res[i].inst = h.(*Instance)
			}(i)
		}
		wg.Wait()
		wallMs := time.Since(t0).Milliseconds()

		for _, b := range res {
			if b.err != nil {
				t.Fatalf("%s concurrent spawn: %v\nserial tail: %s",
					b.id, b.err, gateSerialTail(filepath.Join(runBase, b.id)))
			}
			gateTrack(b.inst)
		}
		instA, instB = res[0].inst, res[1].inst
		if !instA.alive() || !instB.alive() {
			t.Fatalf("pair not alive after spawn: a=%v b=%v", instA.alive(), instB.alive())
		}
		t.Logf("E2 boot: spawn→ready e2a=%dms e2b=%dms (disk copy + FC + exec probe), concurrent pair wall=%dms",
			res[0].spawnMs, res[1].spawnMs, wallMs)

		// The config.json each FC was ACTUALLY booted with must name its own
		// run dir's disk.img — the distinctness contract, read back from
		// disk, not assumed from the code path.
		type vmCfg struct{ disk, cid string }
		got := make(map[string]vmCfg, 2)
		for _, id := range ids {
			dir := filepath.Join(runBase, id)
			cfgPath := filepath.Join(dir, "config.json")
			disk := e2ConfigField(t, cfgPath, "path_on_host")
			got[id] = vmCfg{disk: disk, cid: e2ConfigField(t, cfgPath, "guest_cid")}
			want := filepath.Join(dir, "disk.img")
			if disk != want {
				t.Fatalf("%s booted %q, want its own %q", id, disk, want)
			}
			if disk == base {
				t.Fatalf("%s booted the SHARED base rootfs %s — per-VM disk copy regressed", id, base)
			}
		}
		if got["e2a"].disk == got["e2b"].disk {
			t.Fatalf("both VMs booted the same disk image %s", got["e2a"].disk)
		}
		if got["e2a"].cid == got["e2b"].cid {
			t.Fatalf("concurrent boots got the same guest CID %s", got["e2a"].cid)
		}

		// Both images exist while both VMs are up, fresh copies of the base
		// (cp preserves the apparent size; sparse allocation keeps real
		// blocks at the image's occupancy).
		for _, id := range ids {
			fi, err := os.Stat(got[id].disk)
			if err != nil {
				t.Fatalf("per-VM disk for %s: %v", id, err)
			}
			if fi.Size() != baseFi.Size() {
				t.Fatalf("disk.img for %s is %d bytes, want the base's %d (stale/incomplete copy?)",
					id, fi.Size(), baseFi.Size())
			}
			t.Logf("E2 disk %s: %s (%d bytes apparent, own copy of %s, cid=%s)",
				id, got[id].disk, fi.Size(), base, got[id].cid)
		}
		t.Log("E2 distinct-disk: two concurrent boots, two distinct disk.img paths, base untouched ✓")
	})

	// (b) E2.2 — no `Device or resource busy` anywhere: neither serial
	// console carries the shared-rootfs symptom (nor ext4 errors / panic).
	t.Run("b_no_busy_serial", func(t *testing.T) {
		gateHasVM(t, instA)
		gateHasVM(t, instB)
		for _, id := range []string{"e2a", "e2b"} {
			e2AssertSerialClean(t, filepath.Join(runBase, id))
		}
		t.Log("E2 serial: neither console carries a busy/ext4/panic symptom ✓")
	})

	// (c) E2.3 — both VMs answer the exec channel while BOTH are up:
	// concurrent roundtrips, output-only markers.
	t.Run("c_both_answer_exec", func(t *testing.T) {
		gateHasVM(t, instA)
		gateHasVM(t, instB)
		type rtx struct {
			out string
			err error
			ms  int64
		}
		one := func(uds, marker string) rtx {
			s := time.Now()
			out, err := e2Exec(uds, "echo "+marker+"_$((40+2))")
			return rtx{out: out, err: err, ms: time.Since(s).Milliseconds()}
		}
		var (
			wg     sync.WaitGroup
			ra, rb rtx
		)
		wg.Add(2)
		go func() { defer wg.Done(); ra = one(instA.vmuxUDS(), "E2A_OK") }()
		go func() { defer wg.Done(); rb = one(instB.vmuxUDS(), "E2B_OK") }()
		wg.Wait()
		for _, r := range []struct {
			id string
			rt rtx
		}{{"e2a", ra}, {"e2b", rb}} {
			if r.rt.err != nil {
				t.Fatalf("%s exec while pair up: %v (out %q)", r.id, r.rt.err, gateTail(r.rt.out, 200))
			}
			want := strings.ToUpper(r.id) + "_OK_42"
			if !strings.Contains(r.rt.out, want) {
				t.Fatalf("%s exec output %q missing %q", r.id, gateTail(r.rt.out, 200), want)
			}
			t.Logf("E2 exec %s: answered in %dms with %s ✓", r.id, r.rt.ms, want)
		}
	})

	// (d) E2.4 — teardown, ORPHAN_CHECK=clean.
	t.Run("d_orphan_check_clean", func(t *testing.T) {
		gateHasVM(t, instA)
		gateHasVM(t, instB)
		for _, inst := range []*Instance{instA, instB} {
			if err := inst.Kill(); err != nil {
				t.Fatalf("%s kill: %v", inst.ID(), err)
			}
			gateUntrack(inst)
		}
		instA, instB = nil, nil
		gateAssertNoFC(t, filepath.Join(runBase, "e2a"), 5*time.Second)
		gateAssertNoFC(t, filepath.Join(runBase, "e2b"), 5*time.Second)
		if left := gateFCMatching(runBase); left != "" {
			t.Fatalf("FC processes alive under %s after teardown: %s", runBase, left)
		}
		t.Log("E2 orphan: ORPHAN_CHECK=clean — both FC processes gone ≤5s, api.sock/vmux.sock dead or absent ✓")
	})

	// (e) E2.5 — a stale leftover run-dir from a previous crash must NOT
	// break the next boot.
	t.Run("e_stale_rundir_recovery", func(t *testing.T) {
		id := "e2stale"
		dir := filepath.Join(runBase, id)
		// Rebuild the crash scene from scratch: a previous gate run may have
		// left real socket files here (FC creates api.sock/vmux.sock and a
		// dead process's socket file is a valid crash remnant — but writing
		// "stale" bytes onto a socket path is ENXIO, and net.Listen on a
		// dead socket path is EADDRINUSE).
		if err := os.RemoveAll(dir); err != nil {
			t.Fatalf("clear stale dir %s: %v", dir, err)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("stale run dir: %v", err)
		}
		// Crash remnants: garbage disk.img (the stale img that must be
		// removed/replaced), stale config.json + serial.log, a dead
		// api.sock plain file, and a LIVE vmux.sock listener (a crashed
		// muxer that still accepts — the launcher must clear the path).
		// The listener is deliberately NEVER closed: Go's UnixListener
		// unlinks the CURRENT file at its path on Close, which would
		// delete the REAL muxer's fresh vmux.sock once the boot replaces
		// it. The launcher's os.Remove orphans this old inode; the fd
		// dies with the test binary.
		stale := []byte(e2StaleMarker + strings.Repeat("X", 1024))
		for _, f := range []string{"disk.img", "config.json", "serial.log", "api.sock"} {
			if err := os.WriteFile(filepath.Join(dir, f), stale, 0o644); err != nil {
				t.Fatalf("stale %s: %v", f, err)
			}
		}
		lst, lerr := net.Listen("unix", filepath.Join(dir, "vmux.sock"))
		if lerr != nil {
			t.Fatalf("stale live vmux listener: %v", lerr)
		}
		staleLst = lst // never closed — see the var comment + listener comment above

		t0 := time.Now()
		h, serr := p.Spawn("e2", id, "/work", "sh -i", gateEnv())
		spawnMs := time.Since(t0).Milliseconds()
		if serr != nil {
			t.Fatalf("spawn over stale run dir: %v\nserial tail: %s", serr, gateSerialTail(dir))
		}
		staleInst = h.(*Instance)
		gateTrack(staleInst)
		// (no lst.Close() — see the listener comment above; closing would
		// unlink the muxer's fresh vmux.sock)

		// Booted on the REPLACED image: exec channel answers.
		out, xerr := e2Exec(staleInst.vmuxUDS(), "echo STALE_OK_$((20+23))")
		if xerr != nil || !strings.Contains(out, "STALE_OK_43") {
			t.Fatalf("exec after stale recovery: err=%v out=%q", xerr, gateTail(out, 200))
		}
		t.Logf("E2 stale: boot over crash remnants spawn→ready=%dms, exec answers STALE_OK_43 ✓", spawnMs)

		// The stale img was removed and replaced: marker gone from the
		// head, apparent size == base (a fresh full copy), config.json
		// rewritten by the launcher for THIS boot.
		diskPath := filepath.Join(dir, "disk.img")
		fi, serr2 := os.Stat(diskPath)
		if serr2 != nil {
			t.Fatalf("recovered disk.img: %v", serr2)
		}
		if fi.Size() != baseFi.Size() {
			t.Fatalf("recovered disk.img is %d bytes, want the base's %d — stale img not replaced", fi.Size(), baseFi.Size())
		}
		if head := e2ReadHead(t, diskPath, 8192); bytes.Contains(head, []byte(e2StaleMarker)) {
			t.Fatal("stale marker still present in the recovered disk.img head — image not replaced")
		}
		if d := e2ConfigField(t, filepath.Join(dir, "config.json"), "path_on_host"); d != diskPath {
			t.Fatalf("recovered config.json booted %q, want %q", d, diskPath)
		}
		e2AssertSerialClean(t, dir)

		if err := staleInst.Kill(); err != nil {
			t.Fatalf("stale kill: %v", err)
		}
		gateUntrack(staleInst)
		staleInst = nil
		gateAssertNoFC(t, dir, 5*time.Second)
		t.Log("E2 stale: stale img replaced, config rewritten, teardown ORPHAN_CHECK=clean ✓")
	})

	// Keep-alive read: staleLst must stay reachable until the very end (see
	// its declaration — a GC finalizer Close would unlink the muxer socket).
	_ = staleLst
}

// ---------------------------------------------------------------- helpers

// e2ConfigField pulls one scalar field out of the launcher-written
// config.json — evidence of the config FC actually booted, not of the code
// path we hoped ran.
func e2ConfigField(t *testing.T, path, field string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	re := regexp.MustCompile(`"` + field + `":\s*"?([^",}\n]+)"?`)
	m := re.FindSubmatch(b)
	if m == nil {
		t.Fatalf("config %s has no %q field:\n%s", path, field, b)
	}
	return strings.Trim(string(m[1]), `"`)
}

// e2AssertSerialClean fails if the VM's serial console carries any
// shared-rootfs / broken-rootfs symptom.
func e2AssertSerialClean(t *testing.T, dir string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "serial.log"))
	if err != nil {
		t.Fatalf("serial %s: %v", dir, err)
	}
	s := string(b)
	for _, bad := range e2BusyPatterns {
		if strings.Contains(s, bad) {
			t.Fatalf("serial of %s carries %q:\n%s", dir, bad, gateTail(s, 400))
		}
	}
}

// e2Exec is the goroutine-safe exec roundtrip (gateExec Fatals from the test
// goroutine only): one command line, merged output, strict __EXIT__:0.
func e2Exec(uds, cmd string) (string, error) {
	conn, err := vsockdial.DialUDS(uds, protocol.PortExec)
	if err != nil {
		return "", fmt.Errorf("exec dial: %w", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := fmt.Fprintf(conn, "%s\n", cmd); err != nil {
		return "", fmt.Errorf("exec write: %w", err)
	}
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 2048)
	for {
		n, rerr := conn.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if i := lastExitMarker(buf); i >= 0 {
				if string(buf[i:]) != "__EXIT__:0\n" {
					return string(buf[:i]), fmt.Errorf("exec %q: marker %q", cmd, string(buf[i:]))
				}
				return string(buf[:i]), nil
			}
		}
		if rerr != nil {
			return string(buf), fmt.Errorf("exec %q: read: %w", cmd, rerr)
		}
	}
}

// e2ReadHead reads the first n bytes of a file (a 1 GiB sparse image is not
// read whole just to find a marker planted at offset 0).
func e2ReadHead(t *testing.T, path string, n int64) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	buf := make([]byte, n)
	got, err := f.Read(buf)
	if err != nil && got == 0 {
		t.Fatalf("read %s: %v", path, err)
	}
	return buf[:got]
}
