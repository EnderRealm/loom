package review

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnderRealm/ticket/v8/pkg/ticket"

	"loom/internal/knowledge"
	"loom/internal/knowledge/reviewtest"
	"loom/internal/knowledge/store"
	"loom/internal/tkclient"
	"loom/internal/tktest"
)

const ticketFile = "loom-notifier-repeats-alert--20260325-101500.md"

// seedFiling is a git knowledge store holding one ticket candidate beside the
// truth candidate, and a tk store of its own.
func seedFiling(t *testing.T) (root string, a knowledge.Artifact, tk *tktest.Store) {
	t.Helper()
	tk = tktest.NewStore(t)
	root, _ = reviewtest.SeedGitCandidate(t)
	reviewtest.SeedTicketCandidate(t, root, ticketFile)
	return root, loadTicket(t), tk
}

func loadTicket(t *testing.T) knowledge.Artifact {
	t.Helper()
	arts, err := knowledge.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, a := range arts {
		if a.Type == TicketType {
			return a
		}
	}
	t.Fatal("no ticket candidate listed")
	return knowledge.Artifact{}
}

func fileCandidate(t *testing.T, a knowledge.Artifact, token, target string) (Filing, error) {
	t.Helper()
	r, err := Open(0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	return r.File(a, token, target)
}

func mustCheck(t *testing.T, a knowledge.Artifact) Check {
	t.Helper()
	check, err := CheckDuplicates(a)
	if err != nil {
		t.Fatalf("CheckDuplicates: %v", err)
	}
	return check
}

func ticketCount(t *testing.T) int {
	t.Helper()
	snap, err := tkclient.ReadSnapshot(false)
	if err != nil {
		t.Fatal(err)
	}
	return len(snap.Tickets)
}

// TestTicketCandidateIsNotPromotedIntoTheStore: a ticket's validated home is
// tk, so the move Promote performs for a truth must refuse one rather than
// invent a tickets/ tree.
func TestTicketCandidateIsNotPromotedIntoTheStore(t *testing.T) {
	root, _ := reviewtest.SeedGitCandidate(t)
	reviewtest.SeedTicketCandidate(t, root, ticketFile)
	if _, _, _, err := promoteCandidate(loadTicket(t)); CodeOf(err) != CodeNotApplicable {
		t.Fatalf("promote of a ticket candidate: err = %v, want it refused", err)
	}
	if _, err := os.Stat(filepath.Join(root, "tickets")); !os.IsNotExist(err) {
		t.Errorf("a tickets/ tree exists after a refused promote: %v", err)
	}
}

// TestRejectTicketCandidateArchivesLikeATruth: reject is the same gesture for
// every destination, archived under its own type.
func TestRejectTicketCandidateArchivesLikeATruth(t *testing.T) {
	root, _ := reviewtest.SeedGitCandidate(t)
	reviewtest.SeedTicketCandidate(t, root, ticketFile)
	dest, warn, err := rejectNow(loadTicket(t))
	if err != nil || warn.NotCommitted != "" {
		t.Fatalf("reject: %v / %q", err, warn.NotCommitted)
	}
	want := filepath.Join(root, "_candidates", "_rejected", "tickets", "loom", ticketFile)
	if dest != want {
		t.Errorf("dest = %q, want %q", dest, want)
	}
}

// TestRefusedFilingLeavesTheCandidate: tk refusing the write — here a scope tk
// has no namespace for — files nothing and archives nothing, so the candidate
// is still there to re-scope or reject.
func TestRefusedFilingLeavesTheCandidate(t *testing.T) {
	root, a, _ := seedFiling(t)
	a.Scope = "no/such"
	before := ticketCount(t)

	f, err := fileCandidate(t, a, mustCheck(t, a).Token, "")
	if err == nil || f.Ticket != "" || f.Commit != nil {
		t.Fatalf("File = %+v, %v; want tk's refusal and nothing landed", f, err)
	}
	if !strings.Contains(err.Error(), "tk:") || CodeOf(err) != CodeTicketWriteFailed {
		t.Errorf("error %q does not carry tk's own reason", err)
	}
	if _, err := os.Stat(a.Path); err != nil {
		t.Errorf("candidate gone after a refused filing: %v", err)
	}
	if after := ticketCount(t); after != before {
		t.Errorf("tk holds %d tickets, want %d", after, before)
	}
	if log := readLog(t, root); strings.Contains(log, "] file ") {
		t.Errorf("log.md records a filing that did not happen:\n%s", log)
	}
}

// TestFilingWithoutATicketTypeNeverReachesTk: the type is what tk files as, and
// a candidate missing it is refused before any write rather than defaulted.
func TestFilingWithoutATicketTypeNeverReachesTk(t *testing.T) {
	_, a, _ := seedFiling(t)
	a.TicketType = ""
	before := ticketCount(t)
	if _, err := fileCandidate(t, a, mustCheck(t, a).Token, ""); CodeOf(err) != CodeNotFileable {
		t.Fatalf("filing with no ticket_type: err = %v, want it refused", err)
	}
	if after := ticketCount(t); after != before {
		t.Errorf("tk holds %d tickets, want %d", after, before)
	}
}

// TestHostedFiling files through a tk server from a machine with no store of
// its own. The duplicate check ranks bodies and notes, and an earlier filing is
// recognised by a line of one, so both have to survive the server's answer.
func TestHostedFiling(t *testing.T) {
	root, a, tk := seedFiling(t)
	a.Title = "leaf-0007.go" // a word only a ticket's Design section holds
	want := mustCheck(t, a)
	url, _ := tk.Serve(t)
	tk.UseHosted(t, url, "")
	check := mustCheck(t, a)
	if len(want.Matches) == 0 || check.Token != want.Token {
		t.Fatalf("hosted duplicates = %+v\nlocal = %+v", check, want)
	}

	for _, target := range []string{"", "warp/shared-0005"} {
		before := ticketCount(t)
		blocked := filepath.Join(root, "_candidates", "_filed")
		if err := os.WriteFile(blocked, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		first, err := fileCandidate(t, a, mustCheck(t, a).Token, target)
		if CodeOf(err) != CodeNotArchived || first.Ticket == "" {
			t.Fatalf("File with the archive blocked = %+v, %v; want the ticket and the failure", first, err)
		}
		if err := os.Remove(blocked); err != nil {
			t.Fatal(err)
		}
		if again := mustCheck(t, a); again.Filed != first.Ticket {
			t.Errorf("the check after a filing names %q, want %s", again.Filed, first.Ticket)
		}
		second, err := fileCandidate(t, a, "", "")
		if err != nil || second.Ticket != first.Ticket || second.Outcome != OutcomeExisting {
			t.Fatalf("second attempt = %+v, %v; want %s recognised", second, err, first.Ticket)
		}
		second.Commit()
		created := 0
		if target == "" {
			created = 1
		}
		if after := ticketCount(t); after != before+created {
			t.Errorf("target %q: tk went from %d to %d tickets", target, before, after)
		}
		// A second candidate, for the note.
		reviewtest.Git(t, root, "rm", "-rq", "_candidates/_filed")
		reviewtest.Git(t, root, "commit", "-m", "clear the archive")
		reviewtest.SeedTicketCandidate(t, root, "loom-notifier-repeats-alert--20260325-101501.md")
		title := a.Title
		a = loadTicket(t)
		a.Title = title
	}
	snap, err := tkclient.ReadSnapshot(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range snap.Tickets {
		if tk.ID == "warp/shared-0005" && (len(tk.Notes) != 1 || !strings.Contains(tk.Notes[0].Text, "repeats the alert")) {
			t.Errorf("noted ticket = %+v, want the candidate's note once", tk.Notes)
		}
	}
}

// TestTicketTextCitesItsCandidate: the filed ticket is the only link back to
// the evidence, so every session the candidate cites reaches it, and the
// candidate's file, which is how a later attempt recognises the ticket. A
// corrected id does not hide it, and a sibling's filename is another candidate.
func TestTicketTextCitesItsCandidate(t *testing.T) {
	a := knowledge.Artifact{
		ID:            "ticket-x",
		Scope:         "ticket",
		Path:          "/store/_candidates/tickets/ticket/ticket-x--1.md",
		Body:          "---\nid: ticket-x\n---\n\n## Problem\n\nIt breaks.\n",
		EvidencePaths: []string{"mcp.go"},
		Sessions:      []string{"aaaa-1111", "bbbb-2222"},
	}
	text := ticketText(a, "")
	for _, want := range []string{"## Problem\n\nIt breaks.", "- mcp.go", "`ticket-x`", "`ticket/ticket-x--1.md`", "- aaaa-1111", "- bbbb-2222"} {
		if !strings.Contains(text, want) {
			t.Errorf("ticket text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "id: ticket-x") {
		t.Errorf("ticket text carries the candidate's frontmatter:\n%s", text)
	}

	snap := &tkclient.Snapshot{Tickets: []*ticket.Ticket{{ID: "ticket/t-1", Body: text}}}
	a.ID = "ticket-y"
	if id, noted := earlierFiling(snap, a); id != "ticket/t-1" || noted {
		t.Errorf("earlierFiling = %q, %v, want the ticket under a corrected id", id, noted)
	}
	line, _, _ := strings.Cut(text, "\n")
	snap.Tickets[0].Body = "## Problem\n\nIt breaks.\n\n" + line + "\n- aaaa-1111\n"
	if id, _ := earlierFiling(snap, a); id != "ticket/t-1" {
		t.Errorf("earlierFiling = %q with the line below the body, want the ticket", id)
	}
	a.Path = "/store/_candidates/tickets/ticket/ticket-x--2.md"
	if id, _ := earlierFiling(snap, a); id != "" {
		t.Errorf("earlierFiling = %q for a sibling, want none", id)
	}
}

// TestFileLogEntryBoundsFitTheLine mirrors the reject bound: every field at its
// bound still lands inside store.MessageMax, with the ticket id intact.
func TestFileLogEntryBoundsFitTheLine(t *testing.T) {
	ticketID := strings.Repeat("n", logFieldScopeMax) + "/" + strings.Repeat("t", logFieldTicketMax-logFieldScopeMax-1)
	entry := strings.TrimSpace(fileLogEntry("note", knowledge.Artifact{
		ID:    strings.Repeat("a", logFieldIDMax),
		Scope: strings.Repeat("b", logFieldScopeMax),
		Path:  strings.Repeat("d", fileLogBaseMax),
	}, ticketID))
	if n := len([]rune(entry)); n != store.MessageMax {
		t.Errorf("worst-case entry is %d runes, want exactly %d:\n%q", n, store.MessageMax, entry)
	}
	if !strings.HasSuffix(entry, "→ "+ticketID) {
		t.Errorf("worst-case entry lost its ticket id:\n%q", entry)
	}
}

// TestFiledTicketReadsItsOwnEntry: the ticket a filed item is on comes from the
// entry the filing wrote, whose filename is cut to its tail. An entry whose
// ticket id was cut, or two that disagree, name none.
func TestFiledTicketReadsItsOwnEntry(t *testing.T) {
	a := knowledge.Artifact{ID: "loom-notifier-repeats-alert", Scope: "loom", Path: ticketFile}
	sibling := a
	sibling.Path = "loom-notifier-repeats-alert--20260325-101501.md"
	long := a
	long.ID = "loom-long"
	twice := a
	twice.ID = "loom-twice"
	filed := filedTickets(fileLogEntry(gestureFile, a, "loom/a-0001") + fileLogEntry(gestureNote, sibling, "loom/b-0002") +
		fileLogEntry(gestureFile, long, "loom/"+strings.Repeat("x", 90)) +
		fileLogEntry(gestureFile, twice, "loom/c-0003") + fileLogEntry(gestureNote, twice, "loom/d-0004"))
	for _, c := range []struct {
		a    knowledge.Artifact
		want string
	}{{a, "loom/a-0001"}, {sibling, "loom/b-0002"}, {long, ""}, {twice, ""}, {knowledge.Artifact{ID: "none", Path: ticketFile}, ""}} {
		if got := filedTicket(filed, c.a); got != c.want {
			t.Errorf("filedTicket(%s, %s) = %q, want %q", c.a.ID, c.a.Path, got, c.want)
		}
	}
}

// TestHungTKReleasesTheReview: tk runs under the review lock, so one that never
// answers is given up on, also when a child of it keeps the output open.
func TestHungTKReleasesTheReview(t *testing.T) {
	_, a, _ := seedFiling(t)
	check := mustCheck(t, a)
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "tk"), []byte("#!/bin/sh\nsleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	bound := tkTimeout
	t.Cleanup(func() { tkTimeout = bound })
	tkTimeout = 200 * time.Millisecond

	start := time.Now()
	f, err := fileCandidate(t, a, check.Token, "")
	if CodeOf(err) != CodeTicketWriteFailed || f.Ticket != "" || !strings.Contains(err.Error(), "no answer after") {
		t.Errorf("filing through a hung tk = %+v, %v", f, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the filing held the lock for %s", took)
	}
}

// TestVanishedFilingIsNotFiledAgain: a person shown an earlier filing confirms
// only its archive. When the line that filing is recognised by goes before they
// do, with the matches as they were, the confirmation creates nothing.
func TestVanishedFilingIsNotFiledAgain(t *testing.T) {
	root, a, _ := seedFiling(t)
	blocked := filepath.Join(root, "_candidates", "_filed")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	first, err := fileCandidate(t, a, mustCheck(t, a).Token, "")
	if CodeOf(err) != CodeNotArchived {
		t.Fatalf("File with the archive blocked = %+v, %v", first, err)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	shown := mustCheck(t, a)
	if shown.Filed != first.Ticket {
		t.Fatalf("the check names %q, want %s", shown.Filed, first.Ticket)
	}
	before := ticketCount(t)

	ns, bare := ticket.ParseNamespacedID(first.Ticket)
	if out, err := exec.Command("tk", "--project="+ns, "edit", bare, "--description", "Rewritten.").CombinedOutput(); err != nil {
		t.Fatalf("tk edit: %v\n%s", err, out)
	}
	now := mustCheck(t, a)
	if now.Filed != "" || now.Incomplete != shown.Incomplete || !slices.Equal(now.Matches, shown.Matches) {
		t.Fatalf("check after the edit = %+v\nwant only the filing gone from %+v", now, shown)
	}

	f, err := fileCandidate(t, a, shown.Token, "")
	if CodeOf(err) != CodeDuplicatesChanged || f.Ticket != "" || f.Fresh == nil || f.Fresh.Filed != "" {
		t.Errorf("confirming the vanished filing = %+v, %v; want it refused with the fresh check", f, err)
	}
	if after := ticketCount(t); after != before {
		t.Errorf("tk went from %d to %d tickets", before, after)
	}
	if err := Unchanged(a); err != nil {
		t.Errorf("the candidate did not stay: %v", err)
	}
}

// TestRecoveryReadsPastTheCandidatesHeadings: tk splits a ticket at the headings
// in the candidate's own text, and a server returns only the sections it names.
// The filing is recognised all the same, on a new ticket and in a note, from a
// server and from a local store.
func TestRecoveryReadsPastTheCandidatesHeadings(t *testing.T) {
	const sections = "\n## Acceptance Criteria\n\n- One alert per event.\n\n## Notes\n\nSeen twice.\n\n## Impact\n\nPages somebody.\n"
	for _, hosted := range []bool{true, false} {
		for _, target := range []string{"", "warp/shared-0005"} {
			t.Run(fmt.Sprintf("hosted=%v target=%q", hosted, target), func(t *testing.T) {
				root, a, tk := seedFiling(t)
				if err := os.WriteFile(a.Path, []byte(a.Body+sections), 0o644); err != nil {
					t.Fatal(err)
				}
				reviewtest.Git(t, root, "commit", "-qam", "add sections")
				a = loadTicket(t)
				if hosted {
					url, _ := tk.Serve(t)
					tk.UseHosted(t, url, "")
				}
				blocked := filepath.Join(root, "_candidates", "_filed")
				if err := os.WriteFile(blocked, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				token := mustCheck(t, a).Token
				first, err := fileCandidate(t, a, token, target)
				if CodeOf(err) != CodeNotArchived || first.Ticket == "" {
					t.Fatalf("File with the archive blocked = %+v, %v; want the ticket and the failure", first, err)
				}
				if err := os.Remove(blocked); err != nil {
					t.Fatal(err)
				}
				before := ticketCount(t)

				if check := mustCheck(t, a); check.Filed != first.Ticket || check.Incomplete != "" {
					t.Errorf("check after the filing = %+v, want it to name %s", check, first.Ticket)
				}
				second, err := fileCandidate(t, a, token, target)
				if err != nil || second.Ticket != first.Ticket || second.Outcome != OutcomeExisting {
					t.Fatalf("the same request again = %+v, %v; want %s recognised", second, err, first.Ticket)
				}
				if warn := second.Commit(); warn.NotCommitted != "" {
					t.Errorf("the archive was not committed: %s", warn.NotCommitted)
				}
				if after := ticketCount(t); after != before {
					t.Errorf("tk went from %d to %d tickets", before, after)
				}
			})
		}
	}
}
