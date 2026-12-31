package bot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/monitor"
	"github.com/maquinista-labs/maquinista/internal/state"
)

// TestWindowSourceResolvesVMRunner: a window mapped to the "vm" runner must
// resolve the registered VM source (not the claude fallback) through the same
// bot lookup the status poller and interactive handler use.
func TestWindowSourceResolvesVMRunner(t *testing.T) {
	dir := t.TempDir()
	mdir := filepath.Join(dir, "vm-agent", "transcript")
	if err := os.MkdirAll(mdir, 0o755); err != nil {
		t.Fatal(err)
	}
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}` + "\n"
	if err := os.WriteFile(filepath.Join(mdir, "s1.jsonl"), []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}

	vmSrc := monitor.NewVMSource(dir, state.NewMonitorState())
	monitor.RegisterSource("vm", vmSrc)

	st := state.NewState()
	st.SetWindowRunner("vm-agent", "vm")
	b := &Bot{state: st}

	src, ok := b.windowSource("vm-agent")
	if !ok {
		t.Fatal("windowSource(vm-agent) did not resolve a registered source")
	}
	if src != vmSrc {
		t.Fatalf("windowSource(vm-agent) = %T %p, want the registered VMSource %p", src, src, vmSrc)
	}

	pane, err := os.ReadFile(filepath.Join("..", "monitor", "testdata", "pi", "pane_approval.txt"))
	if err != nil {
		t.Fatalf("approval fixture: %v", err)
	}
	if !strings.Contains(string(pane), "Dangerous command") {
		t.Fatalf("approval fixture lacks the dangerous-command prompt: %q", string(pane))
	}
	prof := b.windowProfile("vm-agent")
	if !monitor.IsInteractiveUIFor(string(pane), prof) {
		t.Fatal("windowProfile(vm) did not select PiProfile from the pi mirror")
	}
	if !monitor.IsInteractiveUIForWindow(src, "vm-agent", string(pane)) {
		t.Fatal("IsInteractiveUIForWindow(vm) missed the pi approval prompt")
	}
	ui, ok := monitor.ExtractInteractiveContentForWindow(src, "vm-agent", string(pane))
	if !ok || ui.Name != "PiApproval" {
		t.Fatalf("extracted = %+v, %v; want PiApproval", ui, ok)
	}
}
