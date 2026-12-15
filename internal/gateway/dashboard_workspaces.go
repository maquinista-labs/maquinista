package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Workspace surface. Mirrors the former dashboard handlers: list, create,
// activate, archive. The actual git worktree is created by the reconcile loop
// after requestRespawn; these handlers only persist intent (same as before).

var dashWorkspaceLabelRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

type dashWorkspace struct {
	ID          string  `json:"id"`
	AgentID     string  `json:"agent_id"`
	Scope       string  `json:"scope"`
	RepoRoot    string  `json:"repo_root"`
	WorktreeDir *string `json:"worktree_dir"`
	Branch      *string `json:"branch"`
	CreatedAt   string  `json:"created_at"`
}

func (s *Server) handleDashWorkspacesList(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	var active *string
	err := s.pool.QueryRow(r.Context(),
		`SELECT active_workspace_id FROM agents WHERE id = $1`, id).Scan(&active)
	if err == pgx.ErrNoRows {
		writeNoStore(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return nil
	}
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT id, agent_id, scope, repo_root, worktree_dir, branch, created_at
		FROM agent_workspaces
		WHERE agent_id = $1 AND archived_at IS NULL
		ORDER BY created_at ASC`, id)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	defer rows.Close()
	out := []dashWorkspace{}
	for rows.Next() {
		var ws dashWorkspace
		var createdAt time.Time
		if err := rows.Scan(&ws.ID, &ws.AgentID, &ws.Scope, &ws.RepoRoot,
			&ws.WorktreeDir, &ws.Branch, &createdAt); err != nil {
			writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return err
		}
		ws.CreatedAt = iso(createdAt)
		out = append(out, ws)
	}
	writeNoStore(w, http.StatusOK, map[string]any{
		"active_workspace_id": active, "workspaces": out,
	})
	return rows.Err()
}

func (s *Server) handleDashWorkspaceCreate(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req struct {
		Label    string `json:"label"`
		RepoRoot string `json:"repo_root"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json")
		return nil
	}
	label := strings.TrimSpace(req.Label)
	if label == "" || !dashWorkspaceLabelRE.MatchString(label) {
		writeError(w, http.StatusBadRequest, "invalid_label")
		return nil
	}
	repoRoot := strings.TrimSpace(req.RepoRoot)
	if repoRoot == "" {
		writeError(w, http.StatusBadRequest, "repo_root_required")
		return nil
	}
	ctx := r.Context()
	var exists int
	err := s.pool.QueryRow(ctx, `SELECT 1 FROM agents WHERE id = $1`, id).Scan(&exists)
	if err == pgx.ErrNoRows {
		writeError(w, http.StatusNotFound, "not_found")
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}

	scope := "agent"
	wsID := id + "@" + label
	// Keep in lockstep with internal workspace.ResolveLayout and migration 028.
	worktreeDir := fmt.Sprintf("%s/.maquinista/worktrees/%s/%s", repoRoot, scope, id)
	branch := fmt.Sprintf("maquinista/%s/%s", scope, id)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `
		INSERT INTO agent_workspaces (id, agent_id, scope, repo_root, worktree_dir, branch)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		wsID, id, scope, repoRoot, worktreeDir, branch)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "duplicate key") || strings.Contains(msg, "unique constraint") {
			writeJSONStatus(w, http.StatusConflict, map[string]any{
				"error": "label_taken", "workspace_id": wsID,
			})
			return nil
		}
		if strings.Contains(msg, "agent_workspaces_worktree_scope_chk") {
			writeError(w, http.StatusBadRequest, "invalid_shape")
			return nil
		}
		writeError(w, http.StatusInternalServerError, msg)
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE agents SET active_workspace_id = $1 WHERE id = $2`, wsID, id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	_, _ = s.dashRespawn(ctx, id)
	writeJSONStatus(w, http.StatusCreated, map[string]any{
		"workspace": map[string]any{
			"id": wsID, "agent_id": id, "scope": scope, "repo_root": repoRoot,
			"worktree_dir": worktreeDir, "branch": branch,
		},
		"active_workspace_id": wsID,
	})
	return nil
}

func (s *Server) handleDashWorkspaceActivate(w http.ResponseWriter, r *http.Request, _ *Client, id, wsID string) error {
	ctx := r.Context()
	var owner string
	var archivedAt *string
	err := s.pool.QueryRow(ctx,
		`SELECT agent_id, archived_at::text FROM agent_workspaces WHERE id = $1`, wsID).
		Scan(&owner, &archivedAt)
	if err == pgx.ErrNoRows {
		writeError(w, http.StatusNotFound, "workspace_not_found")
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if owner != id {
		writeJSONStatus(w, http.StatusConflict, map[string]any{
			"error": "workspace_owned_by_other_agent", "owner": owner,
		})
		return nil
	}
	if archivedAt != nil {
		writeError(w, http.StatusConflict, "workspace_archived")
		return nil
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE agents SET active_workspace_id = $1 WHERE id = $2`, wsID, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "agent_not_found")
		return nil
	}
	_, _ = s.dashRespawn(ctx, id)
	writeJSON(w, map[string]any{"id": id, "active_workspace_id": wsID})
	return nil
}

func (s *Server) handleDashWorkspaceArchive(w http.ResponseWriter, r *http.Request, _ *Client, id, wsID string) error {
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	defer tx.Rollback(ctx)

	var owner string
	err = tx.QueryRow(ctx, `
		UPDATE agent_workspaces SET archived_at = NOW()
		WHERE id = $1 AND agent_id = $2 AND archived_at IS NULL
		RETURNING agent_id`, wsID, id).Scan(&owner)
	if err == pgx.ErrNoRows {
		writeError(w, http.StatusNotFound, "workspace_not_found_or_archived")
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE agents
		SET active_workspace_id = NULL, workspace_scope = 'shared',
		    workspace_repo_root = NULL
		WHERE id = $1 AND active_workspace_id = $2`, id, wsID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	wasActive := tag.RowsAffected() > 0
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if wasActive {
		_, _ = s.dashRespawn(ctx, id)
	}
	writeJSON(w, map[string]any{
		"id": id, "workspace_id": wsID, "was_active": wasActive,
	})
	return nil
}
