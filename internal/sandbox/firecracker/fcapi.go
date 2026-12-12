// fcapi.go — the small slice of Firecracker's REST API the hibernation path
// uses. The launcher boots FC with `--api-sock`; the same socket accepts
// PATCH /vm and PUT /snapshot/{create,load}. A unix-socket HTTP client keeps
// this free of the asset layout (launcher.go owns that).
package firecracker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// fcHTTPClient returns an HTTP client whose only transport is the FC API
// socket. FC speaks plain HTTP/1.1 over the unix socket.
func fcHTTPClient(apiSock string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", apiSock)
			},
			DisableKeepAlives: true,
		},
		Timeout: 2 * time.Minute, // snapshot create writes guest RAM to disk
	}
}

// fcAPICall issues one JSON request against a unix-socket HTTP endpoint and
// returns a non-2xx status as an error with the response body (FC's API
// errors are JSON text and much more useful than the bare status code).
func fcAPICall(apiSock, method, path string, body any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, "http://firecracker"+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := fcHTTPClient(apiSock).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("firecracker API %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// waitFCLoad retries the snapshot load until FC's API is accepting requests.
// A freshly started FC process creates api.sock slightly before it starts
// serving; the restore path is the only place that race is visible.
func waitFCLoad(apiSock string, state, memory string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		err := fcAPICall(apiSock, http.MethodPut, "/snapshot/load", map[string]any{
			"snapshot_path": state,
			"mem_file_path": memory,
			"resume_vm":     true,
		})
		if err == nil {
			return nil
		}
		lastErr = err
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("snapshot load did not become available: %w", lastErr)
}
