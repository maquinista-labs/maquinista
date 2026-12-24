package gateway

import (
	"context"
	"log"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Dashboard surface (MAQ-87, ADR-0019/0020).
//
// Every route below mirrors one of the former Next.js /api handlers
// one-for-one. They are deliberately thin: auth, audit and a SELECT or a
// single-row action, never orchestration. The router's /api/* proxy strips
// its prefix, so /api/agents reaches GET /agents here.
//
// Scopes: dashboard:read for reads, dashboard:act for mutations. The router
// holds both; no browser credential ever reaches this process.

// routeDashboard registers the dashboard path table. Both bare paths and
// /dashboard/* aliases are handled (the alias is normalized in ServeHTTP).
func (s *Server) routeDashboard(w http.ResponseWriter, r *http.Request, client *Client, action string) bool {
	path, method := r.URL.Path, r.Method

	read := func(h func(http.ResponseWriter, *http.Request, *Client) error) {
		s.requireDashboard(w, r, client, action, ScopeDashboardRead, h)
	}
	act := func(h func(http.ResponseWriter, *http.Request, *Client) error) {
		s.requireDashboard(w, r, client, action, ScopeDashboardAct, h)
	}

	switch {
	// ── health / catalogue ──────────────────────────────────────────
	case method == http.MethodGet && path == "/health":
		read(s.handleDashHealth)
		return true
	case method == http.MethodGet && path == "/agents/check-handle":
		read(s.handleDashCheckHandle)
		return true
	case method == http.MethodGet && path == "/agents/new-catalog":
		read(s.handleDashNewCatalog)
		return true
	case method == http.MethodGet && path == "/fleet":
		read(s.handleDashFleet)
		return true
	case method == http.MethodGet && path == "/kpis":
		// Pre-ADR-0029 compatibility: keep the cost payload until OS-3
		// switches the UI to /fleet. New consumers use /fleet.
		read(s.handleDashLegacyKPIs)
		return true
	case method == http.MethodGet && path == "/operator":
		read(s.handleDashOperator)
		return true

	// ── tasks / operator quick actions (MAQ-445) ────────────────────
	case strings.HasPrefix(path, "/tasks/"):
		id, sub, ok := subroute(path, "/tasks/")
		if !ok {
			return false
		}
		switch {
		case method == http.MethodGet && sub == "":
			s.requireDashboardAny(w, r, client, action, []string{ScopeTasksRead, ScopeDashboardRead}, func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashTaskGet(w, r, c, id)
			})
		case method == http.MethodGet && (sub == "actions" || sub == "actions/"):
			s.requireDashboardAny(w, r, client, action, []string{ScopeTasksRead, ScopeDashboardRead}, func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashTaskActionsGet(w, r, c, id)
			})
		case method == http.MethodPost && (sub == "actions" || sub == "actions/"):
			s.requireDashboardAny(w, r, client, action, []string{ScopeTasksAct, ScopeDashboardAct}, func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashTaskActionPost(w, r, c, id, "")
			})
		case method == http.MethodPost && strings.HasPrefix(sub, "actions/"):
			verb := strings.TrimPrefix(sub, "actions/")
			if verb == "" || strings.Contains(verb, "/") {
				return false
			}
			s.requireDashboardAny(w, r, client, action, []string{ScopeTasksAct, ScopeDashboardAct}, func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashTaskActionPost(w, r, c, id, verb)
			})
		case method == http.MethodPost && sub == "force-merge":
			s.requireDashboardAny(w, r, client, action, []string{ScopeTasksAct, ScopeDashboardAct}, func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashTaskActionPost(w, r, c, id, "force_merge")
			})
		default:
			return false
		}
		return true

	// ── artifacts (MAQ-382 / ADR-0012 S-1a) ──────────────────────
	case strings.HasPrefix(path, "/artifacts/"):
		id, sub, ok := subroute(path, "/artifacts/")
		if !ok {
			return false
		}
		switch {
		case method == http.MethodGet && sub == "":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashArtifactGet(w, r, c, id)
			})
		case method == http.MethodGet && sub == "html":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashArtifactHTML(w, r, c, id)
			})
		default:
			return false
		}
		return true
	case method == http.MethodGet && path == "/inbox":
		read(s.handleDashGlobalInbox)
		return true
	case method == http.MethodGet && path == "/inbox/count":
		read(s.handleDashInboxCount)
		return true
	case method == http.MethodGet && path == "/soul-templates":
		read(s.handleDashSoulTemplatesList)
		return true
	case method == http.MethodPost && path == "/soul-templates":
		act(s.handleDashSoulTemplateCreate)
		return true

	// ── jobs ────────────────────────────────────────────────────────
	case method == http.MethodGet && path == "/jobs":
		read(s.handleDashJobsList)
		return true
	case method == http.MethodPost && path == "/jobs":
		act(s.handleDashJobCreate)
		return true
	case strings.HasPrefix(path, "/jobs/"):
		id, sub, ok := subroute(path, "/jobs/")
		if !ok {
			return false
		}
		switch {
		case method == http.MethodPatch && sub == "":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashJobPatch(w, r, c, id)
			})
		case method == http.MethodDelete && sub == "":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashJobDelete(w, r, c, id)
			})
		case method == http.MethodPatch && sub == "toggle":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashJobToggle(w, r, c, id)
			})
		case method == http.MethodPost && sub == "run":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashJobRun(w, r, c, id)
			})
		case method == http.MethodGet && sub == "executions":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashJobExecutions(w, r, c, id)
			})
		default:
			return false
		}
		return true

	// ── channels + DMs (ADR-0012 F-1/F-2, S-3a) ──────────────────────
	case path == "/channels":
		switch method {
		case http.MethodGet:
			read(s.handleDashChannelsList)
		case http.MethodPost:
			act(s.handleDashChannelCreate)
		default:
			return false
		}
		return true
	case strings.HasPrefix(path, "/channels/"):
		ref, sub, ok := subroute(path, "/channels/")
		if !ok {
			return false
		}
		switch {
		case method == http.MethodGet && sub == "":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashChannelGet(w, r, c, ref)
			})
		case method == http.MethodGet && (sub == "timeline" || sub == "messages"):
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashChannelTimeline(w, r, c, ref)
			})
		case method == http.MethodPost && (sub == "messages" || sub == "message"):
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashChannelMessagePost(w, r, c, ref)
			})
		case method == http.MethodPost && sub == "join":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashChannelJoin(w, r, c, ref)
			})
		case method == http.MethodPost && sub == "leave":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashChannelLeave(w, r, c, ref)
			})
		case method == http.MethodPost && sub == "members":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashChannelMemberAdd(w, r, c, ref)
			})
		case method == http.MethodDelete && strings.HasPrefix(sub, "members/"):
			rest := strings.TrimPrefix(sub, "members/")
			kind, memberID, ok := strings.Cut(rest, "/")
			if !ok || kind == "" || memberID == "" || strings.Contains(memberID, "/") {
				return false
			}
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashChannelMemberRemove(w, r, c, ref, kind, memberID)
			})
		default:
			return false
		}
		return true

	// ── sandbox (VM surface, MAQ-58) ────────────────────────────────
	case method == http.MethodGet && path == "/sandbox/disk":
		read(s.handleDashSandboxDisk)
		return true
	case method == http.MethodPost && path == "/sandbox/disk/gc":
		act(s.handleDashSandboxGC)
		return true
	case method == http.MethodGet && path == "/sandbox/egress":
		read(s.handleDashSandboxEgress)
		return true

	// ── agents ──────────────────────────────────────────────────────
	case path == "/agents":
		switch method {
		case http.MethodGet:
			read(s.handleDashAgentsList)
		case http.MethodPost:
			act(s.handleDashAgentSpawn)
		default:
			return false
		}
		return true
	case strings.HasPrefix(path, "/agents/"):
		id, sub, ok := subroute(path, "/agents/")
		if !ok {
			return false
		}
		switch {
		case method == http.MethodGet && sub == "":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentGet(w, r, c, id)
			})
		case method == http.MethodPost && sub == "inbox":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentInboxPost(w, r, c, id)
			})
		case method == http.MethodGet && sub == "inbox":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentInboxList(w, r, c, id)
			})
		case method == http.MethodGet && sub == "outbox":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentOutboxList(w, r, c, id)
			})
		case method == http.MethodGet && sub == "timeline":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentTimeline(w, r, c, id)
			})
		case method == http.MethodPost && sub == "interrupt":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentInterrupt(w, r, c, id)
			})
		case method == http.MethodPost && sub == "kill":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentKill(w, r, c, id)
			})
		case method == http.MethodPost && sub == "respawn":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentRespawn(w, r, c, id)
			})
		case method == http.MethodPost && sub == "rename":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentRename(w, r, c, id)
			})
		case method == http.MethodPost && sub == "archive":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentArchive(w, r, c, id)
			})
		case method == http.MethodDelete && sub == "delete":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentDelete(w, r, c, id)
			})
		case method == http.MethodGet && sub == "transcripts":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentTranscripts(w, r, c, id)
			})
		case method == http.MethodGet && strings.HasPrefix(sub, "transcripts/"):
			tid := strings.TrimPrefix(sub, "transcripts/")
			if tid == "" || strings.Contains(tid, "/") {
				return false
			}
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentTranscriptContent(w, r, c, id, tid)
			})
		case method == http.MethodGet && sub == "workspaces":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashWorkspacesList(w, r, c, id)
			})
		case method == http.MethodPost && sub == "workspaces":
			act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashWorkspaceCreate(w, r, c, id)
			})
		case strings.HasPrefix(sub, "workspaces/"):
			wsID := strings.TrimPrefix(sub, "workspaces/")
			if wsID == "" || strings.Contains(wsID, "/") {
				return false
			}
			switch method {
			case http.MethodPatch:
				act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
					return s.handleDashWorkspaceActivate(w, r, c, id, wsID)
				})
			case http.MethodDelete:
				act(func(w http.ResponseWriter, r *http.Request, c *Client) error {
					return s.handleDashWorkspaceArchive(w, r, c, id, wsID)
				})
			default:
				return false
			}
		case method == http.MethodGet && sub == "artifacts":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentArtifacts(w, r, c, id)
			})
		case method == http.MethodGet && sub == "sandbox":
			read(func(w http.ResponseWriter, r *http.Request, c *Client) error {
				return s.handleDashAgentSandbox(w, r, c, id)
			})
		default:
			return false
		}
		return true
	}
	return false
}

// subroute splits "/prefix/<id>[/rest]" into id and rest. An id is one path
// segment; workspace ids inside rest may contain an @ but not a slash.
func subroute(path, prefix string) (id, rest string, ok bool) {
	raw := strings.TrimPrefix(path, prefix)
	if raw == "" || raw == path {
		return "", "", false
	}
	id, rest, _ = strings.Cut(raw, "/")
	if id == "" {
		return "", "", false
	}
	return id, rest, true
}

// statusWriter captures the status for the per-request dashboard audit row.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// dashAuditContextKey marks a request whose handler is already wrapped by
// requireDashboard. readBody consults it so a body-read failure produces one
// audit row, not two (the wrapper always writes the authoritative row).
type dashAuditContextKey struct{}

func dashMarkHandlerAudited(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), dashAuditContextKey{}, true))
}

func dashHandlerAudits(r *http.Request) bool {
	v, _ := r.Context().Value(dashAuditContextKey{}).(bool)
	return v
}

// requireDashboardAny accepts any one of the scopes (the dedicated tasks:*
// family or the legacy dashboard:* family). Same audit/handler contract as
// requireDashboard.
func (s *Server) requireDashboardAny(w http.ResponseWriter, r *http.Request, client *Client, action string, scopes []string, h func(http.ResponseWriter, *http.Request, *Client) error) {
	allowed := false
	for _, scope := range scopes {
		if clientHasScope(r.Context(), s.pool, client.ID, scope) {
			allowed = true
			break
		}
	}
	if !allowed {
		s.audit(r, client, action, "scope_denied:"+strings.Join(scopes, "|"), http.StatusForbidden, nil)
		writeError(w, http.StatusForbidden, "missing scope "+strings.Join(scopes, " or "))
		return
	}
	sw := &statusWriter{ResponseWriter: w}
	err := h(sw, dashMarkHandlerAudited(r), client)
	status := sw.status
	if status == 0 {
		status = http.StatusOK
	}
	errText := ""
	if err != nil {
		errText = err.Error()
		log.Printf("gateway: %s %s (client=%s): %v", r.Method, r.URL.Path, client.Name, err)
	}
	s.audit(r, client, action, errText, status, nil)
}

// requireDashboard enforces one dashboard scope, executes the handler and
// records exactly one audit row per request (success or failure). Handlers
// must not write their own audit row.
func (s *Server) requireDashboard(w http.ResponseWriter, r *http.Request, client *Client, action, scope string, h func(http.ResponseWriter, *http.Request, *Client) error) {
	if !clientHasScope(r.Context(), s.pool, client.ID, scope) {
		s.audit(r, client, action, "scope_denied:"+scope, http.StatusForbidden, nil)
		writeError(w, http.StatusForbidden, "missing scope "+scope)
		return
	}
	sw := &statusWriter{ResponseWriter: w}
	err := h(sw, dashMarkHandlerAudited(r), client)
	status := sw.status
	if status == 0 {
		status = http.StatusOK
	}
	errText := ""
	if err != nil {
		errText = err.Error()
		log.Printf("gateway: %s %s (client=%s): %v", r.Method, r.URL.Path, client.Name, err)
	}
	s.audit(r, client, action, errText, status, nil)
}

// ── health ────────────────────────────────────────────────────────────

type dashWatchdogBounds struct {
	IdleMS     int64 `json:"idle_ms"`
	SpawnMS    int64 `json:"spawn_ms"`
	RespawnCap int   `json:"respawn_cap"`
}

func (s *Server) handleDashHealth(w http.ResponseWriter, r *http.Request, _ *Client) error {
	st := s.pool.Stat()
	writeJSON(w, map[string]any{
		"pg": map[string]any{
			"total": int64(st.TotalConns()),
			"idle":  int64(st.IdleConns()),
			// pgxpool exposes no instantaneous waiter count (it only tracks
			// how many acquisitions ever had to wait, cumulatively). Report
			// zero for the node-postgres-compatible `waiting` field and carry
			// the cumulative value alongside under an honest name.
			"waiting":             int64(0),
			"empty_acquire_count": st.EmptyAcquireCount(),
		},
		"uptime_ms":       time.Since(dashStartedAt).Milliseconds(),
		"watchdog":        dashWatchdogFromEnv(),
		"pid":             os.Getpid(),
		"runtime_version": runtime.Version(),
		"node_version":    runtime.Version(), // legacy field name kept for the UI contract
		"platform":        runtime.GOOS + "/" + runtime.GOARCH,
	})
	return nil
}

var dashStartedAt = time.Now()

func dashWatchdogFromEnv() dashWatchdogBounds {
	b := dashWatchdogBounds{
		IdleMS:     int64(30 * time.Minute / time.Millisecond),
		SpawnMS:    int64(10 * time.Minute / time.Millisecond),
		RespawnCap: 3,
	}
	if d, ok := dashParseDuration(os.Getenv("MAQUINISTA_WATCHDOG_IDLE")); ok {
		b.IdleMS = d.Milliseconds()
	}
	if d, ok := dashParseDuration(os.Getenv("MAQUINISTA_WATCHDOG_SPAWN")); ok {
		b.SpawnMS = d.Milliseconds()
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("MAQUINISTA_WATCHDOG_RESPAWN_CAP"))); err == nil && n > 0 {
		b.RespawnCap = n
	}
	return b
}

func dashParseDuration(raw string) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

// ── tiny response helpers ─────────────────────────────────────────────

func writeNoStore(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, status, body)
}

func badJSON(w http.ResponseWriter, r *http.Request, s *Server, client *Client) {
	_ = s
	_ = r
	_ = client
	writeError(w, http.StatusBadRequest, "invalid JSON body")
}

func parseLimit(raw string, def, max int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func textFromJSON(content []byte, max int) string {
	text := textFromContent(content)
	if len(text) > max {
		text = text[:max]
	}
	return text
}
