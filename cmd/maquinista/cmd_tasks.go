package main

import (
	"context"
	"fmt"

	"github.com/maquinista-labs/maquinista/internal/routing"
	"github.com/maquinista-labs/maquinista/internal/tools/tasks"
	"github.com/spf13/cobra"
)

var tasksCmd = &cobra.Command{Use: "tasks", Short: "Typed task DAG ops for skills"}

// resolveOwnerAgentToken resolves --owner-agent (id or handle) to the
// canonical agent id. An unknown non-empty token is an intake error here, not
// an opaque FK violation at insert time.
func resolveOwnerAgentToken(owner string) (string, error) {
	if owner == "" {
		return "", nil
	}
	canonical, err := routing.ResolveAgentByToken(context.Background(), pool, owner)
	if err != nil {
		return "", fmt.Errorf("resolve owner agent %q: %w", owner, err)
	}
	if canonical == "" {
		return "", fmt.Errorf("no such owner agent %q", owner)
	}
	return canonical, nil
}

var (
	tasksCreateID, tasksCreateTitle, tasksCreateBody, tasksCreateRole, tasksCreateWorktree string
	tasksCreateOriginChannel, tasksCreateOriginThreadID, tasksCreateOriginInboxID          string
	tasksCreateOwnerAgentID, tasksCreateStatus                                             string
	tasksCreateOriginChatID                                                                int64
	tasksDepChild, tasksDepParent                                                          string
	tasksPRID, tasksPRURL                                                                  string
	tasksMarkID                                                                            string
)

var tasksCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "CreateTask: insert a task row",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		// Owner is a durable agent id. Accept a handle too (the coordinator
		// often knows the specialist by @handle) and resolve it before the FK.
		owner, err := resolveOwnerAgentToken(tasksCreateOwnerAgentID)
		if err != nil {
			return err
		}
		t := tasks.Task{
			ID: tasksCreateID, Title: tasksCreateTitle, Body: tasksCreateBody,
			Role: tasksCreateRole,
			OriginChannel:  tasksCreateOriginChannel,
			OriginThreadID: tasksCreateOriginThreadID,
			OwnerAgentID:   owner,
			Status:         tasksCreateStatus,
		}
		if tasksCreateWorktree != "" {
			t.WorktreePath = &tasksCreateWorktree
		}
		if tasksCreateOriginChatID != 0 {
			t.OriginChatID = &tasksCreateOriginChatID
		}
		if tasksCreateOriginInboxID != "" {
			t.OriginInboxID = &tasksCreateOriginInboxID
		}
		id, err := tasks.CreateTask(context.Background(), pool, t)
		if err != nil {
			return err
		}
		if id != t.ID {
			// The origin inbox already owns a task (intake retry): report the
			// existing id so the coordinator defers to the same task.
			fmt.Printf("Task already exists for this ask: %s\n", id)
			return nil
		}
		fmt.Printf("Created: %s\n", id)
		return nil
	},
}

var tasksAddDepCmd = &cobra.Command{
	Use:   "add-dep",
	Short: "AddDep: child depends on parent",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		return tasks.AddDep(context.Background(), pool, tasksDepChild, tasksDepParent)
	},
}

var tasksValidateCmd = &cobra.Command{
	Use:   "validate",
	Short: "ValidateDAG: fail if any cycle exists",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		if err := tasks.ValidateDAG(context.Background(), pool); err != nil {
			return err
		}
		fmt.Println("DAG is acyclic.")
		return nil
	},
}

var tasksSetPRCmd = &cobra.Command{
	Use:   "set-pr",
	Short: "SetPRUrl: record PR url + flip to 'review'/'open'; keeps ready_to_merge (MAQ-325)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		return tasks.SetPRUrl(context.Background(), pool, tasksPRID, tasksPRURL)
	},
}

var tasksMarkMergedCmd = &cobra.Command{
	Use:   "mark-merged <id>",
	Args:  cobra.ExactArgs(1),
	Short: "MarkMerged: pr_state=merged, status=done (cascades readiness)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		return tasks.MarkMerged(context.Background(), pool, args[0])
	},
}

var tasksMarkClosedCmd = &cobra.Command{
	Use:   "mark-closed <id>",
	Args:  cobra.ExactArgs(1),
	Short: "MarkClosed: pr_state=closed, status=failed",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		return tasks.MarkClosed(context.Background(), pool, args[0])
	},
}

var tasksReleaseCmd = &cobra.Command{
	Use:   "release <task-id>",
	Args:  cobra.ExactArgs(1),
	Short: "Release: retire the task's live implementor row (end-of-turn cleanup)",
	Long:  "Retire the task's live implementor agents row so the review dispatch can spawn (uq_agents_task_live). Task status is untouched; idempotent.",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		n, err := tasks.Release(context.Background(), pool, args[0])
		if err != nil {
			return err
		}
		if n == 0 {
			fmt.Println("no live implementor row for this task (already released)")
		} else {
			fmt.Printf("✓ released %d implementor row(s) for %s\n", n, args[0])
		}
		return nil
	},
}

func init() {
	tasksCreateCmd.Flags().StringVar(&tasksCreateID, "id", "", "")
	tasksCreateCmd.Flags().StringVar(&tasksCreateTitle, "title", "", "")
	tasksCreateCmd.Flags().StringVar(&tasksCreateBody, "body", "", "")
	tasksCreateCmd.Flags().StringVar(&tasksCreateRole, "role", "executor", "")
	tasksCreateCmd.Flags().StringVar(&tasksCreateWorktree, "worktree", "", "")
	tasksCreateCmd.Flags().StringVar(&tasksCreateOriginChannel, "origin-channel", "", "origin channel (telegram | dashboard | …)")
	tasksCreateCmd.Flags().Int64Var(&tasksCreateOriginChatID, "origin-chat-id", 0, "origin Telegram chat id")
	tasksCreateCmd.Flags().StringVar(&tasksCreateOriginThreadID, "origin-thread-id", "", "origin Telegram thread id")
	tasksCreateCmd.Flags().StringVar(&tasksCreateOriginInboxID, "origin-inbox-id", "", "origin agent_inbox row UUID")
	tasksCreateCmd.Flags().StringVar(&tasksCreateOwnerAgentID, "owner-agent", "", "durable owner agent id (specialist the coordinator defers to)")
	tasksCreateCmd.Flags().StringVar(&tasksCreateStatus, "status", "", "initial status (ready | draft | …); empty keeps pending")

	tasksAddDepCmd.Flags().StringVar(&tasksDepChild, "child", "", "")
	tasksAddDepCmd.Flags().StringVar(&tasksDepParent, "parent", "", "")

	tasksSetPRCmd.Flags().StringVar(&tasksPRID, "id", "", "")
	tasksSetPRCmd.Flags().StringVar(&tasksPRURL, "url", "", "")

	tasksCmd.AddCommand(tasksCreateCmd, tasksAddDepCmd, tasksValidateCmd,
		tasksSetPRCmd, tasksMarkMergedCmd, tasksMarkClosedCmd,
		tasksMarkReviewCmd, tasksByPRCmd, tasksReleaseCmd)
	rootCmd.AddCommand(tasksCmd)
}

var tasksMarkReviewCmd = &cobra.Command{
	Use:   "mark-review <id>",
	Args:  cobra.ExactArgs(1),
	Short: "MarkReview: flip status='review' (idempotent safety net)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		return tasks.MarkReview(context.Background(), pool, args[0])
	},
}

var tasksByPRURL string

var tasksByPRCmd = &cobra.Command{
	Use:   "by-pr",
	Short: "Resolve a task id from a PR URL",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		id, err := tasks.TaskByPR(context.Background(), pool, tasksByPRURL)
		if err != nil {
			return err
		}
		fmt.Println(id)
		return nil
	},
}

func init() {
	tasksByPRCmd.Flags().StringVar(&tasksByPRURL, "url", "", "PR URL to look up")
}
