package gateway

import (
	"testing"
)

func TestDashTruncate(t *testing.T) {
	cases := []struct {
		in, want string
		max      int
	}{
		{"short", "short", 10},
		{"exactly-10", "exactly-10", 10},
		{"this is longer", "this is l…", 10},
		{"abcd", "…", 1},
		{"olá mundo", "olá mu…", 7},
	}
	for _, tc := range cases {
		if got := dashTruncate(tc.in, tc.max); got != tc.want {
			t.Errorf("dashTruncate(%q, %d) = %q; want %q", tc.in, tc.max, got, tc.want)
		}
	}
}

func TestDashExcerpt(t *testing.T) {
	if got := dashExcerpt(nil, 10); got != nil {
		t.Fatalf("nil content = %v; want nil", got)
	}
	if got := dashExcerpt([]byte(`{"text":"hello world"}`), 5); got != "hell…" {
		t.Fatalf("text excerpt = %v", got)
	}
	if got := dashExcerpt([]byte(`{"body":"body text"}`), 120); got != "body text" {
		t.Fatalf("body excerpt = %v", got)
	}
	if got := dashExcerpt([]byte(`["a","b"]`), 120); got != `["a","b"]` {
		t.Fatalf("non-object excerpt = %v", got)
	}
	if got := dashExcerpt([]byte(`{"text":"EXPQUOTE_STARTquotedEXPQUOTE_END"}`), 120); got != "quoted" {
		t.Fatalf("expandable-quote markers leaked into feed excerpt: %v", got)
	}
}

func TestDashDeriveVMState(t *testing.T) {
	cases := []struct {
		name                                  string
		alive, runDir, snapshot               bool
		status, want                          string
	}{
		{"live running", true, true, false, "working", "running"},
		{"live adopted", true, true, false, "stopped", "adopted"},
		{"snapshot hibernated", false, true, true, "idle", "hibernated"},
		{"dir stopped", false, true, false, "idle", "stopped"},
		{"nothing absent", false, false, false, "idle", "absent"},
	}
	for _, tc := range cases {
		if got := dashDeriveVMState(tc.alive, tc.status, tc.runDir, tc.snapshot); got != tc.want {
			t.Errorf("%s: got %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestDashDiskBudget(t *testing.T) {
	t.Setenv("SANDBOX_MAX_VMS", "4")
	t.Setenv("SANDBOX_VM_DISK_MB", "256")
	got := dashDiskBudget()
	if got["max_vms"] != 4 || got["per_vm_bytes"] != 256*1024*1024 || got["total_bytes"] != 4*256*1024*1024 {
		t.Fatalf("budget = %v", got)
	}

	t.Setenv("SANDBOX_MAX_VMS", "nope")
	t.Setenv("SANDBOX_VM_DISK_MB", "0")
	got = dashDiskBudget()
	if got["max_vms"] != 8 || got["per_vm_bytes"] != 512*1024*1024 {
		t.Fatalf("default budget = %v", got)
	}
}

func TestDashWatchdogFromEnv(t *testing.T) {
	t.Setenv("MAQUINISTA_WATCHDOG_IDLE", "45m")
	t.Setenv("MAQUINISTA_WATCHDOG_SPAWN", "5m")
	t.Setenv("MAQUINISTA_WATCHDOG_RESPAWN_CAP", "7")
	got := dashWatchdogFromEnv()
	if got.IdleMS != 45*60*1000 || got.SpawnMS != 5*60*1000 || got.RespawnCap != 7 {
		t.Fatalf("watchdog = %+v", got)
	}

	t.Setenv("MAQUINISTA_WATCHDOG_IDLE", "bad")
	t.Setenv("MAQUINISTA_WATCHDOG_SPAWN", "-1m")
	t.Setenv("MAQUINISTA_WATCHDOG_RESPAWN_CAP", "-2")
	got = dashWatchdogFromEnv()
	if got.IdleMS != 30*60*1000 || got.SpawnMS != 10*60*1000 || got.RespawnCap != 3 {
		t.Fatalf("default watchdog = %+v", got)
	}
}

func TestParseLimit(t *testing.T) {
	cases := []struct {
		raw      string
		def, max int
		want     int
	}{
		{"", 50, 200, 50},
		{"0", 50, 200, 50},
		{"-1", 50, 200, 50},
		{"nope", 50, 200, 50},
		{"25", 50, 200, 25},
		{"999", 50, 200, 200},
	}
	for _, tc := range cases {
		if got := parseLimit(tc.raw, tc.def, tc.max); got != tc.want {
			t.Errorf("parseLimit(%q) = %d; want %d", tc.raw, got, tc.want)
		}
	}
}

func TestDashValidHandle(t *testing.T) {
	for _, h := range []string{"atlas", "agent-2", "a_b"} {
		if !dashValidHandle(h) {
			t.Errorf("%q should be valid", h)
		}
	}
	for _, h := range []string{"", "a", "UPPER", "t-foo", "with space", "0123456789012345678901234567890123"} {
		if dashValidHandle(h) {
			t.Errorf("%q should be invalid", h)
		}
	}
}

func TestSubroute(t *testing.T) {
	id, rest, ok := subroute("/agents/atlas/inbox", "/agents/")
	if !ok || id != "atlas" || rest != "inbox" {
		t.Fatalf("subroute = %q %q %v", id, rest, ok)
	}
	id, rest, ok = subroute("/agents/atlas", "/agents/")
	if !ok || id != "atlas" || rest != "" {
		t.Fatalf("subroute leaf = %q %q %v", id, rest, ok)
	}
	for _, p := range []string{"/agents/", "/agents", "/other/atlas"} {
		if _, _, ok := subroute(p, "/agents/"); ok {
			t.Errorf("subroute(%q) unexpectedly ok", p)
		}
	}
}
