package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"loom/internal/knowledge"
	"loom/internal/knowledge/review"
	"loom/internal/knowledge/reviewtest"
	"loom/internal/tkclient"
	"loom/internal/tktest"
)

const (
	truthRef  = "_candidates/truths/loom/loom-notify-state-default-path--20260426-100856.md"
	ticketRef = "_candidates/tickets/loom/loom-notifier-repeats-alert--20260325-101500.md"
)

// runKnowledge drives one knowledge subcommand built as the registered one is,
// and decodes the document it prints. The error is what the process exits on.
func runKnowledge[T any](t *testing.T, stdin string, args ...string) (T, error) {
	t.Helper()
	var doc T
	out, err := knowledgeOutput(stdin, args...)
	if jsonErr := json.Unmarshal([]byte(out), &doc); jsonErr != nil {
		t.Errorf("knowledge %s printed no document: %v (exit error %v)\n%s", strings.Join(args, " "), jsonErr, err, out)
	}
	return doc, err
}

func knowledgeOutput(stdin string, args ...string) (string, error) {
	cmd := newKnowledgeCmd()
	cmd.SetArgs(args)
	cmd.SetIn(strings.NewReader(stdin))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.Execute()
	return out.String(), err
}

func list(t *testing.T, args ...string) (review.ListDocument, error) {
	t.Helper()
	return runKnowledge[review.ListDocument](t, "", append([]string{"list"}, args...)...)
}

func show(t *testing.T, ref string) (review.ShowDocument, error) {
	t.Helper()
	return runKnowledge[review.ShowDocument](t, "", "show", ref)
}

func duplicates(t *testing.T, ref string) review.DuplicatesDocument {
	t.Helper()
	doc, err := runKnowledge[review.DuplicatesDocument](t, "", "duplicates", ref)
	if err != nil || doc.Duplicates == nil {
		t.Fatalf("duplicates %s = %+v, %v", ref, doc, err)
	}
	return doc
}

func decide(t *testing.T, req review.Request) (review.ReviewDocument, error) {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	// The zero fields are left out, as a consumer leaves them out.
	fields := map[string]any{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for k, v := range fields {
		if v == "" || v == false {
			delete(fields, k)
		}
	}
	raw, _ = json.Marshal(fields)
	return runKnowledge[review.ReviewDocument](t, string(raw), "review")
}

func revisionOf(t *testing.T, ref string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(knowledge.Root(), ref))
	if err != nil {
		t.Fatal(err)
	}
	return knowledge.RevisionOf(body)
}

func writeRef(t *testing.T, ref, body string) {
	t.Helper()
	path := filepath.Join(knowledge.Root(), ref)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func artifactText(id, extra string) string {
	scope, _, _ := strings.Cut(id, "-")
	return "---\nid: " + id + "\ntitle: Title of " + id + "\nscope: " + scope + "\ntype: truth\n" + extra + "---\n\n## Claim\n\nIt holds.\n"
}

// seedReviewStore is a knowledge store with an upstream, one truth candidate, one
// ticket candidate, a validated and a rejected truth, all committed and pushed.
func seedReviewStore(t *testing.T) string {
	t.Helper()
	root, _ := reviewtest.SeedGitCandidate(t)
	reviewtest.SeedTicketCandidate(t, root, filepath.Base(ticketRef))
	writeRef(t, "truths/loom/retry-backoff.md", artifactText("loom-retry-backoff", "status: validated\n"))
	writeRef(t, "_candidates/_rejected/truths/loom/loom-old--20260101-000000.md", artifactText("loom-old", "status: candidate\n"))
	remote := t.TempDir()
	reviewtest.Git(t, remote, "init", "--bare")
	reviewtest.Git(t, root, "add", "-A")
	reviewtest.Git(t, root, "commit", "-m", "seed items")
	reviewtest.Git(t, root, "remote", "add", "origin", remote)
	reviewtest.Git(t, root, "push", "-u", "origin", "HEAD")
	return root
}

func ticketCount(t *testing.T) int {
	t.Helper()
	snap, err := tkclient.ReadSnapshot(false)
	if err != nil {
		t.Fatal(err)
	}
	return len(snap.Tickets)
}

// TestKnowledgeListAndShow: every state is listed with its identity, evidence,
// references and contradictions, and every ref a document prints opens.
func TestKnowledgeListAndShow(t *testing.T) {
	root := seedReviewStore(t)
	writeRef(t, "truths/loom/shared-one.md", artifactText("loom-shared", "status: validated\n"))
	writeRef(t, "decisions/loom/shared-two.md", artifactText("loom-shared", "status: validated\n"))
	writeRef(t, "truths/loom/old-way.md", artifactText("loom-old-way", "status: deprecated\n"))
	const contra = "_candidates/truths/loom/loom-contra--20260501-000000.md"
	writeRef(t, contra, artifactText("loom-contra", `status: candidate
evidence:
  - path: internal/x.go
    line: 10-12
    note: >-
      folded over
      two lines
  - commit: abc1234
    note: "a \"quoted\" note"
sources:
  - session: 1bdf4151
    project: loom
    date: 2026-05-01
    role: found it
  - ticket: loom/shared-0005
contradicts: [loom-shared, loom-nothing]
`))
	const filedBase = "loom-notifier-was-filed--20260325-101500.md"
	writeRef(t, "_candidates/_filed/tickets/loom/"+filedBase, artifactText("loom-notifier-was-filed", "ticket_type: bug\nstatus: candidate\n"))
	log := filepath.Join(root, "log.md")
	seeded, _ := os.ReadFile(log)
	// As a filing writes it: the filename is cut to its tail.
	entry := "\n## [2026-05-02] file loom-notifier-was-filed | loom | ticket candidate …ed--20260325-101500.md → loom/shared-0005\n"
	if err := os.WriteFile(log, append(seeded, entry...), 0o644); err != nil {
		t.Fatal(err)
	}

	doc, err := list(t)
	if err != nil || doc.State != review.StateOK || !doc.Complete || len(doc.Skipped) != 0 {
		t.Fatalf("list = %s complete=%v skipped=%v, %v", doc.State, doc.Complete, doc.Skipped, err)
	}
	items := map[string]review.Item{}
	states := map[string]int{}
	for _, it := range doc.Items {
		items[it.Ref] = it
		states[it.State]++
		opened, err := show(t, it.Ref)
		if err != nil || opened.Item == nil || opened.Item.Revision != it.Revision || opened.Item.Revision != revisionOf(t, it.Ref) {
			t.Errorf("show %s = %+v, %v; want the listed revision %s", it.Ref, opened, err, it.Revision)
			continue
		}
		if on, _ := os.ReadFile(filepath.Join(root, it.Ref)); opened.Item.Body != string(on) {
			t.Errorf("show %s: body is not the file", it.Ref)
		}
	}
	if want := (map[string]int{"candidate": 3, "validated": 4, "rejected": 1, "filed": 1}); fmt.Sprint(states) != fmt.Sprint(want) {
		t.Errorf("states = %v, want %v", states, want)
	}
	if it := items["truths/loom/old-way.md"]; it.State != "validated" || it.Status != "deprecated" {
		t.Errorf("deprecated truth is %s/%s, want it told apart from a validated one", it.State, it.Status)
	}
	if it := items["_candidates/_filed/tickets/loom/"+filedBase]; it.FiledAs == nil || *it.FiledAs != "loom/shared-0005" {
		t.Errorf("filed_as = %v, want the log's ticket", it.FiledAs)
	}

	c := items[contra]
	if len(c.Evidence) != 2 || *c.Evidence[0].Path != "internal/x.go" || *c.Evidence[0].Line != "10-12" ||
		*c.Evidence[0].Note != "folded over two lines" || c.Evidence[0].Commit != nil ||
		*c.Evidence[1].Commit != "abc1234" || *c.Evidence[1].Note != `a "quoted" note` {
		t.Errorf("evidence = %+v", c.Evidence)
	}
	if len(c.Sources) != 1 || *c.Sources[0].Session != "1bdf4151" || *c.Sources[0].Role != "found it" || !slices.Equal(c.Tickets, []string{"loom/shared-0005"}) {
		t.Errorf("sources = %+v tickets = %v", c.Sources, c.Tickets)
	}
	if len(c.Conflicts) != 1 || c.Conflicts[0].ID != "loom-shared" ||
		!slices.Equal(c.Conflicts[0].Refs, []string{"truths/loom/shared-one.md", "decisions/loom/shared-two.md"}) {
		t.Errorf("conflicts = %+v, want both artifacts carrying the id", c.Conflicts)
	}
	if len(c.ContradictsWarnings) != 1 || !strings.Contains(c.ContradictsWarnings[0], "loom-nothing") {
		t.Errorf("warnings = %v", c.ContradictsWarnings)
	}
	if v := items["truths/loom/shared-one.md"]; len(v.ContradictedBy) != 1 || !slices.Equal(v.ContradictedBy[0].Refs, []string{contra}) {
		t.Errorf("contradicted_by = %+v, want the candidate", v.ContradictedBy)
	}

	if raw, _ := knowledgeOutput("", "list"); strings.Contains(raw, `"body"`) || strings.Contains(raw, "It holds.") {
		t.Error("list prints bodies")
	}
	if doc, err := list(t, "--state", "rejected", "--state", "filed", "--scope", "loom"); err != nil || len(doc.Items) != 2 {
		t.Errorf("filtered list = %d items, %v, want 2", len(doc.Items), err)
	}
	if doc, err := list(t, "--scope", "warp"); err != nil || doc.State != review.StateEmpty || doc.Items == nil {
		t.Errorf("list of an unused scope = %+v, %v, want empty", doc, err)
	}
	if out, err := knowledgeOutput("", "list", "--state", "archived"); err == nil || out != "" {
		t.Errorf("unknown state = %q, %v, want a refusal and no document", out, err)
	}
	for _, ref := range []string{"truths/loom/nope.md", "../secret.md", "truths/loom/../loom/old-way.md"} {
		if doc, err := show(t, ref); err == nil || doc.State != review.StateNotFound || doc.Item != nil {
			t.Errorf("show %s = %+v, %v, want not_found", ref, doc, err)
		}
	}
}

// TestKnowledgePartialRead: what cannot be read is named and the rest is still
// answered, while a store that is not there is no list at all.
func TestKnowledgePartialRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	root := seedReviewStore(t)
	writeRef(t, "truths/loom/secret.md", artifactText("loom-secret", ""))
	writeRef(t, "truths/warp/hidden.md", artifactText("warp-hidden", ""))
	writeRef(t, "_candidates/_rejected/truths/loom/notes.md", "no frontmatter\n")
	for path, mode := range map[string]os.FileMode{"truths/loom/secret.md": 0, "truths/warp": 0} {
		if err := os.Chmod(filepath.Join(root, path), mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(root, "truths/warp"), 0o755) })

	doc, err := list(t)
	if err != nil || doc.State != review.StateOK || doc.Complete || len(doc.Items) != 4 {
		t.Fatalf("list = %s complete=%v with %d items, %v; want the 4 readable ones, incomplete", doc.State, doc.Complete, len(doc.Items), err)
	}
	skipped := map[string]string{}
	for _, s := range doc.Skipped {
		skipped[s.Path] = s.Code
		if s.Detail == "" {
			t.Errorf("%s was skipped with no detail", s.Path)
		}
	}
	want := map[string]string{"truths/loom/secret.md": "unreadable", "truths/warp": "unreadable", "_candidates/_rejected/truths/loom/notes.md": "no_id"}
	if fmt.Sprint(skipped) != fmt.Sprint(want) {
		t.Errorf("skipped = %v, want %v", skipped, want)
	}
	if doc, err := list(t, "--scope", "warp"); err != nil || doc.State == review.StateEmpty || doc.Complete {
		t.Errorf("list of the unreadable scope = %+v, %v, want it not called empty", doc, err)
	}
	if doc, err := show(t, "truths/loom/secret.md"); err == nil || doc.State != review.StateUnavailable || doc.Reason.Code != review.CodeItemUnreadable {
		t.Errorf("show of an unreadable item = %+v, %v, want unavailable", doc, err)
	}
	if _, err := knowledge.Load(); err == nil {
		t.Error("Load read past an unreadable scope, which its callers do not expect")
	}

	t.Setenv("LOOM_KNOWLEDGE_ROOT", filepath.Join(t.TempDir(), "absent"))
	missing, err := list(t)
	if err == nil || missing.State != review.StateUnavailable || missing.Reason.Code != review.CodeStoreMissing || missing.Items != nil {
		t.Errorf("list of a missing store = %+v, %v, want unavailable", missing, err)
	}
	if doc, err := decide(t, review.Request{Action: "reject", Ref: truthRef, Revision: "x"}); err == nil || doc.State != review.StateUnavailable {
		t.Errorf("review in a missing store = %+v, %v, want unavailable", doc, err)
	}
	t.Setenv("LOOM_KNOWLEDGE_ROOT", t.TempDir())
	if doc, err := list(t); err != nil || doc.State != review.StateEmpty || !doc.Complete {
		t.Errorf("list of an empty store = %+v, %v, want empty", doc, err)
	}
}

// reviewCases is one applicable request per action but file, with where the
// item ends up. commit is the record's subject and names its changes.
func reviewCases(t *testing.T) map[string]struct {
	req        review.Request
	ref, state string
	subject    string
	changes    []string
} {
	const (
		rejected = "_candidates/_rejected/truths/loom/loom-old--20260101-000000.md"
		restored = "_candidates/truths/loom/loom-old--20260101-000000.md"
		truth    = "truths/loom/retry-backoff.md"
	)
	edited := strings.Replace(reviewtest.CandidateFixture, "id: loom-notify", "id: loom-corrected-notify", 1)
	return map[string]struct {
		req        review.Request
		ref, state string
		subject    string
		changes    []string
	}{
		"validate": {review.Request{Ref: truthRef}, "truths/loom/notify-state-default-path.md", "validated",
			"promote truth loom/loom-notify-state-default-path",
			[]string{"D\t" + truthRef, "A\ttruths/loom/notify-state-default-path.md"}},
		"reject": {review.Request{Ref: truthRef}, "_candidates/_rejected/" + strings.TrimPrefix(truthRef, "_candidates/"), "rejected",
			"reject truth loom/loom-notify-state-default-path",
			[]string{"D\t" + truthRef, "A\t_candidates/_rejected/" + strings.TrimPrefix(truthRef, "_candidates/"), "M\tlog.md"}},
		"restore": {review.Request{Ref: rejected}, restored, "candidate", "restore truth loom/loom-old",
			[]string{"D\t" + rejected, "A\t" + restored, "M\tlog.md"}},
		"edit": {review.Request{Ref: truthRef, Body: edited}, truthRef, "candidate",
			"edit truth loom/loom-notify-state-default-path", []string{"M\t" + truthRef}},
		"copy_to_universal": {review.Request{Ref: truth}, "truths/universal/retry-backoff.md", "validated",
			"promote-universal truth loom/loom-retry-backoff", []string{"A\ttruths/universal/retry-backoff.md"}},
	}
}

// TestKnowledgeReviewActions: each decision lands as one pushed commit of its own
// paths, leaves unrelated dirt alone and answers where the item now is.
func TestKnowledgeReviewActions(t *testing.T) {
	for action, c := range reviewCases(t) {
		t.Run(action, func(t *testing.T) {
			root := seedReviewStore(t)
			writeRef(t, "truths/loom/dirt.md", "unrelated\n")
			before, _ := os.ReadFile(filepath.Join(root, c.req.Ref))
			c.req.Action, c.req.Revision = action, revisionOf(t, c.req.Ref)

			doc, err := decide(t, c.req)
			if err != nil || doc.State != review.StateOK || doc.Reason != nil {
				t.Fatalf("review = %+v, %v", doc, err)
			}
			if doc.Item == nil || doc.Item.Ref != c.ref || doc.Item.State != c.state || doc.Item.Revision != revisionOf(t, c.ref) {
				t.Errorf("item = %+v, want %s as %s", doc.Item, c.ref, c.state)
			}
			if doc.Record == nil || !doc.Record.Committed || !doc.Record.Pushed {
				t.Errorf("record = %+v, want it committed and pushed", doc.Record)
			}
			if subject := reviewtest.Git(t, root, "log", "-1", "--format=%s", "@{upstream}"); subject != c.subject {
				t.Errorf("published subject = %q, want %q", subject, c.subject)
			}
			changes := strings.Split(reviewtest.Git(t, root, "show", "--name-status", "--no-renames", "--format=", "HEAD"), "\n")
			slices.Sort(changes)
			slices.Sort(c.changes)
			if !slices.Equal(changes, c.changes) {
				t.Errorf("commit holds %q, want %q", changes, c.changes)
			}
			if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "?? truths/loom/dirt.md" {
				t.Errorf("status after the review = %q, want the unrelated dirt alone", st)
			}
			after, _ := os.ReadFile(filepath.Join(root, c.ref))
			if (action == "reject" || action == "restore") && !bytes.Equal(before, after) {
				t.Errorf("%s changed the contents:\n%s", action, after)
			}
			if action == "edit" && string(after) != c.req.Body {
				t.Errorf("edit wrote:\n%s", after)
			}
			if opened, err := show(t, c.ref); err != nil || opened.Item.State != c.state {
				t.Errorf("show of the new ref = %+v, %v", opened, err)
			}
			if action == "restore" {
				if log, _ := os.ReadFile(filepath.Join(root, "log.md")); !strings.Contains(string(log), "] restore loom-old | loom | truth candidate loom-old--20260101-000000.md restored\n") {
					t.Errorf("log.md does not record the restore:\n%s", log)
				}
			}
		})
	}
}

// TestKnowledgeReviewRefusals: a decision on a revision that is no longer the
// item's, and one the item does not admit, write nothing and say where the item
// stands.
func TestKnowledgeReviewRefusals(t *testing.T) {
	tktest.NewStore(t)
	refused := func(t *testing.T, root string, req review.Request, code string) {
		t.Helper()
		head := reviewtest.Git(t, root, "rev-parse", "HEAD")
		doc, err := decide(t, req)
		if err == nil || doc.State != review.StateRefused || doc.Reason == nil || doc.Reason.Code != code {
			t.Fatalf("review = %+v (reason %+v), %v; want it refused as %s", doc, doc.Reason, err, code)
		}
		if err.Error() != doc.Reason.Detail {
			t.Errorf("stderr is %q, want the reason %q", err, doc.Reason.Detail)
		}
		if doc.Item == nil || doc.Item.Ref != req.Ref || doc.Item.Revision != revisionOf(t, req.Ref) || doc.Record != nil {
			t.Errorf("item = %+v record = %+v, want the item as it stands and no record", doc.Item, doc.Record)
		}
		if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
			t.Error("a refused review committed")
		}
		if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
			t.Errorf("a refused review wrote to the store:\n%s", st)
		}
	}

	cases := reviewCases(t)
	stale := map[string]review.Request{"file": {Ref: ticketRef, Check: "any", Create: true}}
	for action, c := range cases {
		stale[action] = c.req
	}
	for action, req := range stale {
		t.Run("stale "+action, func(t *testing.T) {
			root := seedReviewStore(t)
			before := ticketCount(t)
			req.Action, req.Revision = action, revisionOf(t, req.Ref)
			body, _ := os.ReadFile(filepath.Join(root, req.Ref))
			writeRef(t, req.Ref, string(body)+"\nAnother reviewer's line.\n")
			reviewtest.Git(t, root, "commit", "-qam", "another reviewer")
			refused(t, root, req, review.CodeStale)
			if after := ticketCount(t); after != before {
				t.Errorf("a stale filing wrote to tk: %d tickets, then %d", before, after)
			}
		})
	}

	root := seedReviewStore(t)
	writeRef(t, "truths/loom/old.md", artifactText("loom-old", "status: validated\n"))
	writeRef(t, "_candidates/truths/loom/loom-old--20260101-000000.md", artifactText("loom-old", "status: candidate\n"))
	writeRef(t, "truths/universal/taken.md", artifactText("universal-taken", "status: validated\n"))
	writeRef(t, "truths/loom/taken.md", artifactText("loom-taken", "status: validated\n"))
	writeRef(t, "_candidates/truths/loom/unsafe.md", artifactText("loom-..", "status: candidate\n"))
	writeRef(t, "_candidates/truths/loom/misfiled.md", artifactText("warp-x", "status: candidate\nscope_mismatch: warp\n"))
	writeRef(t, "_candidates/tickets/loom/untyped.md", artifactText("loom-untyped", "status: candidate\n"))
	reviewtest.Git(t, root, "add", "-A")
	reviewtest.Git(t, root, "commit", "-m", "seed refusals")
	const (
		rejected = "_candidates/_rejected/truths/loom/loom-old--20260101-000000.md"
		truth    = "truths/loom/retry-backoff.md"
	)
	fixture := reviewtest.CandidateFixture
	for name, c := range map[string]struct {
		req  review.Request
		code string
	}{
		"validate a ticket":       {review.Request{Action: "validate", Ref: ticketRef}, review.CodeNotApplicable},
		"validate a truth":        {review.Request{Action: "validate", Ref: truth}, review.CodeNotApplicable},
		"validate a rejected":     {review.Request{Action: "validate", Ref: rejected}, review.CodeNotApplicable},
		"validate onto another":   {review.Request{Action: "validate", Ref: "_candidates/truths/loom/loom-old--20260101-000000.md"}, review.CodeOccupied},
		"validate an unsafe id":   {review.Request{Action: "validate", Ref: "_candidates/truths/loom/unsafe.md"}, review.CodeUnsafeID},
		"validate a misfiled":     {review.Request{Action: "validate", Ref: "_candidates/truths/loom/misfiled.md"}, review.CodeScopeMismatch},
		"reject a rejected":       {review.Request{Action: "reject", Ref: rejected}, review.CodeNotApplicable},
		"restore a candidate":     {review.Request{Action: "restore", Ref: truthRef}, review.CodeNotApplicable},
		"restore onto another":    {review.Request{Action: "restore", Ref: rejected}, review.CodeOccupied},
		"copy a candidate":        {review.Request{Action: "copy_to_universal", Ref: truthRef}, review.CodeNotApplicable},
		"copy onto another":       {review.Request{Action: "copy_to_universal", Ref: "truths/loom/taken.md"}, review.CodeOccupied},
		"edit a rejected":         {review.Request{Action: "edit", Ref: rejected, Body: fixture}, review.CodeNotApplicable},
		"edit off the block":      {review.Request{Action: "edit", Ref: truthRef, Body: "text\n"}, review.CodeNoFrontmatter},
		"edit off the id":         {review.Request{Action: "edit", Ref: truthRef, Body: "---\nstatus: candidate\n---\n"}, review.CodeNoFrontmatter},
		"edit the status":         {review.Request{Action: "edit", Ref: truthRef, Body: strings.ReplaceAll(fixture, "status: candidate", "status: validated")}, review.CodeStatusChange},
		"edit to deprecate":       {review.Request{Action: "edit", Ref: truth, Body: artifactText("loom-retry-backoff", "status: deprecated\n")}, review.CodeStatusChange},
		"edit nothing":            {review.Request{Action: "edit", Ref: truthRef, Body: fixture}, review.CodeNoChange},
		"file a truth":            {review.Request{Action: "file", Ref: truthRef, Check: "any", Create: true}, review.CodeNotApplicable},
		"file without a type":     {review.Request{Action: "file", Ref: "_candidates/tickets/loom/untyped.md", Check: "any", Create: true}, review.CodeNotFileable},
		"file on a made-up check": {review.Request{Action: "file", Ref: ticketRef, Check: "any", Create: true}, review.CodeDuplicatesChanged},
		"note a missing ticket":   {review.Request{Action: "file", Ref: ticketRef, Check: duplicates(t, ticketRef).Duplicates.Check, Ticket: "loom/nope-0000"}, review.CodeTicketNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			c.req.Revision = revisionOf(t, c.req.Ref)
			refused(t, root, c.req, c.code)
		})
	}

	doc, err := decide(t, review.Request{Action: "reject", Ref: "truths/loom/nope.md", Revision: "x"})
	if err == nil || doc.State != review.StateNotFound || doc.Item != nil {
		t.Errorf("review of a missing item = %+v, %v, want not_found", doc, err)
	}
	for name, raw := range map[string]string{
		"unknown field":     `{"action":"reject","ref":"a","revision":"b","force":true}`,
		"trailing data":     `{"action":"reject","ref":"a","revision":"b"}{}`,
		"unknown action":    `{"action":"retire","ref":"a","revision":"b"}`,
		"no action":         `{}`,
		"no revision":       `{"action":"reject","ref":"a"}`,
		"foreign field":     `{"action":"reject","ref":"a","revision":"b","body":"c"}`,
		"edit without body": `{"action":"edit","ref":"a","revision":"b"}`,
		"file unchecked":    `{"action":"file","ref":"a","revision":"b","create":true}`,
		"file unchosen":     `{"action":"file","ref":"a","revision":"b","check":"c"}`,
		"file both ways":    `{"action":"file","ref":"a","revision":"b","check":"c","create":true,"ticket":"loom/x-1"}`,
	} {
		if out, err := knowledgeOutput(raw, "review"); err == nil || out != "" {
			t.Errorf("%s: %q, %v; want it refused with no document", name, out, err)
		}
	}
}

// TestKnowledgeReviewFiles files a candidate as a new ticket and, separately, as
// evidence on one the check offered, and refuses a choice made on a check that no
// longer holds.
func TestKnowledgeReviewFiles(t *testing.T) {
	for _, note := range []bool{false, true} {
		t.Run(fmt.Sprintf("note=%v", note), func(t *testing.T) {
			store := tktest.NewStore(t)
			root := seedReviewStore(t)
			if out, err := exec.Command("tk", "--project=loom", "create", "-t", "bug", "--", "Notifier sends an alert twice").CombinedOutput(); err != nil {
				t.Fatalf("tk create: %v\n%s", err, out)
			}
			check := duplicates(t, ticketRef)
			if len(check.Duplicates.Matches) == 0 || check.Duplicates.Incomplete != nil || check.Duplicates.FiledAs != nil {
				t.Fatalf("duplicates = %+v, want the existing ticket offered", check.Duplicates)
			}
			req := review.Request{Action: "file", Ref: ticketRef, Revision: *check.Revision, Check: check.Duplicates.Check, Create: !note}
			offered := check.Duplicates.Matches[0]
			if note {
				req.Ticket = offered.ID
			}
			before := ticketCount(t)

			// The ticket the reviewer was shown changes before they confirm, and the
			// store stops reading in full.
			if out, err := exec.Command("tk", "--project=loom", "edit", offered.ID[len("loom/"):], "--title", "Notifier sends each alert twice").CombinedOutput(); err != nil {
				t.Fatalf("tk edit: %v\n%s", err, out)
			}
			store.Break(t, "forge")
			doc, err := decide(t, req)
			if err == nil || doc.State != review.StateRefused || doc.Reason.Code != review.CodeDuplicatesChanged || doc.Duplicates == nil {
				t.Fatalf("filing on a check that changed = %+v, %v; want it refused with the fresh one", doc, err)
			}
			if doc.Duplicates.Incomplete == nil || doc.Duplicates.Matches[0].Title != "Notifier sends each alert twice" {
				t.Errorf("fresh duplicates = %+v, want the new title and the incomplete read", doc.Duplicates)
			}
			if after := ticketCount(t); after != before {
				t.Errorf("the refused filing took tk from %d to %d tickets", before, after)
			}

			req.Check = doc.Duplicates.Check
			doc, err = decide(t, req)
			if err != nil || doc.State != review.StateOK || doc.Ticket == nil || !doc.Record.Committed {
				t.Fatalf("filing = %+v, %v", doc, err)
			}
			outcome, tickets, verb := "created", before+1, "file"
			if note {
				outcome, tickets, verb = "noted", before, "note"
				if doc.Ticket.ID != offered.ID {
					t.Errorf("noted on %s, want %s", doc.Ticket.ID, offered.ID)
				}
			}
			if after := ticketCount(t); after != tickets || doc.Ticket.Outcome != outcome {
				t.Errorf("tk holds %d tickets after %q, want %d after %q", after, doc.Ticket.Outcome, tickets, outcome)
			}
			const filed = "_candidates/_filed/tickets/loom/loom-notifier-repeats-alert--20260325-101500.md"
			if doc.Item == nil || doc.Item.Ref != filed || doc.Item.State != "filed" {
				t.Errorf("item = %+v, want it filed", doc.Item)
			}
			if opened, err := show(t, filed); err != nil || opened.Item.FiledAs == nil || *opened.Item.FiledAs != doc.Ticket.ID {
				t.Errorf("filed item = %+v, %v, want it to name %s", opened, err, doc.Ticket.ID)
			}
			if subject := reviewtest.Git(t, root, "log", "-1", "--format=%s"); subject != verb+" ticket loom/loom-notifier-repeats-alert" {
				t.Errorf("subject = %q", subject)
			}
			if st := reviewtest.Git(t, root, "status", "--porcelain"); st != "" {
				t.Errorf("the filing left the store dirty:\n%s", st)
			}
		})
	}
}

// TestKnowledgeReviewRecoversAFiling: a ticket that was written and not archived,
// whatever the caller was told of it, is found again and never written twice.
func TestKnowledgeReviewRecoversAFiling(t *testing.T) {
	recover := func(t *testing.T, root string, req review.Request, before int) {
		t.Helper()
		if after := ticketCount(t); after != before+1 {
			t.Fatalf("tk holds %d tickets after the first attempt, want %d", after, before+1)
		}
		check := duplicates(t, ticketRef)
		if check.Duplicates.FiledAs == nil {
			t.Errorf("duplicates = %+v, want it to name the ticket already filed", check.Duplicates)
		}
		// The very request that was sent first: its check is out of date by the
		// ticket it created.
		doc, err := decide(t, req)
		if err != nil || doc.State != review.StateOK || doc.Ticket == nil || doc.Ticket.Outcome != "already_filed" || doc.Item.State != "filed" {
			t.Fatalf("retry = %+v, %v; want the archive finished", doc, err)
		}
		if check.Duplicates.FiledAs != nil && *check.Duplicates.FiledAs != doc.Ticket.ID {
			t.Errorf("recovered %s, but the check named %s", doc.Ticket.ID, *check.Duplicates.FiledAs)
		}
		if after := ticketCount(t); after != before+1 {
			t.Errorf("tk holds %d tickets after the retry, want %d", after, before+1)
		}
		if st := reviewtest.Git(t, root, "status", "--porcelain"); st != "" {
			t.Errorf("the retry left the store dirty:\n%s", st)
		}
	}
	request := func(t *testing.T) review.Request {
		check := duplicates(t, ticketRef)
		return review.Request{Action: "file", Ref: ticketRef, Revision: *check.Revision, Check: check.Duplicates.Check, Create: true}
	}

	t.Run("archive failed", func(t *testing.T) {
		tktest.NewStore(t)
		root := seedReviewStore(t)
		req, before := request(t), ticketCount(t)
		blocked := filepath.Join(root, "_candidates", "_filed")
		if err := os.WriteFile(blocked, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		doc, err := decide(t, req)
		if err == nil || doc.State != review.StatePartial || doc.Reason.Code != review.CodeNotArchived ||
			doc.Ticket == nil || doc.Ticket.Outcome != "created" || doc.Item == nil || doc.Item.State != "candidate" || doc.Record != nil {
			t.Fatalf("filing with the archive blocked = %+v, %v; want it partial, naming the ticket", doc, err)
		}
		if err := os.Remove(blocked); err != nil {
			t.Fatal(err)
		}
		recover(t, root, req, before)
	})

	// tk writes and loom never learns of it, as when either dies in between.
	t.Run("answer lost", func(t *testing.T) {
		tktest.NewStore(t)
		root := seedReviewStore(t)
		req, before := request(t), ticketCount(t)
		real, err := exec.LookPath("tk")
		if err != nil {
			t.Fatal(err)
		}
		shim := t.TempDir()
		if err := os.WriteFile(filepath.Join(shim, "tk"), []byte("#!/bin/sh\n\""+real+"\" \"$@\" >/dev/null\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		path := os.Getenv("PATH")
		t.Setenv("PATH", shim+string(os.PathListSeparator)+path)
		doc, err := decide(t, req)
		if err == nil || doc.State != review.StateFailed || doc.Reason.Code != review.CodeTicketWriteFailed || doc.Ticket != nil {
			t.Fatalf("filing through a tk that dies = %+v, %v; want it failed", doc, err)
		}
		t.Setenv("PATH", path)
		recover(t, root, req, before)
	})
}

// TestKnowledgeReviewKeepsACandidateChangedDuringTk: `loom knowledge write` takes
// no review lock, so a candidate can change while tk writes the ticket. The new
// version is not archived unreviewed. The ticket exists by then, so the answer is
// partial; the old request is stale, and a review of the new version finishes the
// filing on the same ticket.
func TestKnowledgeReviewKeepsACandidateChangedDuringTk(t *testing.T) {
	for _, target := range []string{"", "warp/shared-0005"} {
		t.Run(fmt.Sprintf("target=%q", target), func(t *testing.T) {
			tktest.NewStore(t)
			root := seedReviewStore(t)
			check := duplicates(t, ticketRef)
			req := review.Request{Action: "file", Ref: ticketRef, Revision: *check.Revision,
				Check: check.Duplicates.Check, Create: target == "", Ticket: target}
			before := ticketCount(t)
			if target == "" {
				before++
			}
			real, err := exec.LookPath("tk")
			if err != nil {
				t.Fatal(err)
			}
			shim := t.TempDir()
			script := "#!/bin/sh\nprintf '\\nTheirs.\\n' >> \"$CANDIDATE\"\nexec \"" + real + "\" \"$@\"\n"
			if err := os.WriteFile(filepath.Join(shim, "tk"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			path := os.Getenv("PATH")
			t.Setenv("CANDIDATE", filepath.Join(root, ticketRef))
			t.Setenv("PATH", shim+string(os.PathListSeparator)+path)
			head := reviewtest.Git(t, root, "rev-parse", "HEAD")

			doc, err := decide(t, req)
			if err == nil || doc.State != review.StatePartial || doc.Reason.Code != review.CodeNotArchived || doc.Ticket == nil || doc.Record != nil {
				t.Fatalf("filing a candidate that changed = %+v, %v; want it partial, naming the ticket", doc, err)
			}
			if !strings.HasSuffix(doc.Reason.Detail, "has changed since it was read") {
				t.Errorf("reason = %q, want it to say the candidate changed", doc.Reason.Detail)
			}
			newer := revisionOf(t, ticketRef)
			if doc.Item == nil || doc.Item.Ref != ticketRef || doc.Item.State != "candidate" || doc.Item.Revision != newer || newer == req.Revision {
				t.Errorf("item = %+v, want the newer candidate at %s", doc.Item, newer)
			}
			if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
				t.Error("the unreviewed version was committed")
			}
			ticket := doc.Ticket.ID
			t.Setenv("PATH", path)

			if doc, err := decide(t, req); err == nil || doc.Reason.Code != review.CodeStale {
				t.Errorf("the old request again = %+v, %v; want it stale", doc, err)
			}
			check = duplicates(t, ticketRef)
			if *check.Revision != newer || check.Duplicates.FiledAs == nil || *check.Duplicates.FiledAs != ticket {
				t.Fatalf("duplicates of the newer version = %+v, want it on %s", check.Duplicates, ticket)
			}
			req.Revision, req.Check = newer, check.Duplicates.Check
			doc, err = decide(t, req)
			if err != nil || doc.Ticket == nil || doc.Ticket.ID != ticket || doc.Ticket.Outcome != "already_filed" || doc.Item.Revision != newer {
				t.Fatalf("filing the newer version = %+v, %v; want it archived on %s", doc, err, ticket)
			}
			if after := ticketCount(t); after != before {
				t.Errorf("tk holds %d tickets, want %d", after, before)
			}
			if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
				t.Errorf("the filing left the store dirty:\n%s", st)
			}
		})
	}
}

// TestKnowledgeReviewConcurrentFilings: reviewers confirming one candidate at
// once make one ticket between them.
func TestKnowledgeReviewConcurrentFilings(t *testing.T) {
	tktest.NewStore(t)
	seedReviewStore(t)
	check := duplicates(t, ticketRef)
	before := ticketCount(t)
	raw := fmt.Sprintf(`{"action":"file","ref":%q,"revision":%q,"check":%q,"create":true}`, ticketRef, *check.Revision, check.Duplicates.Check)

	const reviewers = 4
	var wg sync.WaitGroup
	errs := make([]error, reviewers)
	for i := range reviewers {
		wg.Go(func() { _, errs[i] = knowledgeOutput(raw, "review") })
	}
	wg.Wait()
	landed := 0
	for _, err := range errs {
		if err == nil {
			landed++
		}
	}
	if landed != 1 {
		t.Errorf("%d of %d filings landed, want 1: %v", landed, reviewers, errs)
	}
	if after := ticketCount(t); after != before+1 {
		t.Errorf("tk went from %d to %d tickets, want one more", before, after)
	}
}
