package gateway

import (
	"net/http"
	"strings"

	"github.com/maquinista-labs/maquinista/internal/artifact"
)

// Artifact viewer + hosting seam (MAQ-382 / ADR-0012 S-1a).
//
// The viewer is viewer-first: bundle bytes come from `artifacts` and the
// dashboard renders them in a sandboxed iframe. `GET /artifacts/{id}/html`
// always works (dashboard:read), regardless of hosting.
//
// Hosting is a separate seam. `GET /hosted/{hosted_slug}` is unauthenticated
// ONLY when MAQUINISTA_ARTIFACT_HOSTING is explicitly enabled; disabled means
// 404 and the viewer path remains the product.

// handleDashAgentArtifacts lists one agent's published artifacts.
func (s *Server) handleDashAgentArtifacts(w http.ResponseWriter, r *http.Request, _ *Client, agentID string) error {
	rows, err := artifact.List(r.Context(), s.pool, agentID)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"artifacts": rows})
	return nil
}

// handleDashArtifactGet is the metadata read (artifact/v1).
func (s *Server) handleDashArtifactGet(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	a, err := artifact.Get(r.Context(), s.pool, id)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	if a == nil {
		writeNoStore(w, http.StatusNotFound, map[string]string{"error": "artifact not found"})
		return nil
	}
	writeNoStore(w, http.StatusOK, a)
	return nil
}

// handleDashArtifactHTML serves the bundle for the iframe. The CSP is the
// isolation proof: an opaque origin (`sandbox`) plus no network destinations.
func (s *Server) handleDashArtifactHTML(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	bundle, err := artifact.Bundle(r.Context(), s.pool, id)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	if bundle == "" {
		writeNoStore(w, http.StatusNotFound, map[string]string{"error": "artifact not found"})
		return nil
	}
	writeArtifactHTML(w, bundle)
	return nil
}

// serveHosted is the unauthenticated hosting seam. It must only be called
// after the explicit switch check in ServeHTTP.
func (s *Server) serveHosted(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusNotFound, "not found")
		return true
	}
	const prefix = "/hosted/"
	raw := r.URL.Path
	if len(raw) <= len(prefix) || raw[:len(prefix)] != prefix {
		return false
	}
	slug := raw[len(prefix):]
	if slug == "" || strings.Contains(slug, "/") {
		writeError(w, http.StatusNotFound, "not found")
		return true
	}
	a, err := artifact.GetByHostedSlug(r.Context(), s.pool, slug)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return true
	}
	if a == nil {
		writeError(w, http.StatusNotFound, "artifact not found")
		return true
	}
	bundle, err := artifact.Bundle(r.Context(), s.pool, a.ID)
	if err != nil || bundle == "" {
		writeError(w, http.StatusInternalServerError, "internal error")
		return true
	}
	writeArtifactHTML(w, bundle)
	return true
}

// writeArtifactHTML emits the self-contained document with the sandbox CSP.
// No-store keeps a republished bundle from being cached across versions.
func writeArtifactHTML(w http.ResponseWriter, bundle string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", artifact.SandboxCSP())
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(bundle))
}

// hostedPrefixMatcher is shared with ServeHTTP before authentication.
func isHostedPath(path string) bool {
	return len(path) > 8 && path[:8] == "/hosted/"
}

