//go:build linux

// vm_sizing_gate_test.go — the MAQ-292 box gate: prove a 1 vCPU / 256 MiB
// microVM is a viable LIGHT-agent shape, and that the per-agent VMSize really
// reaches Firecracker (config.json, not just the Go struct). The unit tests
// pin the plumbing with a fake launcher; this gate is the measurement the
// ticket asks for: real kernel, real guest, `pi` + a node allocation inside a
// 256 MiB guest.
//
// Run on the KVM host:
//
//	MAQUINISTA_SIZING_GATE=1 go test -run TestVMSizingGate -v ./internal/sandbox/firecracker
//
// or scripts/sandbox-sizing-gate.sh, which wraps the test binary in
// `timeout -s TERM` (TestMain tears every tracked VM down and exits 99).
//
// Env:
//
//	MAQUINISTA_SIZING_GATE=1              enable the gate (absent ⇒ skip)
//	MAQUINISTA_SIZING_GATE_ALLOC_MIB=n    node buffer to allocate inside the
//	                                      guest (default 128 MiB)
//	MAQUINISTA_KVM_GATE_ASSETS=dir        default ~/sandbox-assets
//	MAQUINISTA_SIZING_GATE_RUNDIR=dir     default ~/sandbox-sizing-run
//	                                      (plan gate 8: never /tmp)
//
// A pass means the light shape has room for the runner, a 128 MiB working
// buffer, and the guest baseline with no OOM. It does NOT claim heavy
// implementor workloads fit in 256 MiB — those keep the 512 MiB default or
// ask for more through their soul spec.
package firecracker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

func TestVMSizingGate(t *testing.T) {
	if os.Getenv("MAQUINISTA_SIZING_GATE") == "" {
		t.Skip("MAQ-292 sizing gate: set MAQUINISTA_SIZING_GATE=1 (boots a real 256 MiB Firecracker microVM; KVM host required)")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	assets := gateEnvOr("MAQUINISTA_KVM_GATE_ASSETS", filepath.Join(home, "sandbox-assets"))
	runBase := gateEnvOr("MAQUINISTA_SIZING_GATE_RUNDIR", filepath.Join(home, "sandbox-sizing-run"))
	if err := os.MkdirAll(runBase, 0o755); err != nil {
		t.Fatalf("run dir %s: %v", runBase, err)
	}
	allocMiB, err := strconv.Atoi(gateEnvOr("MAQUINISTA_SIZING_GATE_ALLOC_MIB", "128"))
	if err != nil || allocMiB <= 0 {
		t.Fatalf("MAQUINISTA_SIZING_GATE_ALLOC_MIB must be a positive integer, got %q", os.Getenv("MAQUINISTA_SIZING_GATE_ALLOC_MIB"))
	}

	const (
		id      = "size256"
		wantCPU = 1
		wantMem = 256
	)
	cfg := DefaultConfig(assets, runBase)
	p := NewProvider(cfg, nil) // nil ⇒ the real Firecracker launcher

	// Last-resort cleanup: even a failed gate must not leak a VM.
	t.Cleanup(func() {
		gateKillAll()
		if left := gateFCMatching(runBase); left != "" {
			t.Logf("cleanup: FC process still alive under %s: %s", runBase, left)
		}
	})

	h, err := p.SpawnSized("sizing", id, "/work", "sh -i", gateEnv(), sandbox.VMSize{VCPUs: wantCPU, MemMib: wantMem})
	if err != nil {
		t.Fatalf("%d MiB / %d vCPU spawn: %v\nserial tail: %s", wantMem, wantCPU, err, gateSerialTail(filepath.Join(runBase, id)))
	}
	inst := h.(*Instance)
	gateTrack(inst)
	defer func() {
		_ = inst.Kill()
		gateUntrack(inst)
	}()

	runDir := filepath.Join(runBase, id)
	uds := filepath.Join(runDir, "vmux.sock")

	// The shape must be the ONE Firecracker was actually booted with — read
	// back from config.json, not assumed from the SpawnSized call.
	rawCfg, err := os.ReadFile(filepath.Join(runDir, "config.json"))
	if err != nil {
		t.Fatalf("read booted config: %v", err)
	}
	for _, want := range []string{
		fmt.Sprintf(`"vcpu_count": %d`, wantCPU),
		fmt.Sprintf(`"mem_size_mib": %d`, wantMem),
	} {
		if !strings.Contains(string(rawCfg), want) {
			t.Fatalf("booted config missing %s:\n%s", want, rawCfg)
		}
	}

	meminfo := gateExec(t, uds, "awk '/MemTotal|MemAvailable/' /proc/meminfo")
	totalKB := meminfoFieldKB(t, meminfo, "MemTotal:")
	if totalKB <= 0 || totalKB > wantMem*1024 {
		t.Fatalf("guest MemTotal = %d KiB, want >0 and <= %d KiB (256 MiB): %s", totalKB, wantMem*1024, meminfo)
	}
	bootAvailKB := meminfoFieldKB(t, meminfo, "MemAvailable:")

	// Light-agent workload: the real runner binary starts, then a node
	// process allocates/touches a buffer sized to leave the guest with
	// realistic runner headroom. Allocation failure (OOM kill, ENOMEM) makes
	// the exec channel answer non-zero and gateExec fails the gate.
	workload := fmt.Sprintf(
		`/usr/bin/pi --version && /usr/bin/node -e 'const m=%d*1024*1024; const b=Buffer.alloc(m); b.fill(1); console.log("SIZING_ALLOC_OK:"+b.length)'`,
		allocMiB,
	)
	out := gateExec(t, uds, workload)
	if !strings.Contains(out, "SIZING_ALLOC_OK:") {
		t.Fatalf("light workload did not report the allocation marker; output: %q", gateTail(out, 400))
	}
	post := gateExec(t, uds, "awk '/MemTotal|MemAvailable/' /proc/meminfo")
	postAvailKB := meminfoFieldKB(t, post, "MemAvailable:")

	if serial, err := os.ReadFile(filepath.Join(runDir, "serial.log")); err == nil {
		s := strings.ToLower(string(serial))
		for _, oom := range []string{"out of memory", "oom-kill", "killed process"} {
			if strings.Contains(s, oom) {
				t.Fatalf("guest serial log shows %q during the light workload:\n%s", oom, gateTail(string(serial), 600))
			}
		}
	}

	t.Logf("SIZING GATE PASS: %d vCPU / %d MiB; MemTotal=%d KiB; MemAvailable boot=%d KiB after %d MiB node buffer=%d KiB; pi --version=%q",
		wantCPU, wantMem, totalKB, bootAvailKB, allocMiB, postAvailKB, strings.TrimSpace(out))

	if err := inst.Kill(); err != nil {
		t.Fatalf("kill 256 MiB VM: %v", err)
	}
	gateUntrack(inst)
	gateAssertNoFC(t, runDir, 10*time.Second)
}

// meminfoFieldKB extracts a "<Name>: <value> kB" line from /proc/meminfo.
func meminfoFieldKB(t *testing.T, meminfo, field string) int64 {
	t.Helper()
	for _, line := range strings.Split(meminfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != field {
			continue
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			t.Fatalf("parse %s %q: %v", field, fields[1], err)
		}
		return kb
	}
	t.Fatalf("%s missing from guest /proc/meminfo: %s", field, meminfo)
	return 0
}
