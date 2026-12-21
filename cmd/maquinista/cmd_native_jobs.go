package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/maquinista-labs/maquinista/internal/nativejobs"
	"github.com/spf13/cobra"
)

var nativeJobsFallbackJob string

var nativeJobsCmd = &cobra.Command{
	Use:   "native-jobs",
	Short: "Inspect daemon-owned recurring job heartbeats (MAQ-432)",
}

var nativeJobsStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show native job heartbeats, or ask whether a job's external fallback should run",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		ctx := context.Background()
		if nativeJobsFallbackJob != "" {
			fb := nativejobs.ShouldFallback(ctx, pool, nativeJobsFallbackJob, time.Now())
			if fb {
				fmt.Println("fallback")
			} else {
				fmt.Println("primary")
			}
			return nil
		}
		rows, err := nativejobs.ListHeartbeats(ctx, pool)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	},
}

func init() {
	nativeJobsStatusCmd.Flags().StringVar(&nativeJobsFallbackJob, "fallback", "", "print whether external fallback should run for this job (primary|fallback)")
	nativeJobsCmd.AddCommand(nativeJobsStatusCmd)
	rootCmd.AddCommand(nativeJobsCmd)
}
