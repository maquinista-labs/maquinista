package main

import (
	"fmt"
	"text/tabwriter"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/spf13/cobra"
)

var dbCmd = &cobra.Command{
	Use:   "db",
	Short: "Database operator probes",
}

var dbConnsCmd = &cobra.Command{
	Use:   "conns",
	Short: "Show this role's Postgres connections grouped by last query",
	Long: `Queries pg_stat_activity for the CURRENT USER only, so no superuser or
pg_read_all_stats membership is needed. Use it to see whether retired
sidecars are still holding LISTEN agent_inbox_new connections (MAQ-372).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		stats, err := db.ConnectionStats(cmd.Context(), pool)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "CONNS\tSTATE\tLAST QUERY")
		for _, g := range stats.Groups {
			fmt.Fprintf(w, "%d\t%s\t%s\n", g.Count, g.State, g.Query)
		}
		fmt.Fprintf(w, "\nTOTAL\t%d\n", stats.Total)
		return w.Flush()
	},
}

func init() {
	dbCmd.AddCommand(dbConnsCmd)
	rootCmd.AddCommand(dbCmd)
}
