package main

import (
	"context"
	"fmt"
	"os"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/spf13/cobra"
)

var requeueBy string

var requeueCmd = &cobra.Command{
	Use:   "requeue <task-id>",
	Short: "Requeue a pending_approval task back to ready",
	Long: `Sanctioned manual re-entry after a needs-human park (MAQ-40).

Moves the task from pending_approval back to ready — and only from there
(approve/reject stay the terminal exits). The worktree and branch are
preserved, so the next implementor round updates the same PR instead of
starting a duplicate. A journal entry records who requeued; a courtesy
note lands in the Pipeline topic.

A task parked by a REFUSED claim has no worktree, and flipping it to ready
as-is only parks it again. For those the requeue re-reads MAQUINISTA_REPOS,
resolves the ticket's repo:<slug> and provisions the worktree BEFORE the
task becomes ready; if the registry is still wrong the command fails and the
task stays parked, naming what is missing. Inline MAQUINISTA_REPOS is fixed
at process start, so an inline edit needs a daemon restart; the @file form is
re-read per attempt.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}

		resolvedID, err := db.ResolvePartialID(pool, args[0])
		if err != nil {
			return err
		}

		actor := requeueBy
		if actor == "" {
			actor = os.Getenv("APPROVER_ID")
		}
		if actor == "" {
			actor = "cli"
		}

		out, err := pipeline.RequeueParkedClaim(context.Background(), pool, resolvedID, actor)
		if err != nil {
			return err
		}

		// Courtesy note for the Pipeline topic — the state change above is
		// the system of record, a failed notify must not fail the requeue.
		if out.Provisioned {
			pipeline.NotifyTaskf(context.Background(), pool, resolvedID,
				"🔄 Re-armed — %s: requeued to ready by %s — worktree provisioned from repo:%s (%s), so the claim re-enters instead of parking again.",
				resolvedID, actor, out.RepoSlug, out.WorktreePath)
			fmt.Printf("Requeued: %s (by %s) — worktree provisioned from repo:%s: %s\n",
				resolvedID, actor, out.RepoSlug, out.WorktreePath)
			return nil
		}

		pipeline.NotifyTaskf(context.Background(), pool, resolvedID,
			"🔄 Re-armed — %s: requeued to ready by %s — needs-human park released, next round updates the same PR.",
			resolvedID, actor)

		fmt.Printf("Requeued: %s (by %s)\n", resolvedID, actor)
		return nil
	},
}

func init() {
	requeueCmd.Flags().StringVar(&requeueBy, "by", "", "operator identity (journal traceability)")
	rootCmd.AddCommand(requeueCmd)
}
