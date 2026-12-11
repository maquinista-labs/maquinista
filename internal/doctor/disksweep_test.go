package doctor

// MAQ-298 low-disk doctor arm: below the free-space floor one open card per
// watched path is claimed and announced; it dedups while open and
// auto-resolves when space recovers. The statfs seam keeps the test
// independent of the test box's actual /tmp.

import (
	"context"
	"strings"
	"testing"
)

func TestSweepDisk_LowFreeOpensCardThenHeals(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	filer := &fakeFiler{}

	oldFree := diskFreeBytes
	defer func() { diskFreeBytes = oldFree }()
	diskFreeBytes = func(string) (int64, error) { return 100 << 20, nil }

	cfg := Config{
		Grace:         DefaultGrace,
		DiskWatchPath: "/tmp",
		DiskFreeMin:   DefaultDiskFreeMin,
		Filer:         filer,
	}
	res, err := SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.DiskOpened != 1 {
		t.Fatalf("DiskOpened = %d, want 1", res.DiskOpened)
	}
	var detail string
	if err := p.QueryRow(ctx, `
		SELECT detail FROM operator_cards
		WHERE kind = $1 AND dedup_key = '/tmp' AND status = 'open'`,
		KindDiskLow).Scan(&detail); err != nil {
		t.Fatalf("read disk card: %v", err)
	}
	for _, want := range []string{"100.0MiB", "500MiB", "ENOSPC", "MAQUINISTA_WORKSPACE_TMP_DIR"} {
		if !strings.Contains(detail, want) {
			t.Errorf("disk card body missing %q: %q", want, detail)
		}
	}
	if len(filer.files) != 1 {
		t.Fatalf("board filings = %d, want 1", len(filer.files))
	}

	// Still low: no duplicate open card.
	res, err = SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.DiskOpened != 0 {
		t.Errorf("DiskOpened = %d on second low sweep, want 0 (dedup)", res.DiskOpened)
	}

	// Recovered: the card resolves and the board copy closes.
	diskFreeBytes = func(string) (int64, error) { return 2 << 30, nil }
	res, err = SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce #3: %v", err)
	}
	if res.DiskHealed != 1 {
		t.Fatalf("DiskHealed = %d, want 1", res.DiskHealed)
	}
	var status, resolvedBy string
	if err := p.QueryRow(ctx, `
		SELECT status, resolved_by FROM operator_cards
		WHERE kind = $1 AND dedup_key = '/tmp'`,
		KindDiskLow).Scan(&status, &resolvedBy); err != nil {
		t.Fatalf("read resolved card: %v", err)
	}
	if status != "resolved" || resolvedBy != resolvedHealed {
		t.Errorf("card = %s/%s, want resolved/%s", status, resolvedBy, resolvedHealed)
	}
	if len(filer.closed) != 1 {
		t.Errorf("board closures = %v, want 1", filer.closed)
	}
}

func TestSweepDisk_DisabledWithoutWatchPath(t *testing.T) {
	p := testPool(t)
	oldFree := diskFreeBytes
	defer func() { diskFreeBytes = oldFree }()
	called := false
	diskFreeBytes = func(string) (int64, error) { called = true; return 0, nil }

	if _, err := SweepOnce(context.Background(), p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if called {
		t.Error("disk arm ran without DiskWatchPath")
	}
}
