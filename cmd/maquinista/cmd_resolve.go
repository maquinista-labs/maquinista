package main

import (
	"context"
	"fmt"
	"os"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/gh"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/tmux"
	"github.com/spf13/cobra"
)

var resolveBy string

var resolveCmd = &cobra.Command{
	Use:   "resolve <task-id>",
	Short: "Resolve a parked task: finish a merged PR, re-arm, or reopen",
	Long: `The sanctioned resolve transition (MAQ-533).

For a pending_approval task whose PR is already MERGED, resolve accepts the
current head and completes the merge path's already-merged short-circuit —
the task reaches done without update-branch, gates or hand SQL.

Otherwise resolve re-arms a parked pending_approval task to ready (the same
guarded transition as the operator Resolve action), or reopens a failed task.
A ready_to_merge task in gh merge mode runs the normal approve merge arm.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		resolvedID, err := db.ResolvePartialID(pool, args[0])
		if err != nil {
			return err
		}
		actor := resolveBy
		if actor == "" {
			actor = os.Getenv("APPROVER_ID")
		}
		if actor == "" {
			actor = "cli"
		}

		tCfg := pipeline.FromEnv()
		prov, perr := pipeline.NewProvider(tCfg.Provider, tCfg.APIKey)
		if perr != nil {
			prov = nil
		}
		mCfg := pipeline.MergeConfigFromEnv()
		mCfg.Gh = gh.New()
		mCfg.SessionName = getSessionName()
		mCfg.KillWindow = tmux.KillWindow

		out, err := pipeline.ResolveTask(context.Background(), pool, mCfg, prov, tCfg.TeamID, resolvedID, actor)
		if err != nil {
			return err
		}
		switch {
		case out.Merged:
			fmt.Printf("Resolved: %s (PR merged — task is done, by %s)\n", out.TaskID, actor)
		case out.Rearmed:
			fmt.Printf("Re-armed: %s (pending_approval → ready, by %s)\n", out.TaskID, actor)
		case out.Reopened:
			fmt.Printf("Reopened: %s (failed → ready, by %s)\n", out.TaskID, actor)
		default:
			fmt.Printf("No action: %s is %s\n", out.TaskID, out.Status)
		}
		return nil
	},
}

func init() {
	resolveCmd.Flags().StringVar(&resolveBy, "by", "", "operator identity")
	rootCmd.AddCommand(resolveCmd)
}
