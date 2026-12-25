package cmd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"loom/internal/knowledge/review"
)

func newKnowledgeListCmd() *cobra.Command {
	var scopes, states []string
	cmd := &cobra.Command{
		Use:   "list [--scope <name>]... [--state <state>]...",
		Short: "List the store's artifacts and candidates, as JSON",
		Long: "Reads the knowledge store (LOOM_KNOWLEDGE_ROOT, else ~/.loom/knowledge) and prints one " +
			"JSON document: every validated artifact and every candidate, rejected and filed ones " +
			"included, with its ref, revision, evidence, sources, tickets and contradictions, and no " +
			"text. --scope and --state repeat; without them everything is listed.\n\n" +
			"The document's state is ok, empty (read in full and nothing matches; exit 0) or " +
			"unavailable (exit non-zero). complete is false when a file or directory could not be " +
			"read, and skipped names it. See docs/knowledge-review.md.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if slices.ContainsFunc(scopes, func(s string) bool { return strings.TrimSpace(s) == "" }) {
				return fmt.Errorf("--scope: empty scope name")
			}
			for _, s := range states {
				if !slices.Contains(review.States, s) {
					return fmt.Errorf("--state: unknown state %q (want one of %s)", s, strings.Join(review.States, ", "))
				}
			}
			doc, err := review.List(scopes, states)
			return printDocument(cmd.OutOrStdout(), doc, err)
		},
	}
	// Bound for the reason the sessions list's --project is.
	cmd.Flags().StringArrayVar(&scopes, "scope", nil, "scope to list; repeat for several (default every scope)")
	cmd.Flags().StringArrayVar(&states, "state", nil, "state to list: "+strings.Join(review.States, ", ")+"; repeat for several (default all)")
	return cmd
}

func newKnowledgeShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <ref>",
		Short: "Print one item of the store with its text, as JSON",
		Long: "Prints one JSON document for the item at ref, as `loom knowledge list` names it: the " +
			"same fields and its body, the whole file. The document's state is ok, not_found or " +
			"unavailable; the last two exit non-zero. See docs/knowledge-review.md.",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			doc, err := review.Show(args[0])
			return printDocument(cmd.OutOrStdout(), doc, err)
		},
	}
}

func newKnowledgeDuplicatesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "duplicates <ref>",
		Short: "Check a ticket candidate against the tickets in its scope, as JSON",
		Long: "Ranks the ticket candidate's title against every ticket in its scope's tk namespace, " +
			"done and closed included, and prints the closest as one JSON document with the check " +
			"token that `loom knowledge review` takes to file it. incomplete says what tk could not " +
			"read, and filed_as names the ticket an earlier filing already made. Read-only. See " +
			"docs/knowledge-review.md. For truth candidates that restate one another, see `loom " +
			"knowledge dupes`.",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			doc, err := review.Duplicates(args[0])
			return printDocument(cmd.OutOrStdout(), doc, err)
		},
	}
}

func newKnowledgeReviewCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "review",
		Short: "Apply one review decision, read from stdin as JSON, to the knowledge store",
		Long: "Reads one JSON request on stdin and performs it, committing and pushing what it changed:\n\n" +
			`  {"action": "reject", "ref": "...", "revision": "..."}` + "\n\n" +
			"Actions: validate, reject, restore, edit (body), copy_to_universal, file (check, and " +
			"create or ticket). revision is the one the person reviewed, and an item that has changed " +
			"since is refused. Prints one JSON document; its state is ok (exit 0), or refused, " +
			"not_found, unavailable, failed or partial (exit non-zero). See docs/knowledge-review.md.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var req review.Request
			if err := decodeStrict(cmd.InOrStdin(), "request", &req); err != nil {
				return err
			}
			doc, err := review.Do(req)
			return printDocument(cmd.OutOrStdout(), doc, err)
		},
	}
}
