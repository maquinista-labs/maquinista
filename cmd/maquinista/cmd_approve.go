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

var (
	approveBy      string
	approveForce   bool
	approveHead    bool
	approveReround bool
)

var approveCmd = &cobra.Command{
	Use:   "approve <task-id>",
	Short: "Approve a task: accept its head (→ ready_to_merge) or request another round (→ ready)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}

		resolvedID, err := db.ResolvePartialID(pool, args[0])
		if err != nil {
			return err
		}

		actor := approveBy
		if actor == "" {
			actor = os.Getenv("APPROVER_ID")
		}
		if actor == "" {
			actor = "cli"
		}

		if approveHead && approveReround {
			return fmt.Errorf("--head and --reround are mutually exclusive")
		}
		if approveForce && approveReround {
			return fmt.Errorf("--force applies to changes_requested, --reround to a parked task; pick one decision")
		}

		// Shared verb arm (MAQ-11/MAQ-364): a ready_to_merge task under gh
		// merge mode merges now; a pending_approval task takes the explicit
		// accept-head decision by default, or the another-round decision with
		// --reround. No status falls into an implicit transition.
		tCfg := pipeline.FromEnv()
		prov, perr := pipeline.NewProvider(tCfg.Provider, tCfg.APIKey, pool)
		if perr != nil {
			prov = nil
		}
		mCfg := pipeline.MergeConfigFromEnv()
		mCfg.Gh = gh.New()
		mCfg.SessionName = getSessionName()
		mCfg.KillWindow = tmux.KillWindow
		action := pipeline.ApproveAcceptHead
		if approveReround {
			action = pipeline.ApproveAnotherRound
		}
		out, err := pipeline.ApproveRefWithOptions(context.Background(), pool, mCfg, prov, tCfg.TeamID, resolvedID, "",
			pipeline.ApproveOptions{Action: action, Actor: actor, Force: approveForce})
		if err != nil {
			return err
		}
		if out.Ran {
			fmt.Printf("Merged: %s (PR squash-merged, by %s)\n", resolvedID, actor)
			return nil
		}
		if out.Forced {
			fmt.Printf("Forced: %s (changes_requested → ready_to_merge, by %s)\n", resolvedID, actor)
			return nil
		}
		if out.Accepted {
			heal := "branch current"
			if out.Rematerialized {
				heal = "branch rematerialized once"
			}
			fmt.Printf("Accepted head: %s (pending_approval → ready_to_merge, %s, by %s)\n", resolvedID, heal, actor)
			return nil
		}
		if out.Reround {
			fmt.Printf("Another round: %s (pending_approval → ready, implementor re-dispatched, by %s)\n", resolvedID, actor)
			return nil
		}
		fmt.Printf("No action: %s is %s (approve merges a ready_to_merge task, or decides a pending_approval task with --head/--reround)\n", resolvedID, out.Status)
		return nil
	},
}

var rejectReason string
var rejectBy string

var rejectCmd = &cobra.Command{
	Use:   "reject <task-id>",
	Short: "Reject a pending_approval task",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}

		resolvedID, err := db.ResolvePartialID(pool, args[0])
		if err != nil {
			return err
		}

		actor := rejectBy
		if actor == "" {
			actor = os.Getenv("APPROVER_ID")
		}
		if actor == "" {
			actor = "cli"
		}
		out, err := pipeline.RejectRef(context.Background(), pool, resolvedID, rejectReason, actor)
		if err != nil {
			return err
		}
		if !out.Rejected {
			fmt.Printf("No action: %s is %s (reject only applies to pending_approval)\n", resolvedID, out.Status)
			return nil
		}
		msg := fmt.Sprintf("Rejected: %s", resolvedID)
		if rejectReason != "" {
			msg += fmt.Sprintf(" (%s)", rejectReason)
		}
		fmt.Println(msg)
		return nil
	},
}

var (
	draftReleaseAll     bool
	draftReleaseProject string
)

var draftReleaseCmd = &cobra.Command{
	Use:   "draft-release [task-id]",
	Short: "Release draft tasks for execution",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}

		if draftReleaseAll {
			proj := draftReleaseProject
			if proj == "" {
				proj = os.Getenv("MAQUINISTA_PROJECT")
			}
			if proj == "" {
				return fmt.Errorf("--project is required with --all")
			}

			n, err := db.DraftReleaseAll(pool, proj)
			if err != nil {
				return err
			}
			fmt.Printf("Released %d draft tasks in project %s\n", n, proj)
			return nil
		}

		if len(args) == 0 {
			return fmt.Errorf("specify a task ID or use --all --project <id>")
		}

		resolvedID, err := db.ResolvePartialID(pool, args[0])
		if err != nil {
			return err
		}

		if err := db.DraftRelease(pool, resolvedID); err != nil {
			return err
		}
		fmt.Printf("Released: %s\n", resolvedID)
		return nil
	},
}

func init() {
	approveCmd.Flags().StringVar(&approveBy, "by", "", "approver identity")
	approveCmd.Flags().BoolVar(&approveForce, "force", false, "force-approve a changes_requested task (lift to ready_to_merge and merge in gh mode)")
	approveCmd.Flags().BoolVar(&approveHead, "head", false, "accept the current head: pending_approval → ready_to_merge (default)")
	approveCmd.Flags().BoolVar(&approveReround, "reround", false, "request another round: pending_approval → ready (re-dispatch the implementor)")
	rootCmd.AddCommand(approveCmd)

	rejectCmd.Flags().StringVar(&rejectReason, "reason", "", "rejection reason")
	rejectCmd.Flags().StringVar(&rejectBy, "by", "", "rejecting actor identity")
	rootCmd.AddCommand(rejectCmd)

	draftReleaseCmd.Flags().BoolVar(&draftReleaseAll, "all", false, "release all draft tasks in the project")
	draftReleaseCmd.Flags().StringVar(&draftReleaseProject, "project", "", "project ID (required with --all)")
	rootCmd.AddCommand(draftReleaseCmd)
}
