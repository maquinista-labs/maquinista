package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/maquinista-labs/maquinista/internal/gh"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/spf13/cobra"
)

var outboxDrainCmd = &cobra.Command{
	Use:   "outbox-drain",
	Short: "Run the work-plane outbox drainer (open_pr intents)",
	Long: `Claims task_outbox rows (FOR UPDATE SKIP LOCKED, per-task single-flight)
and executes the owed side effect: for each ready_to_merge task it adopts
an already-open PR on the task's branch or creates one, then records the
PR URL — at-least-once, idempotent. NOTIFY task_outbox_new is the fast
path; the poll interval is the fallback (and the post-restart catch-up).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigCh
			log.Println("outbox drain: shutdown requested")
			cancel()
		}()

		log.Println("outbox drain: starting")
		return pipeline.RunOutboxDrain(ctx, pool, gh.New(), pipeline.DefaultOutboxConfig())
	},
}

func init() {
	rootCmd.AddCommand(outboxDrainCmd)
}