package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/sandbox/disk"
	"github.com/spf13/cobra"
)

var (
	sandboxDirFlag string
	sandboxJSON    bool
	sandboxGCMin   string
	sandboxGCYes   bool
)

// resolveSandboxDir: --dir flag > MAQUINISTA_SANDBOX_DIR env > config default
// (<MAQUINISTA_DIR>/sandbox, ADR-0010 store layout).
func resolveSandboxDir() string {
	if sandboxDirFlag != "" {
		return sandboxDirFlag
	}
	if s := os.Getenv("MAQUINISTA_SANDBOX_DIR"); s != "" {
		return s
	}
	if cfg, err := config.Load(); err == nil && cfg != nil && cfg.SandboxDir != "" {
		return cfg.SandboxDir
	}
	return "~/.maquinista/sandbox"
}

var sandboxCmd = &cobra.Command{
	Use:   "sandbox",
	Short: "Sandbox substrate operations: per-agent overlay disks today, VMs in later phases (ADR-0010)",
}

var sandboxDiskCmd = &cobra.Command{
	Use:   "disk",
	Short: "Per-agent overlay disks: sparse images under <sandbox>/overlay",
	Long: `Per-agent writable overlay images (plans/draft/sandbox-deployment.md §4).

The base rootfs is read-only and shared; each agent gets a private sparse
overlay at <sandbox>/overlay/<agentID>.img. Apparent size is budgeted, bytes
are charged only as the agent writes. The tmux backend never allocates one.

  maquinista sandbox disk ls
  maquinista sandbox disk gc --min-age 24h          # dry run
  maquinista sandbox disk gc --min-age 24h --yes    # apply`,
}

var sandboxDiskLsCmd = &cobra.Command{
	Use:   "ls",
	Short: "List overlay images with allocated vs apparent bytes",
	RunE: func(cmd *cobra.Command, args []string) error {
		store := disk.NewStore(resolveSandboxDir())
		files, err := store.List()
		if err != nil {
			return err
		}
		st, err := store.Stats()
		if err != nil {
			return err
		}
		if sandboxJSON {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"dir":   store.OverlayDir(),
				"stats": st,
				"files": files,
			})
		}
		w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintf(w, "AGENT\tAPPARENT\tALLOCATED\tMODIFIED\n")
		for _, f := range files {
			fmt.Fprintf(w, "%s\t%d\t%d\t%s\n", f.AgentID, f.Apparent, f.Allocated,
				f.ModTime.Format("2006-01-02 15:04"))
		}
		fmt.Fprintf(w, "TOTAL (%d)\t%d\t%d\tfree %d\n", st.Files, st.Apparent, st.Allocated, st.Free)
		return w.Flush()
	},
}

var sandboxDiskGcCmd = &cobra.Command{
	Use:   "gc",
	Short: "Remove overlay images for missing agents older than --min-age (dry run unless --yes)",
	RunE: func(cmd *cobra.Command, args []string) error {
		minAge, err := time.ParseDuration(sandboxGCMin)
		if err != nil {
			return fmt.Errorf("--min-age must be a duration (got %q): %w", sandboxGCMin, err)
		}
		if err := connectDB(); err != nil {
			return err
		}
		active, err := listAgentIDs(context.Background())
		if err != nil {
			return err
		}

		store := disk.NewStore(resolveSandboxDir())
		// Dry run: list candidates without removing (GC with empty result is
		// not enough — operators need to see what WOULD go).
		files, err := store.List()
		if err != nil {
			return err
		}
		cutoff := time.Now().Add(-minAge)
		var candidates []disk.FileInfo
		for _, f := range files {
			if !active[f.AgentID] && f.ModTime.Before(cutoff) {
				candidates = append(candidates, f)
			}
		}
		if !sandboxGCYes {
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			fmt.Fprintf(w, "AGENT\tAPPARENT\tALLOCATED\tMODIFIED\n")
			var app, alloc int64
			for _, f := range candidates {
				fmt.Fprintf(w, "%s\t%d\t%d\t%s\n", f.AgentID, f.Apparent, f.Allocated,
					f.ModTime.Format("2006-01-02 15:04"))
				app += f.Apparent
				alloc += f.Allocated
			}
			fmt.Fprintf(w, "WOULD REMOVE %d\tparent %d\tparent %d\t(active agents: %d)\n",
				len(candidates), app, alloc, len(active))
			return w.Flush()
		}

		removed, err := store.GC(minAge, active)
		if err != nil {
			return err
		}
		var alloc int64
		for _, r := range removed {
			alloc += r.Allocated
		}
		fmt.Printf("removed %d overlay(s), freed %d allocated bytes (active agents: %d)\n",
			len(removed), alloc, len(active))
		return nil
	},
}

// listAgentIDs loads the GC active set: every agent row that still exists.
// Status is deliberately ignored — a stopped/hibernated agent keeps its disk.
func listAgentIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := pool.Query(ctx, `SELECT id FROM agents`)
	if err != nil {
		return nil, fmt.Errorf("listing agents: %w", err)
	}
	defer rows.Close()
	active := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		active[strings.TrimSpace(id)] = true
	}
	return active, rows.Err()
}

func init() {
	sandboxCmd.AddCommand(sandboxDiskCmd)
	sandboxDiskCmd.AddCommand(sandboxDiskLsCmd)
	sandboxDiskCmd.AddCommand(sandboxDiskGcCmd)

	sandboxDiskCmd.PersistentFlags().StringVar(&sandboxDirFlag, "dir", "",
		"sandbox dir (overrides MAQUINISTA_SANDBOX_DIR)")
	sandboxDiskLsCmd.Flags().BoolVar(&sandboxJSON, "json", false, "emit JSON")
	sandboxDiskGcCmd.Flags().StringVar(&sandboxGCMin, "min-age", "24h",
		"only remove overlays untouched for at least this long")
	sandboxDiskGcCmd.Flags().BoolVar(&sandboxGCYes, "yes", false,
		"apply (default is a dry run)")

	rootCmd.AddCommand(sandboxCmd)
}
