package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"loom/internal/config"
	"loom/internal/sessionreport"
)

// sessionsCmd and sessionReportCmd are built by constructors so a test can read
// a fixture DB of its own, rather than mutating the registered commands' flags.
var (
	sessionsCmd      = newSessionsCmd()
	sessionReportCmd = newSessionReportCmd()
)

func newSessionsCmd() *cobra.Command {
	var projects []string
	cmd := &cobra.Command{
		Use:   "sessions [--project <name>]...",
		Short: "List the sessions of a set of projects over a time range, from the summary DB",
		Long: "Reads ~/.loom/summaries.db and prints one JSON document: every session whose interval " +
			"overlaps [--since, --until), with its identity (agent and session id), project, start " +
			"and end, summary figures, the runs and qualified tickets it is recorded under, the " +
			"commits it landed and where its transcript stands. --project takes tk project names " +
			"and repeats; without it every session is listed.\n\n" +
			"The document's state is ok, empty (nothing matches; exit 0) or unavailable (the store " +
			"or tk's project configuration could not be read; sessions is null and the exit status " +
			"non-zero). A page holds --limit sessions, oldest first; pass next_cursor back as " +
			"--cursor with the same flags until it is null. Follow one session with " +
			"`loom session-report`. See docs/session-report.md.",
		Args: cobra.NoArgs,
		// The consumer is a program: the document is stdout's alone and a
		// failure one line on stderr.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if slices.ContainsFunc(projects, func(p string) bool { return strings.TrimSpace(p) == "" }) {
				return fmt.Errorf("--project: empty project name")
			}
			p, err := readPageFlags(cmd)
			if err != nil {
				return err
			}
			doc, err := sessionreport.List(p.db, sessionreport.Query{
				Projects: projects, Since: p.since, Until: p.until, Limit: p.limit, Cursor: p.cursor,
			})
			return printDocument(cmd.OutOrStdout(), doc, err)
		},
	}

	// Bound, since pflag's getter reads a lone empty value back as no value.
	cmd.Flags().StringArrayVar(&projects, "project", nil, "tk project to list; repeat for several (default every session)")
	addPageFlags(cmd, "sessions")
	return cmd
}

func newSessionReportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "session-report --agent <agent> --session <id>",
		Short: "Report one session's tool usage, commits, delivery and events, from the summary DB",
		Long: "Reads ~/.loom/summaries.db and prints one JSON document for the session: the row " +
			"`loom sessions` lists it by, its tool usage by kind, and its events — turns, tool " +
			"calls, subagent dispatches, errors, commits and compactions — in time order. " +
			"--since and --until narrow the events alone, to those overlapping the range; they " +
			"are paged as the sessions list is.\n\n" +
			"The document's state is ok, not_found (the store holds no such session) or " +
			"unavailable (it could not be read); the last two exit non-zero. No message text and " +
			"no tool result is printed. See docs/session-report.md.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			agent, _ := cmd.Flags().GetString("agent")
			session, _ := cmd.Flags().GetString("session")
			p, err := readPageFlags(cmd)
			if err != nil {
				return err
			}
			doc, err := sessionreport.Load(p.db, sessionreport.ReportQuery{
				Agent: agent, SessionID: session, Since: p.since, Until: p.until, Limit: p.limit, Cursor: p.cursor,
			})
			return printDocument(cmd.OutOrStdout(), doc, err)
		},
	}

	f := cmd.Flags()
	f.String("agent", "", "agent of the session, as the sessions list names it (claude-code, codex-cli, ...)")
	f.String("session", "", "session id")
	addPageFlags(cmd, "events")
	_ = cmd.MarkFlagRequired("agent")
	_ = cmd.MarkFlagRequired("session")
	return cmd
}

func addPageFlags(cmd *cobra.Command, items string) {
	f := cmd.Flags()
	f.String("since", "", "report "+items+" that end at or after this time (YYYY-MM-DD or RFC3339)")
	f.String("until", "", "report "+items+" that start before this time (YYYY-MM-DD or RFC3339)")
	f.Int("limit", sessionreport.DefaultLimit, fmt.Sprintf("most %s to print, up to %d", items, sessionreport.MaxLimit))
	f.String("cursor", "", "next_cursor of the previous page")
	f.String("db", "", "summary database to read (default $LOOM_HOME/summaries.db)")
}

type pageFlags struct {
	since, until time.Time
	limit        int
	cursor, db   string
}

func readPageFlags(cmd *cobra.Command) (pageFlags, error) {
	var p pageFlags
	f := cmd.Flags()
	sinceArg, _ := f.GetString("since")
	untilArg, _ := f.GetString("until")
	var err error
	if p.since, err = parseReportBound("since", sinceArg); err != nil {
		return p, err
	}
	if p.until, err = parseReportBound("until", untilArg); err != nil {
		return p, err
	}
	if !p.since.IsZero() && !p.until.IsZero() && !p.since.Before(p.until) {
		return p, fmt.Errorf("--since must be before --until")
	}
	p.limit, _ = f.GetInt("limit")
	p.cursor, _ = f.GetString("cursor")
	p.db, _ = f.GetString("db")
	if p.db == "" {
		p.db = filepath.Join(config.Home(), "summaries.db")
	}
	return p, nil
}

// printDocument prints doc even when err says it is unavailable or not found,
// so a consumer reads the state from stdout; err still sets the exit status
// and stderr.
func printDocument[T any](w io.Writer, doc *T, err error) error {
	if doc == nil {
		return err
	}
	out, marshalErr := json.MarshalIndent(doc, "", "  ")
	if marshalErr != nil {
		return marshalErr
	}
	fmt.Fprintln(w, string(out))
	return err
}

func init() {
	rootCmd.AddCommand(sessionsCmd, sessionReportCmd)
}
