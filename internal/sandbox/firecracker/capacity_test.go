package firecracker

import (
	"errors"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// MAQ-291: Spawn refuses to boot when either host floor is not met, and the
// refusal stays a structured sandbox.ErrNoCapacity through the provider layers.
func TestSpawnCapacityGate(t *testing.T) {
	const gb = int64(1 << 30)
	cases := []struct {
		name    string
		disk    int64
		ram     int64
		minDisk int64
		minRAM  int64
		want    string // "" = admitted
	}{
		{name: "disk below floor", disk: gb / 2, ram: 4 * gb, minDisk: 2 * gb, minRAM: gb, want: "disk"},
		{name: "ram below floor", disk: 8 * gb, ram: gb / 2, minDisk: 2 * gb, minRAM: gb, want: "ram"},
		{name: "both pass", disk: 8 * gb, ram: 4 * gb, minDisk: 2 * gb, minRAM: gb},
		{name: "zero floors disabled", disk: 0, ram: 0, minDisk: 0, minRAM: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &fakeLauncher{t: t}
			p := NewProvider(Config{
				RunDir:               t.TempDir(),
				MinFreeDiskBytes:     tc.minDisk,
				MinAvailableRAMBytes: tc.minRAM,
			}, l)
			p.diskFreeBytes = func(string) (int64, error) { return tc.disk, nil }
			p.availableRAMBytes = func() (int64, error) { return tc.ram, nil }

			err := p.checkCapacity()
			if (err != nil) != (tc.want != "") {
				t.Fatalf("checkCapacity err = %v, want refusal=%v", err, tc.want != "")
			}
			if tc.want == "" {
				return
			}

			// Spawn itself must refuse before the launcher touches a disk.
			_, err = p.Spawn("maq", "cap1", "/work", "pi", nil)
			if !errors.Is(err, sandbox.ErrNoCapacity) {
				t.Fatalf("Spawn err = %v, want errors.Is(..., sandbox.ErrNoCapacity)", err)
			}
			var ce *sandbox.CapacityError
			if !errors.As(err, &ce) || ce.Resource != tc.want {
				t.Fatalf("Spawn err = %v, want CapacityError resource %q", err, tc.want)
			}
			if got := len(l.launchSpecs()); got != 0 {
				t.Fatalf("launcher called %d time(s) despite capacity refusal", got)
			}
		})
	}
}

func TestCapacityEnvConfig(t *testing.T) {
	t.Setenv(EnvMinFreeDisk, "3GiB")
	t.Setenv(EnvMinAvailableRAM, "1536MiB")
	cfg := DefaultConfig("/assets", "/run")
	if cfg.MinFreeDiskBytes != 3<<30 {
		t.Errorf("MinFreeDiskBytes = %d, want %d", cfg.MinFreeDiskBytes, int64(3<<30))
	}
	if cfg.MinAvailableRAMBytes != 1536<<20 {
		t.Errorf("MinAvailableRAMBytes = %d, want %d", cfg.MinAvailableRAMBytes, int64(1536<<20))
	}
}

func TestParseByteCount(t *testing.T) {
	for raw, want := range map[string]int64{
		"1024": 1024,
		"2K":   2 << 10,
		"2MiB": 2 << 20,
		"1G":   1 << 30,
		"0":    0,
	} {
		got, err := parseByteCount(raw)
		if err != nil || got != want {
			t.Errorf("parseByteCount(%q) = %d, %v; want %d", raw, got, err, want)
		}
	}
	if _, err := parseByteCount("-1G"); err == nil {
		t.Error("parseByteCount(-1G) must fail")
	}
}
