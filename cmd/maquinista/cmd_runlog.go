package main

import (
	"fmt"
	"os"
	"path/filepath"
	"text/tabwriter"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/spf13/cobra"
)

// runlog (ADR-0016 R-08): read paths over the task_run_logs rows — the
// run-log is DB state, captured by the guarded done-transition. The
// dashboard task-detail render is the MAQ-58 hook point; these commands
// are the terminal surface.
//
//   maquinista runlog list
//   maquinista runlog show <task-id>
//   maquinista runlog export <task-id> [--out docs/run-logs/x.md]

var (
	runlogLimit    int
	runlogOutPath  string
	runlogOutForce bool
)

var runlogCmd = &cobra.Command{
	Use:   "runlog",
	Short: "Run-log rows (ADR-0016 R-08): list / show / export",
	Long: `Read paths over task_run_logs — the run-log as Postgres state
(ADR-0016 decision 7). One row per task, captured by the pipeline at the
guarded done transition (exactly-once); the manual mark-merged door is
idempotent against it.

  maquinista runlog list              newest rows first
  maquinista runlog show <task-id>    print the generated markdown body
  maquinista runlog export <task-id>  write the body to a file (native-task
                                      archive export: the file is GENERATED
                                      from the row, so row and file cannot drift)`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		rows, err := db.RunLogList(pool, runlogLimit)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Println("No run-log rows.")
			return nil
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "TASK\tISSUE\tREPO\tBRANCH\tPR\tVERDICT\tCAPTURED")
		for _, r := range rows {
			issue := "—"
			if r.IssueKey != nil && *r.IssueKey != "" {
				issue = *r.IssueKey
			}
			repo := r.RepoSlug
			if repo == "" {
				repo = "(default)"
			}
			branch := r.Branch
			if branch == "" {
				branch = "—"
			}
			pr := r.PRURL
			if pr == "" {
				pr = "—"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				r.TaskID, issue, repo, branch, pr, r.Verdict,
				r.CreatedAt.Local().Format("2006-01-02 15:04"))
		}
		return w.Flush()
	},
}

var runlogShowCmd = &cobra.Command{
	Use:   "show <task-id>",
	Short: "Print the run-log body for a task",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		r, err := db.RunLogForTask(pool, args[0])
		if err != nil {
			return err
		}
		if r == nil {
			return fmt.Errorf("no run-log row for task %s (captured at the done transition)", args[0])
		}
		fmt.Print(r.Body)
		return nil
	},
}

var runlogExportCmd = &cobra.Command{
	Use:   "export <task-id>",
	Short: "Write the run-log markdown file from the row (native-task archive export)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		r, err := db.RunLogForTask(pool, args[0])
		if err != nil {
			return err
		}
		if r == nil {
			return fmt.Errorf("no run-log row for task %s (captured at the done transition)", args[0])
		}
		out := runlogOutPath
		if out == "" {
			out = filepath.Join("docs", "run-logs", pipeline.RunLogFileName(r))
		}
		if !runlogOutForce {
			if _, err := os.Stat(out); err == nil {
				return fmt.Errorf("%s exists (use --force to overwrite — the file is generated, overwriting is safe)", out)
			}
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		// The file is generated state: these bytes are the row's body
		// column verbatim — row and archive cannot drift (AC3).
		if err := os.WriteFile(out, []byte(r.Body), 0o644); err != nil {
			return err
		}
		fmt.Println(out)
		return nil
	},
}

func init() {
	runlogCmd.Flags().IntVar(&runlogLimit, "limit", 25, "max rows")
	runlogExportCmd.Flags().StringVar(&runlogOutPath, "out", "", "target file (default docs/run-logs/<date>-<issue>-<slug>.md)")
	runlogExportCmd.Flags().BoolVar(&runlogOutForce, "force", false, "overwrite an existing file (the file is generated)")
	runlogCmd.AddCommand(runlogShowCmd, runlogExportCmd)
	rootCmd.AddCommand(runlogCmd)
}
