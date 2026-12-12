package firecracker

import (
	"os"
	"testing"
)

// shortTempDir returns a temporary directory whose path leaves enough room for
// the unix sockets these tests bind under it. t.TempDir() follows TMPDIR, and
// the merge gate points TMPDIR at a deep gate-clone path; once the resulting
// socket path exceeds sockaddr_un.sun_path (108 bytes including the trailing
// NUL on Linux), bind fails with "invalid argument". Prefer the configured
// temp root, but fall back to /tmp when it is too deep. These are only the
// socket tests' tiny fixtures — the KVM gates keep their own run dirs.
func shortTempDir(t *testing.T) string {
	t.Helper()
	// Longest relative path a call site appends: "<instance>/vmux.sock_5004".
	const relative = "/agent-instance/vmux.sock_5004"
	const sunPathMax = 108 // Linux sockaddr_un.sun_path, including trailing NUL

	for _, base := range []string{os.TempDir(), "/tmp"} {
		// "/maq-" plus the 10 random characters MkdirTemp appends.
		if len(base)+len("/maq-0123456789")+len(relative) >= sunPathMax {
			continue
		}
		dir, err := os.MkdirTemp(base, "maq-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		return dir
	}
	t.Fatalf("shortTempDir: no temp root leaves room for a unix socket path")
	return ""
}
