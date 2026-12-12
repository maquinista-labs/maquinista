// TEMPORARY diagnostic harness: capture the full test stream and re-print the
// blocks around each failing test at the very end, so the merge-gate prompt's
// tail window always contains the actual failure. Removed before the final
// commit.
package pipeline

import (
	"bytes"
	"io"
	"log"
	"os"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	var buf bytes.Buffer
	oldOut, oldErr, oldLog := os.Stdout, os.Stderr, log.Writer()
	r, w, err := os.Pipe()
	if err != nil {
		os.Exit(m.Run())
	}
	os.Stdout, os.Stderr = w, w
	log.SetOutput(w)
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()

	code := m.Run()

	os.Stdout, os.Stderr = oldOut, oldErr
	log.SetOutput(oldLog)
	_ = w.Close()
	<-done

	_, _ = oldOut.Write(buf.Bytes())
	if code != 0 {
		lines := strings.Split(buf.String(), "\n")
		var report []string
		for i, line := range lines {
			if !strings.Contains(line, "--- FAIL:") && !strings.HasPrefix(strings.TrimSpace(line), "panic:") {
				continue
			}
			end := i + 30
			if end > len(lines) {
				end = len(lines)
			}
			report = append(report, lines[i:end]...)
		}
		_, _ = oldOut.WriteString("\n===== MAQ92 FAILURE SUMMARY =====\n")
		_, _ = oldOut.WriteString(strings.Join(report, "\n"))
		_, _ = oldOut.WriteString("\n===== END MAQ92 FAILURE SUMMARY =====\n")
	}
	os.Exit(code)
}
