package firecracker

import (
	"os"
	"path/filepath"
	"testing"
)

func maq463DiskAssets(t *testing.T, content string) (string, string) {
	t.Helper()
	assets := t.TempDir()
	base := filepath.Join(assets, "rootfs.img")
	if err := os.WriteFile(base, []byte(content), 0o644); err != nil {
		t.Fatalf("write rootfs: %v", err)
	}
	return assets, base
}

// TestMAQ463MaterializeDiskFingerprintsCopy is the MAQ-463 sealed-copy contract:
// the per-VM disk is byte-identical to the base rootfs before boot.
func TestMAQ463MaterializeDiskFingerprintsCopy(t *testing.T) {
	assets, base := maq463DiskAssets(t, "sealed rootfs with /bin/sh")
	l := &firecrackerLauncher{assetsDir: assets}
	disk, err := l.materializeDisk(t.TempDir())
	if err != nil {
		t.Fatalf("materializeDisk: %v", err)
	}
	gotBase, err := os.ReadFile(base)
	if err != nil {
		t.Fatalf("read base: %v", err)
	}
	gotDisk, err := os.ReadFile(disk)
	if err != nil {
		t.Fatalf("read copy: %v", err)
	}
	if string(gotDisk) != string(gotBase) {
		t.Fatalf("disk copy %q diverges from base %q", gotDisk, gotBase)
	}
}

// TestMAQ463MaterializeDiskRefusesDivergentCopy proves a torn copy never reaches
// boot: the fake cp mutates the destination, and materializeDisk must remove
// it and fail loud.
func TestMAQ463MaterializeDiskRefusesDivergentCopy(t *testing.T) {
	assets, _ := maq463DiskAssets(t, "sealed rootfs with /bin/sh")
	bin := t.TempDir()
	cp := filepath.Join(bin, "cp")
	script := "#!/bin/sh\nlast=\"\"\nfor a in \"$@\"; do last=\"$a\"; done\n/bin/cp \"$@\" || exit $?\nprintf 'torn' >> \"$last\"\n"
	if err := os.WriteFile(cp, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake cp: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	l := &firecrackerLauncher{assetsDir: assets}
	runDir := t.TempDir()
	if _, err := l.materializeDisk(runDir); err == nil {
		t.Fatal("materializeDisk accepted a divergent copy")
	}
	if _, err := os.Stat(filepath.Join(runDir, "disk.img")); !os.IsNotExist(err) {
		t.Fatalf("torn disk.img left behind (stat err=%v)", err)
	}
}

// TestMAQ463MaterializeDiskRefusesSealMismatch covers the build-time seal:
// a base whose digest does not match <rootfs>.sha256 is not bootable.
func TestMAQ463MaterializeDiskRefusesSealMismatch(t *testing.T) {
	assets, base := maq463DiskAssets(t, "sealed rootfs with /bin/sh")
	if err := os.WriteFile(base+".sha256", []byte("0000000000000000000000000000000000000000000000000000000000000000  rootfs.img\n"), 0o644); err != nil {
		t.Fatalf("write seal: %v", err)
	}
	l := &firecrackerLauncher{assetsDir: assets}
	runDir := t.TempDir()
	if _, err := l.materializeDisk(runDir); err == nil {
		t.Fatal("materializeDisk accepted a base that does not match its seal")
	}
	if _, err := os.Stat(filepath.Join(runDir, "disk.img")); !os.IsNotExist(err) {
		t.Fatalf("seal-mismatched disk.img left behind (stat err=%v)", err)
	}
}
