package review

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/EnderRealm/ticket/v8/pkg/ticket"

	"loom/internal/knowledge"
	"loom/internal/knowledge/store"
	"loom/internal/tkclient"
)

// TicketType is the artifact type of a candidate whose destination is tk rather
// than a validated tree in the knowledge store.
const TicketType = "ticket"

// ticketMatchMax bounds the duplicates the chooser offers. tk's search scores
// any shared term, so every ticket in a busy namespace matches a little; the
// head of the ranking is what a reviewer can actually judge.
const ticketMatchMax = 5

// Match is one existing ticket a candidate may duplicate.
type Match struct {
	ID     string `json:"id"` // qualified project/id
	Status string `json:"status"`
	Title  string `json:"title"`
}

// Check is the duplicate check's answer for one candidate. Incomplete names
// what the tk read could not see, so a check that may have missed a duplicate
// is not presented as one that found none. Filed is the ticket an earlier
// filing of this candidate already landed on, "" when none is known. Token
// identifies what was shown; File acts only on the answer it names.
type Check struct {
	Matches    []Match
	Incomplete string
	Filed      string
	Token      string
}

// CheckDuplicates is the duplicate check that precedes every filing: the
// candidate's title ranked against every ticket in its scope's namespace, done
// and closed included, so a defect already fixed or already refused is seen
// before it is filed again. It is the ranking `tk search` prints, read through
// the library behind it rather than parsed back out of that table, over a full
// read because the ranking counts bodies and notes.
func CheckDuplicates(a knowledge.Artifact) (Check, error) {
	snap, err := readTickets()
	if err != nil {
		return Check{}, err
	}
	return checkIn(snap, a), nil
}

func readTickets() (*tkclient.Snapshot, error) {
	snap, err := tkclient.ReadSnapshot(true)
	if err != nil {
		return nil, refuse(CodeTicketsUnavailable, "%v", err)
	}
	return snap, nil
}

func checkIn(snap *tkclient.Snapshot, a knowledge.Artifact) Check {
	var tickets []*ticket.Ticket
	for _, t := range snap.Tickets {
		if ns, _ := ticket.ParseNamespacedID(t.ID); ns == a.Scope {
			tickets = append(tickets, t)
		}
	}
	check := Check{Matches: []Match{}}
	for _, r := range ticket.Search(tickets, a.Title) {
		if len(check.Matches) == ticketMatchMax {
			break
		}
		check.Matches = append(check.Matches, Match{
			ID: r.Ticket.ID, Status: string(r.Ticket.Status), Title: r.Ticket.Title,
		})
	}
	if !snap.Complete {
		check.Incomplete = "tk could not read every ticket"
		if len(snap.Diagnostics) > 0 {
			check.Incomplete = strings.Join(snap.Diagnostics, "; ")
		}
	}
	check.Filed, _ = earlierFiling(snap, a)
	// Marshalled so that no two answers share a form: titles hold any text. Filed
	// is part of the answer: a person shown an earlier filing chose to finish it,
	// and that choice is not one to create a ticket if the filing is gone.
	shown, _ := json.Marshal([]any{a.Revision(), check.Matches, check.Incomplete, check.Filed})
	check.Token = knowledge.RevisionOf(shown)
	return check
}

// fileable refuses what tk could not take as a ticket.
func fileable(a knowledge.Artifact) error {
	if a.Type != TicketType || !isCandidate(a) {
		return refuse(CodeNotApplicable, "not a ticket candidate")
	}
	if a.TicketType != string(ticket.TypeBug) && a.TicketType != string(ticket.TypeFeature) {
		return refuse(CodeNotFileable, "ticket_type %q is not bug or feature", a.TicketType)
	}
	if strings.TrimSpace(a.Title) == "" {
		return refuse(CodeNotFileable, "candidate has no title")
	}
	return nil
}

// Outcomes of a filing, as Filing.Outcome.
const (
	OutcomeCreated = "created"
	OutcomeNoted   = "noted"
	// OutcomeExisting: an earlier filing had already written the ticket, and
	// this one only finished its archive.
	OutcomeExisting = "already_filed"
)

// Filing is what a filing did. Ticket is the ticket the candidate is on, ""
// when none was written; Path is where the archive put the candidate and Commit
// its deferred record, both unset when the archive never landed. Fresh is the
// duplicate check as it stands, set when it is no longer the one the caller's
// token names.
type Filing struct {
	Ticket  string
	Outcome string
	Path    string
	Commit  store.Commit
	Fresh   *Check
}

// File files a ticket candidate into tk — a new ticket in the candidate's scope
// when target is empty, otherwise a note on target, the ticket the reviewer
// chose — then archives the candidate under _candidates/_filed/ and records the
// filing in log.md, deferring the commit as Reject does. token is the Check the
// reviewer chose from: the check is run again here, and a different answer
// refuses the filing so that a person sees it.
//
// tk is written first and the store second, and the two cannot be one unit. A
// failed tk write leaves the candidate in place and returns no ticket. A tk
// write followed by an archive that never landed returns the ticket with a
// CodeNotArchived error; a candidate that changed while tk ran is one such, and
// its new version stays for review. The candidate is then still listed, and so it is when
// the process died between the two or the answer was lost, so tk is searched
// first for the text an earlier filing left: when a ticket carries it, tk is
// not written again and only the archive is done. That comes before the token,
// since the ticket the candidate became changes the check's answer.
func (r *Reviewer) File(a knowledge.Artifact, token, target string) (Filing, error) {
	if err := fileable(a); err != nil {
		return Filing{}, err
	}
	dest := filepath.Join(r.root, "_candidates", "_filed", "tickets", a.Scope, filepath.Base(a.Path))
	// Both checked before tk is read: neither needs its answer, and a destination
	// already taken would otherwise surface only after a ticket exists for a
	// candidate that cannot be archived.
	if err := Unchanged(a); err != nil {
		return Filing{}, err
	}
	if err := unoccupied(dest); err != nil {
		return Filing{}, err
	}
	snap, err := readTickets()
	if err != nil {
		return Filing{}, err
	}

	var f Filing
	gesture, done := gestureFile, "filed"
	if target != "" {
		gesture, done = gestureNote, "noted on"
	}
	if id, noted := earlierFiling(snap, a); id != "" {
		f.Ticket, f.Outcome = id, OutcomeExisting
		gesture, done = gestureFile, "already filed as"
		if noted {
			gesture, done = gestureNote, "already noted on"
		}
	} else {
		if fresh := checkIn(snap, a); fresh.Token != token {
			return Filing{Fresh: &fresh}, refuse(CodeDuplicatesChanged, "the duplicate check now has a different answer — check again")
		}
		if target != "" && !slices.ContainsFunc(snap.Tickets, func(t *ticket.Ticket) bool { return t.ID == target }) {
			return Filing{}, refuse(CodeTicketNotFound, "no ticket %s", target)
		}
	}

	archived := false
	commit, err := store.ApplyDeferred(r.root, Subject(gesture, a), func(tx *store.Tx) error {
		if err := unchanged(tx.ReadFile, a); err != nil {
			return err
		}
		if f.Outcome == "" {
			if target == "" {
				id, err := createTicket(a)
				if err != nil {
					return err
				}
				f.Ticket, f.Outcome = id, OutcomeCreated
			} else {
				if err := noteTicket(a, target); err != nil {
					return err
				}
				f.Ticket, f.Outcome = target, OutcomeNoted
			}
			// Again, since tk took its time and a writer that does not take the
			// review lock may have used it: the archive would hold, and the commit
			// publish, a version nobody has reviewed.
			if err := unchanged(tx.ReadFile, a); err != nil {
				return err
			}
		}
		if err := tx.Rename(a.Path, dest); err != nil {
			return err
		}
		archived = true
		tx.Droppable(dest)
		return tx.Append(r.logPath(), fileLogEntry(gesture, a, f.Ticket))
	})
	switch {
	case err != nil && f.Ticket == "":
		return Filing{}, err
	case err != nil && !archived:
		reason := store.ShortReason(err)
		if CodeOf(err) == CodeStale {
			reason = err.Error() // the bound would cut it inside the filename
		}
		return f, refuse(CodeNotArchived, "%s %s, but the candidate was not archived: %s", done, f.Ticket, reason)
	case err != nil:
		commit = withReason(commit, store.ShortReason(err))
	}
	f.Path, f.Commit = dest, commit
	return f, nil
}

// sourcesLead and sourcesTail are the two ends of the line that identifies a
// filed text, `Sources: loom ticket candidate `<id>` (`<scope>/<filename>`), from
// session(s):`. The filename is what identifies the candidate, since siblings
// share an id, and the line is how a later attempt recognises its own filing.
const sourcesLead = "Sources: loom ticket candidate `"

func sourcesTail(a knowledge.Artifact) string {
	return "` (`" + a.Scope + "/" + filepath.Base(a.Path) + "`), from session(s):"
}

// earlierFiling is the ticket whose description or notes carry a's own Sources
// line, and whether it is a note that does. The id in that line is not compared:
// a candidate's id: may be corrected between two attempts. Every namespace is
// searched, since a ticket can be moved and a note can go to any project's. An
// incomplete snapshot cannot rule a filing out, which Check.Incomplete says.
func earlierFiling(snap *tkclient.Snapshot, a knowledge.Artifact) (id string, noted bool) {
	tail := sourcesTail(a)
	cites := func(text string) bool {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, sourcesLead) && strings.HasSuffix(line, tail) {
				return true
			}
		}
		return false
	}
	for _, t := range snap.Tickets {
		if cites(t.Body) {
			return t.ID, false
		}
		for _, n := range t.Notes {
			if cites(n.Text) {
				return t.ID, true
			}
		}
	}
	return "", false
}

// createTicket runs `tk create` in the candidate's namespace and returns the
// new ticket's qualified id. tk prints the created ticket as its document, and
// the id is read from that document's frontmatter.
func createTicket(a knowledge.Artifact) (string, error) {
	// --project= keeps the scope from ever being read as a flag, and `--` does
	// the same for a title that begins with a dash.
	out, err := runTK("--project="+a.Scope, "create", "-t", a.TicketType,
		"-d", ticketText(a, ""), "--", a.Title)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(out), "\n")
	if len(lines) < 2 || lines[0] != "---" || !strings.HasPrefix(lines[1], "id: ") {
		return "", refuse(CodeTicketWriteFailed, "tk create printed no ticket id — file again: a ticket it did write is found and not written twice")
	}
	return a.Scope + "/" + strings.TrimSpace(strings.TrimPrefix(lines[1], "id: ")), nil
}

// noteTicket appends the candidate to an existing ticket, whose id File has
// found among tk's and so is qualified, as a note, which is
// the project's standing rule for a duplicate: add context to the ticket that
// exists rather than file another.
func noteTicket(a knowledge.Artifact, target string) error {
	ns, bare := ticket.ParseNamespacedID(target)
	lead := fmt.Sprintf("Also reported by loom ticket candidate `%s`: %s", a.ID, a.Title)
	_, err := runTK("--project="+ns, "add-note", "--", bare, ticketText(a, lead))
	return err
}

// ticketText is the body a candidate files as: the ticket's description, or
// with a lead line a note. The sessions that surfaced it, the filed ticket's only
// link back to the evidence, come ahead of the candidate's own text, because tk
// reads headings in that text. A ticket from a tk server is put together from
// its named sections, which leave out whatever follows another heading after
// `## Acceptance`, and the line above the sessions is what earlierFiling needs.
func ticketText(a knowledge.Artifact, lead string) string {
	var b strings.Builder
	if lead != "" {
		b.WriteString(lead + "\n\n")
	}
	b.WriteString(sourcesLead + a.ID + sourcesTail(a) + "\n")
	for _, s := range a.Sessions {
		b.WriteString("- " + s + "\n")
	}
	b.WriteString("\n")
	if body := candidateBody(a.Body); body != "" {
		b.WriteString(body + "\n\n")
	}
	if len(a.EvidencePaths) > 0 {
		b.WriteString("Evidence:\n")
		for _, p := range a.EvidencePaths {
			b.WriteString("- " + p + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// candidateBody is the markdown after a candidate's frontmatter.
func candidateBody(body string) string {
	lines := strings.Split(body, "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != "---" {
		return strings.TrimSpace(body)
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
		}
	}
	return ""
}

// tkTimeout bounds one tk write. File holds the review lock over it, so a tk
// that hangs would refuse every other review for as long. A tk killed by it may
// have written its ticket, which the next attempt finds.
var tkTimeout = 30 * time.Second

// runTK runs the tk CLI with args as argv — never through a shell — and
// returns its stdout. stderr is folded into the error rather than forwarded:
// the TUI owns the terminal, and a command's stderr is its own.
func runTK(args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), tkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tk", args...)
	// A child of the killed tk can still hold the output pipes, which Run would
	// otherwise wait on.
	cmd.WaitDelay = time.Second
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, refuse(CodeTicketWriteFailed, "tk: no answer after %s", tkTimeout)
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			line, _, _ := strings.Cut(msg, "\n")
			return nil, refuse(CodeTicketWriteFailed, "tk: %s", line)
		}
		return nil, refuse(CodeTicketWriteFailed, "tk: %v", err)
	}
	return stdout.Bytes(), nil
}

// The gesture a filing is logged under: a ticket created, or a note added to an
// existing one.
const (
	gestureFile = "file"
	gestureNote = "note"
)

// fileLogFormat is the store's log.md convention for a filing: the gesture,
// the candidate (fileLogSubjectFormat), and the ticket it landed on.
const (
	fileLogFormat        = "## [%s] %s %s → %s"
	fileLogSubjectFormat = "%s | %s | ticket candidate %s"
)

// Bounds for the two fields a filing adds to a reject's. The gesture is one of
// two constants. A ticket id is bounded per half, since the allow-list would
// rewrite the separator between them: the namespace at the scope's bound, the
// id at what is left of logFieldTicketMax once the "/" is counted.
const (
	logFieldGestureMax = 4
	logFieldTicketMax  = 60
)

var fileLogFixedRunes = len([]rune(fmt.Sprintf(fileLogFormat, "2006-01-02", "",
	fmt.Sprintf(fileLogSubjectFormat, "", "", ""), "")))

// fileLogBaseMax is derived like logFieldBaseMax, so the worst-case entry
// still fits store.MessageMax.
var fileLogBaseMax = store.MessageMax - fileLogFixedRunes - logFieldGestureMax - logFieldIDMax -
	logFieldScopeMax - logFieldTicketMax

// fileLogEntry renders a filing in the store's log.md convention. It is the
// record that the candidate became a ticket, as the reject entry is the record
// that one was refused; the basename says which sibling, as it does there.
func fileLogEntry(gesture string, a knowledge.Artifact, ticketID string) string {
	entry := fmt.Sprintf(fileLogFormat,
		time.Now().Format("2006-01-02"),
		logField(gesture, logFieldGestureMax),
		fileLogSubject(a),
		logTicketField(ticketID))
	return "\n" + store.SanitizeRecord(entry) + "\n"
}

// fileLogSubject is the candidate's part of a filing's entry, bounded: what is
// written, and what the entry is found again by.
func fileLogSubject(a knowledge.Artifact) string {
	return fmt.Sprintf(fileLogSubjectFormat,
		logField(a.ID, logFieldIDMax),
		logField(a.Scope, logFieldScopeMax),
		logFieldTail(filepath.Base(a.Path), fileLogBaseMax))
}

// fileLogLine matches a filing's entry: its subject, and the ticket it names.
var fileLogLine = regexp.MustCompile(`^## \[\d{4}-\d{2}-\d{2}\] (?:` + gestureFile + `|` + gestureNote + `) (.+) → (\S+)$`)

// filedTickets reads log.md's filings: the tickets each candidate's subject is
// recorded against.
func filedTickets(log string) map[string][]string {
	out := map[string][]string{}
	for _, line := range strings.Split(log, "\n") {
		if m := fileLogLine.FindStringSubmatch(line); m != nil && !slices.Contains(out[m[1]], m[2]) {
			out[m[1]] = append(out[m[1]], m[2])
		}
	}
	return out
}

// filedTicket is the ticket the log records a's filing on, "" when it records
// none, records several, or holds an id the entry's bounds cut or rewrote.
func filedTicket(filed map[string][]string, a knowledge.Artifact) string {
	ids := filed[fileLogSubject(a)]
	if len(ids) != 1 || strings.ContainsAny(ids[0], "…?") {
		return ""
	}
	return ids[0]
}

// logTicketField bounds a qualified ticket id to logFieldTicketMax runes,
// each half through the allow-list on its own.
func logTicketField(id string) string {
	ns, bare := ticket.ParseNamespacedID(id)
	return logField(ns, logFieldScopeMax) + "/" + logField(bare, logFieldTicketMax-logFieldScopeMax-1)
}
