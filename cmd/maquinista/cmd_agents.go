package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/tui"
	"github.com/spf13/cobra"
)

var (
	agentsWatch bool
	agentsJSON  bool
)

var agentsCmd = &cobra.Command{
	Use:   "agents",
	Short: "Show running agents + what they own",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}

		if agentsWatch {
			return watchAgents()
		}
		if agentsJSON {
			return printAgentsJSON()
		}

		return printAgents()
	},
}

func init() {
	agentsCmd.Flags().BoolVar(&agentsWatch, "watch", false, "refresh every 2s")
	agentsCmd.Flags().BoolVar(&agentsJSON, "json", false, "print the delegation directory as JSON (handles, roles, repos)")
	rootCmd.AddCommand(agentsCmd)
}

func printAgents() error {
	agents, err := db.ListAgents(pool)
	if err != nil {
		return err
	}

	if len(agents) == 0 {
		fmt.Println("No agents.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "  \tAGENT\tSTATUS\tTASK\tBRANCH\tLAST SEEN\n")
	for _, a := range agents {
		sym := "○"
		if a.Status == "working" {
			sym = "●"
		}
		taskID := "—"
		if a.TaskID != nil {
			taskID = *a.TaskID
		}
		branch := "—"
		if a.Branch != nil {
			branch = *a.Branch
		}
		lastSeen := "—"
		if a.LastSeen != nil {
			lastSeen = relativeTime(*a.LastSeen)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", sym, a.ID, a.Status, taskID, branch, lastSeen)
	}
	w.Flush()
	return nil
}

// agentDirectoryEntry is the coordinator-facing fleet directory: the fields
// needed to choose a specialist (handle/id, role, project repo) without
// scraping the human table.
type agentDirectoryEntry struct {
	ID       string  `json:"id"`
	Handle   string  `json:"handle,omitempty"`
	Role     string  `json:"role"`
	SoulRole string  `json:"soul_role,omitempty"`
	Status   string  `json:"status"`
	TaskID   string  `json:"task_id,omitempty"`
	RepoRoot string  `json:"repo_root,omitempty"`
	LastSeen *string `json:"last_seen,omitempty"`
}

func printAgentsJSON() error {
	rows, err := pool.Query(context.Background(), `
		SELECT a.id, COALESCE(a.handle, ''), a.role, COALESCE(s.role, ''),
		       a.status, COALESCE(a.task_id::text, ''),
		       COALESCE(NULLIF(a.workspace_repo_root, ''), NULLIF(a.cwd, ''), ''),
		       a.last_seen
		FROM agents a
		LEFT JOIN agent_souls s ON s.agent_id = a.id
		WHERE a.task_id IS NULL
		  AND a.status <> 'archived'
		  AND a.role NOT IN ('notifier', 'hook')
		ORDER BY COALESCE(a.handle, a.id)
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []agentDirectoryEntry{}
	for rows.Next() {
		var e agentDirectoryEntry
		var lastSeen *time.Time
		if err := rows.Scan(&e.ID, &e.Handle, &e.Role, &e.SoulRole,
			&e.Status, &e.TaskID, &e.RepoRoot, &lastSeen); err != nil {
			return err
		}
		if lastSeen != nil {
			s := lastSeen.UTC().Format(time.RFC3339)
			e.LastSeen = &s
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func watchAgents() error {
	return tui.Run(pool)
}

func relativeTime(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
}
