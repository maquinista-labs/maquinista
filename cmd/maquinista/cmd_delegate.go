package main

import (
	"context"
	"fmt"
	"os"

	"github.com/maquinista-labs/maquinista/internal/a2a"
	"github.com/spf13/cobra"
)

var (
	delegateFrom        string
	delegateTo          string
	delegateTask        string
	delegateInstruction string
	delegateMsgID       string
)

var delegateCmd = &cobra.Command{
	Use:   "delegate",
	Short: "Delegate an existing task to a specialist over A2A (coordinator fleet router)",
	Long: `Delegate a task to a specialist agent over the existing A2A mailbox.

The sender's soul must allow delegation (the coordinator template does). The
target becomes the task's durable owner_agent_id and receives one inbox message
carrying the task id. Progress is projected back to the task's origin thread by
the pipeline origin projector; this command does not wait for the specialist.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if delegateTask == "" {
			return fmt.Errorf("--task is required")
		}
		if delegateTo == "" {
			return fmt.Errorf("--to is required")
		}
		if err := connectDB(); err != nil {
			return err
		}
		from := delegateFrom
		if from == "" {
			from = os.Getenv("AGENT_ID")
		}
		if from == "" {
			from = "coordinator"
		}
		d, err := a2a.DelegateTask(context.Background(), pool, a2a.DelegationRequest{
			From:          from,
			To:            delegateTo,
			TaskID:        delegateTask,
			Instruction:   delegateInstruction,
			ExternalMsgID: delegateMsgID,
		})
		if err != nil {
			return err
		}
		fmt.Printf("Delegated %s to %s\nconversation: %s\ninbox: %s\n",
			d.TaskID, d.AgentID, d.ConversationID, d.InboxID)
		return nil
	},
}

func init() {
	delegateCmd.Flags().StringVar(&delegateFrom, "from", "", "delegating agent id (default: $AGENT_ID, else coordinator)")
	delegateCmd.Flags().StringVar(&delegateTo, "to", "", "specialist agent id or handle")
	delegateCmd.Flags().StringVar(&delegateTask, "task", "", "existing task id to delegate")
	delegateCmd.Flags().StringVar(&delegateInstruction, "instruction", "", "goal/instruction for the specialist (default: task body)")
	delegateCmd.Flags().StringVar(&delegateMsgID, "external-msg-id", "", "idempotency key, unique per target (default: delegate:<task>:<target>)")
	rootCmd.AddCommand(delegateCmd)
}
