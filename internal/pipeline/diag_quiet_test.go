package pipeline

import (
	"fmt"
	"io"
	"log"
	"os"
	"testing"
)

// TestMain is a TEMPORARY diagnostic: the merge-gate payload keeps only the
// last lines of `go test`, which under normal pipeline logging are filled by
// later tests' log.Printf output — the failing test's `--- FAIL` block falls
// into the dropped head. Quieting log output makes a failing test name survive
// the trim. If the whole suite passes, force red so this hook itself can never
// be merged; the next fix round replaces it with the real fix.
func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	code := m.Run()
	if code == 0 {
		fmt.Fprintln(os.Stderr, "DIAGNOSTIC: pipeline suite passed under quiet logs; forcing red so this temporary diagnostic commit cannot merge")
		os.Exit(1)
	}
	os.Exit(code)
}
