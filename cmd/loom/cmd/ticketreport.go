package cmd

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"loom/internal/config"
	"loom/internal/ticketreport"
)

// ticketReportCmd is built by a constructor so a test can run a report against
// a fixture DB of its own, rather than mutating the registered command's flags.
var ticketReportCmd = newTicketReportCmd()

func newTicketReportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ticket-report",
		Short: "Report the runs and rework each ticket took, from the summary DB",
		Long: "Reads ~/.loom/summaries.db and prints one JSON record per ticket: its runs by agent " +
			"and by outcome, the review rounds they took in total and the most in one run, the " +
			"human interactions, and when the first run started and the last one ended. The totals " +
			"rank the tickets by runs and by review rounds, and runs naming no ticket are listed " +
			"under no_ticket.\n\n" +
			"A figure that could not be measured is null, never zero, and runs_measured says how " +
			"many of the runs a sum covers. The output carries no generation timestamp: two " +
			"reports are meant to be diffed as a before and an after.",
		Args: cobra.NoArgs,
		// The consumer is a diff, not a person: a refused report is one line on
		// stderr rather than cobra's error plus a usage dump.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			sinceArg, _ := cmd.Flags().GetString("since")
			since, err := parseReportBound("since", sinceArg)
			if err != nil {
				return err
			}
			untilArg, _ := cmd.Flags().GetString("until")
			until, err := parseReportBound("until", untilArg)
			if err != nil {
				return err
			}
			if !since.IsZero() && !until.IsZero() && !since.Before(until) {
				return fmt.Errorf("--since must be before --until")
			}

			dbPath, _ := cmd.Flags().GetString("db")
			if dbPath == "" {
				dbPath = filepath.Join(config.Home(), "summaries.db")
			}
			project, _ := cmd.Flags().GetString("project")
			rep, err := ticketreport.Load(dbPath, since, until, project)
			if err != nil {
				return err
			}
			out, err := json.MarshalIndent(rep, "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(out))
			return nil
		},
	}

	f := cmd.Flags()
	f.String("since", "", "report runs started at or after this time (YYYY-MM-DD or RFC3339)")
	f.String("until", "", "report runs started before this time (YYYY-MM-DD or RFC3339)")
	f.String("project", "", "report only the tickets of this tk project")
	f.String("db", "", "summary database to read (default $LOOM_HOME/summaries.db)")

	return cmd
}

func init() {
	rootCmd.AddCommand(ticketReportCmd)
}
