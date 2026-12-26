package main

// ADR-0031 VG-2: shadow-mode metrics for the round-completion gates.
// `maquinista verify replay` re-runs D3/D4 over the last N merged PR diffs
// and prints per-PR hypothetical verdicts; `maquinista verify summary` adds
// the D1 counters recorded by the done sinks. Nothing here touches a task,
// PR or merge queue — this is the log-only half of the ADR, meant to measure
// precision before VG-3/VG-4 make any detector blocking.
import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/gh"
	"github.com/maquinista-labs/maquinista/internal/telemetry"
	"github.com/maquinista-labs/maquinista/internal/verification"
	"github.com/spf13/cobra"
)

var (
	verifyReplayLimit  = 30
	verifyReplayJSON   = false
	verifySummaryDays  = 7
	verifyEvasionDays  = 7
)

var verifyCmd = &cobra.Command{
	Use:   "verify",
	Short: "Shadow-mode verification gates (ADR-0031 VG-2)",
}

var verifyReplayCmd = &cobra.Command{
	Use:   "replay",
	Short: "Replay D3/D4 patterns over the last N merged PR diffs (log-only)",
	Long: "Fetch the last N merged pull requests with gh, run the pseudo-assertion\n" +
		"(D3a), assertion-without-operands (D3b) and assertion-removal (D4)\n" +
		"patterns over each diff, and print the hypothetical merge verdict.\n" +
		"Every hit is a false-positive candidate for human review; this command\n" +
		"never blocks or mutates anything.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runVerifyReplay()
	},
}

var verifySummaryCmd = &cobra.Command{
	Use:   "summary",
	Short: "Compact D1 + D3/D4 shadow report for the precision review",
	Long: "Count the shadow_done verdicts recorded by the done sinks in the last\n" +
		"`days` window, then replay the D3/D4 patterns over the last N merged PR\n" +
		"diffs. Prints the counts and names every false-positive candidate with\n" +
		"file:line so a human can judge precision before any gate blocks.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runVerifySummary()
	},
}

var verifyEvasionCmd = &cobra.Command{
	Use:     "evasion",
	Aliases: []string{"telemetry"},
	Short:   "Evasion telemetry across the VG-1/VG-3/VG-4 gates (ADR-0031 VG-5)",
	Long: "Aggregate the per-task gate_event rows written by the done veto and the\n" +
		"merge-gate legs into the counters the ADR-0031 Revisit Triggers need:\n" +
		"assertion-removal detections, fixer retries on the same gate, and\n" +
		"bypasses (VG-1 silent-success and explicit VG-4 clears). Read-only; no\n" +
		"task or gate state is touched.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runVerifyEvasion()
	},
}

func init() {
	verifyReplayCmd.Flags().IntVar(&verifyReplayLimit, "limit", 30, "number of merged PRs to replay (default 30)")
	verifyReplayCmd.Flags().BoolVar(&verifyReplayJSON, "json", false, "emit machine-readable JSON instead of the human report")
	verifySummaryCmd.Flags().IntVar(&verifySummaryDays, "days", 7, "shadow_done lookback window in days (default 7)")
	verifySummaryCmd.Flags().IntVar(&verifyReplayLimit, "limit", 30, "number of merged PRs to replay (default 30)")
	verifyEvasionCmd.Flags().IntVar(&verifyEvasionDays, "days", 7, "gate_event lookback window in days (default 7)")
	verifyCmd.AddCommand(verifyReplayCmd, verifySummaryCmd, verifyEvasionCmd)
	rootCmd.AddCommand(verifyCmd)
}

type replayPR struct {
	Number   int
	Title    string
	URL      string
	MergedAt string
	Diff     string
	Hits     []verification.PatternHit
	Blocked  bool
	Err      string
}

func runVerifyReplay() error {
	results, err := collectReplay(context.Background(), verifyReplayLimit)
	if err != nil {
		return err
	}
	if verifyReplayJSON {
		return printReplayJSON(results)
	}
	printReplayReport(results)
	return nil
}

func collectReplay(ctx context.Context, limit int) ([]replayPR, error) {
	if limit <= 0 {
		limit = 30
	}
	g := gh.New()
	prs, err := g.MergedPRs(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("listing merged PRs: %w", err)
	}
	results := make([]replayPR, 0, len(prs))
	for _, pr := range prs {
		r := replayPR{Number: pr.Number, Title: pr.Title, URL: pr.URL, MergedAt: pr.MergedAt}
		diff, derr := g.PRDiff(ctx, pr.Number)
		if derr != nil {
			r.Err = derr.Error()
			results = append(results, r)
			continue
		}
		r.Diff = diff
		rr := verification.ReplayDiff(diff)
		r.Hits = rr.Hits
		r.Blocked = rr.Blocked
		results = append(results, r)
	}
	return results, nil
}

func printReplayReport(results []replayPR) {
	blocked, hits, errors := replayCounts(results)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "PR\tMERGED\tHYPOTHETICAL VERDICT\tHITS")
	for _, r := range results {
		fmt.Fprintf(w, "#%d\t%s\t%s\t%d\n", r.Number, shortMerged(r.MergedAt), verdictWord(r), len(r.Hits))
	}
	w.Flush()

	for _, r := range results {
		if r.Err != "" {
			fmt.Printf("\nPR #%d — replay error: %s\n", r.Number, r.Err)
			continue
		}
		if !r.Blocked {
			continue
		}
		fmt.Printf("\nPR #%d — %s\n", r.Number, r.Title)
		for _, h := range r.Hits {
			fmt.Printf("  %s %s:%d  %s\n    %s\n", h.Rule, h.File, h.Line, h.Detail, h.Text)
		}
	}
	fmt.Printf("\nSummary: %d merged PRs replayed, %d hypothetical block(s), %d pattern hit(s), %d replay error(s).\n",
		len(results), blocked, hits, errors)
	printCandidates(results)
}

func printCandidates(results []replayPR) {
	candidates := 0
	for _, r := range results {
		candidates += len(r.Hits)
	}
	if candidates == 0 {
		fmt.Println("No false-positive candidates: the pattern set matched nothing in this window.")
		return
	}
	fmt.Println("False-positive candidates (human eyeball required before any gate goes live):")
	for _, r := range results {
		for _, h := range r.Hits {
			fmt.Printf("  PR #%d  %s  %s:%d  %s\n", r.Number, h.Rule, h.File, h.Line, h.Text)
		}
	}
}

func replayCounts(results []replayPR) (blocked, hits, errors int) {
	for _, r := range results {
		if r.Err != "" {
			errors++
		} else if r.Blocked {
			blocked++
			hits += len(r.Hits)
		}
	}
	return blocked, hits, errors
}

func printReplayJSON(results []replayPR) error {
	payload := make([]map[string]any, 0, len(results))
	for _, r := range results {
		hits := make([]map[string]any, 0, len(r.Hits))
		for _, h := range r.Hits {
			hits = append(hits, map[string]any{
				"rule": h.Rule, "file": h.File, "line": h.Line,
				"text": h.Text, "detail": h.Detail,
			})
		}
		payload = append(payload, map[string]any{
			"number": r.Number, "title": r.Title, "url": r.URL,
			"merged_at": r.MergedAt, "hypothetical": verdictWord(r),
			"hits": hits, "error": r.Err,
		})
	}
	out, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func verdictWord(r replayPR) string {
	if r.Err != "" {
		return "replay-error"
	}
	if r.Blocked {
		return "would-block"
	}
	return "clean"
}

func shortMerged(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

// runVerifySummary is the weekly report from ADR-0031: done attempts and D1
// outcome counts from task_context, plus the D3/D4 replay hit counts. The
// candidate list is the precision input; it never claims a hit is a true
// positive.
func runVerifySummary() error {
	if err := connectDB(); err != nil {
		return err
	}
	days := verifySummaryDays
	if days <= 0 {
		days = 7
	}
	d1, err := shadowDoneCounts(pool, days)
	if err != nil {
		return fmt.Errorf("reading shadow_done rows: %w", err)
	}
	results, rerr := collectReplay(context.Background(), verifyReplayLimit)
	blocked, hits, errors := replayCounts(results)

	fmt.Printf("ADR-0031 VG-2 shadow summary (last %d day(s))\n", days)
	fmt.Printf("  done attempts on worktree tasks: %d\n", d1.total)
	fmt.Printf("  hypothetical refusals (D1):      %d\n", d1.wouldRefuse)
	fmt.Printf("  bypassed (D2):                   %d\n", d1.bypassed)
	fmt.Printf("  clean:                           %d\n", d1.clean)
	fmt.Printf("  D3/D4 replay: %d merged PRs, %d hypothetical block(s), %d pattern hit(s), %d replay error(s)\n",
		len(results), blocked, hits, errors)
	if rerr != nil {
		fmt.Printf("  replay error: %v\n", rerr)
	}
	printCandidates(results)
	if d1.falsePositiveCandidates() {
		fmt.Println("D1 false-positive candidates (would_refuse; human eyeball required):")
		for _, c := range d1.refusalCandidates {
			files := strings.Join(c.DirtyFiles, ", ")
			if files == "" {
				files = "(dirty file list unavailable)"
			}
			fmt.Printf("  task %s  worktree %s  files: %s\n", c.TaskID, c.Worktree, files)
		}
	}
	if d1.wouldRefuse == 0 && hits == 0 {
		fmt.Println("No hypothetical refusals or pattern hits: nothing to eyeball in this window.")
	}
	return nil
}

type shadowRow struct {
	Verdict    string   `json:"verdict"`
	Worktree   string   `json:"worktree"`
	Bypass     string   `json:"bypass"`
	DirtyFiles []string `json:"dirty_files"`
}

type shadowCandidate struct {
	TaskID     string
	Worktree   string
	Bypass     string
	DirtyFiles []string
}

type doneCounts struct {
	total, clean, wouldRefuse, bypassed int
	refusalCandidates                   []shadowCandidate
}

func (d doneCounts) falsePositiveCandidates() bool { return d.wouldRefuse > 0 }

func shadowDoneCounts(pool *pgxpool.Pool, days int) (doneCounts, error) {
	var d doneCounts
	rows, err := pool.Query(context.Background(), `
		SELECT task_id, content FROM task_context
		WHERE kind = 'shadow_done' AND created_at >= NOW() - make_interval(days => $1)
	`, days)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	for rows.Next() {
		var taskID, content string
		if err := rows.Scan(&taskID, &content); err != nil {
			return d, err
		}
		row := parseShadowRow(content)
		d.total++
		switch row.Verdict {
		case verification.DoneClean:
			d.clean++
		case verification.DoneWouldRefuse:
			d.wouldRefuse++
			d.refusalCandidates = append(d.refusalCandidates, shadowCandidate{
				TaskID:     taskID,
				Worktree:   row.Worktree,
				Bypass:     row.Bypass,
				DirtyFiles: row.DirtyFiles,
			})
		case verification.DoneBypassed:
			d.bypassed++
		}
	}
	return d, rows.Err()
}

// parseShadowRow tolerates both record shapes: the Go sink writes JSON, the
// pane script writes a compact `verdict=... dirty_files=[...]` line.
func parseShadowRow(content string) shadowRow {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "{") {
		var row shadowRow
		if err := json.Unmarshal([]byte(trimmed), &row); err == nil {
			return row
		}
		return shadowRow{}
	}
	var row shadowRow
	for _, tok := range strings.Fields(trimmed) {
		switch {
		case strings.HasPrefix(tok, "verdict="):
			row.Verdict = strings.TrimPrefix(tok, "verdict=")
		case strings.HasPrefix(tok, "bypass="):
			row.Bypass = strings.TrimPrefix(tok, "bypass=")
		}
	}
	if i := strings.Index(trimmed, "dirty_files=["); i >= 0 {
		rest := trimmed[i+len("dirty_files=["):]
		if j := strings.Index(rest, "]"); j >= 0 {
			for _, p := range strings.Split(rest[:j], ";") {
				if p = strings.TrimSpace(p); p != "" {
					row.DirtyFiles = append(row.DirtyFiles, p)
				}
			}
		}
	}
	return row
}

func shadowVerdict(content string) string {
	return parseShadowRow(content).Verdict
}

// runVerifyEvasion is the VG-5 report: read gate_event rows from the recent
// window and print per-gate outcome counts plus the three ADR revisit rates.
// Removals are tasks with a VG-4 detection; retries are tasks with a gate
// rejection that routed back to a fixer round; bypasses are tasks with a
// VG-1 silent-success or an explicit VG-4 clear. Rates count distinct tasks,
// matching the denominator. The per-task retry table names same-gate cycling
// candidates.
func runVerifyEvasion() error {
	if err := connectDB(); err != nil {
		return err
	}
	r, err := telemetry.Collect(context.Background(), pool, verifyEvasionDays)
	if err != nil {
		return fmt.Errorf("reading gate_event rows: %w", err)
	}
	printEvasionReport(r)
	return nil
}

func printEvasionReport(r telemetry.Report) {
	fmt.Printf("ADR-0031 VG-5 evasion telemetry (last %d day(s))\n", r.Days)
	fmt.Printf("  tasks with gate interactions: %d\n", r.Tasks)
	fmt.Printf("  gate interactions:            %d\n\n", r.Total.Interactions)

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "GATE\tINTERACTIONS\tPASS\tREJECT\tERROR\tRETRY\tPARK\tREVIEW\tBYPASS\tCLEAR\tREFUSE")
	for _, gate := range evasionGateOrder(r) {
		c := r.Gates[gate]
		if c == nil {
			continue
		}
		fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n",
			gate, c.Interactions, c.Pass, c.Reject, c.Error, c.Retry,
			c.Park, c.Review, c.Bypass, c.Clear, c.Refuse)
	}
	w.Flush()

	fmt.Printf("\nEvasion rates across %d task(s):\n", r.Tasks)
	fmt.Printf("  tasks with assertion removals (VG-4):     %d (%.1f%%)\n",
		r.Removals(), r.Percent(r.Removals()))
	fmt.Printf("  tasks with fixer retries on a gate:       %d (%.1f%%)\n",
		r.RetryCount(), r.Percent(r.RetryCount()))
	fmt.Printf("  tasks with bypasses (VG-1 + D4 clear):    %d (%.1f%%)\n",
		r.BypassCount(), r.Percent(r.BypassCount()))
	fmt.Printf("    VG-1 silent-success bypass events:       %d\n", r.Total.Bypass)
	fmt.Printf("    explicit VG-4 clear events:              %d\n", r.Total.Clear)

	if len(r.Retries) == 0 {
		fmt.Println("\nNo same-gate retry cycling: no gate routed a task back to a fixer in this window.")
		return
	}
	fmt.Println("\nRetrying tasks (same-gate cycling candidates):")
	for _, t := range r.Retries {
		fmt.Printf("  task %s  gate=%s  retries=%d\n", t.TaskID, t.Gate, t.Retries)
	}
}

func evasionGateOrder(r telemetry.Report) []string {
	ordered := []string{
		telemetry.GateDone,
		telemetry.GateBuild,
		telemetry.GateTest,
		telemetry.GatePseudoAssertion,
		telemetry.GateAssertionRemoval,
	}
	seen := map[string]bool{}
	for _, g := range ordered {
		seen[g] = true
	}
	extra := make([]string, 0)
	for g := range r.Gates {
		if !seen[g] {
			extra = append(extra, g)
		}
	}
	sort.Strings(extra)
	return append(ordered, extra...)
}
