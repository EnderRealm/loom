package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"loom/internal/knowledge/review"
	"loom/internal/knowledge/store"
)

// ticketFiling is the chooser open over a ticket candidate: row 0 files a new
// ticket, row i adds a note to Matches[i-1]. When an earlier filing already wrote
// the candidate's ticket, row 0 is the only one and finishes the archive.
type ticketFiling struct {
	art    Artifact
	check  review.Check
	cursor int
}

// rows are the chooser's choices, as shown.
func (f ticketFiling) rows() []string {
	if f.check.Filed != "" {
		return []string{sanitize("finish: archive the candidate, already filed as " + f.check.Filed)}
	}
	rows := []string{"file a new ticket"}
	for _, t := range f.check.Matches {
		rows = append(rows, sanitize("add a note to "+t.ID+" ["+t.Status+"] "+t.Title))
	}
	return rows
}

// ticketCheckedMsg is the duplicate check returning for art.
type ticketCheckedMsg struct {
	art   Artifact
	check review.Check
	err   error
}

// ticketFiledMsg is a filing returning. commit is the deferred record of the
// archive, nil when the archive never landed — the tk write alone, or nothing.
type ticketFiledMsg struct {
	path   string
	status string
	commit store.Commit
	stale  bool // the candidate is not the one listed, so the list is reloaded
}

func checkTicketCmd(a Artifact) tea.Cmd {
	return func() tea.Msg {
		check, err := review.CheckDuplicates(a)
		return ticketCheckedMsg{art: a, check: check, err: err}
	}
}

// fileTicketCmd runs the filing off the update loop: tk and the archive move
// are each a process or a filesystem walk, and the frame would freeze for both.
// Off it, the filing can also wait for a review in progress elsewhere.
func fileTicketCmd(a Artifact, token, target string) tea.Cmd {
	return func() tea.Msg {
		filed := ticketFiledMsg{path: a.Path}
		f, err := fileTicket(a, token, target)
		switch {
		case err != nil && f.Ticket == "" && target == "":
			filed.status = "file failed: " + err.Error()
		case err != nil && f.Ticket == "":
			filed.status = "note failed: " + err.Error()
		case err != nil:
			filed.status = err.Error()
		case f.Outcome == review.OutcomeExisting:
			filed.status = "already filed as " + f.Ticket + " — archived to _filed/"
		case f.Outcome == review.OutcomeNoted:
			filed.status = "noted on " + f.Ticket + " — archived to _filed/"
		default:
			filed.status = "filed " + f.Ticket + " — archived to _filed/"
		}
		filed.status, filed.commit = sanitize(filed.status), f.Commit
		filed.stale = review.CodeOf(err) == review.CodeStale
		return filed
	}
}

func fileTicket(a Artifact, token, target string) (review.Filing, error) {
	r, err := review.Open(review.LockWait)
	if err != nil {
		return review.Filing{}, err
	}
	defer r.Close()
	return r.File(a, token, target)
}

// openFiling opens the chooser once the duplicate check has answered. A check
// that failed opens nothing: filing without one is what the standing rule
// forbids.
func (m knowledgeModel) openFiling(msg ticketCheckedMsg) (knowledgeModel, tea.Cmd) {
	if msg.err != nil {
		return m, statusCmd(sanitize("duplicate check failed: " + msg.err.Error()))
	}
	m.filing = &ticketFiling{art: msg.art, check: msg.check}
	return m, nil
}

func (m knowledgeModel) updateFiling(km tea.KeyMsg) (knowledgeModel, tea.Cmd) {
	f := *m.filing
	switch km.String() {
	case "esc", "q":
		m.filing = nil
		return m, statusCmd("filing cancelled")
	case "up", "k":
		if f.cursor > 0 {
			f.cursor--
		}
	case "down", "j":
		if f.cursor < len(f.rows())-1 {
			f.cursor++
		}
	case "enter":
		target := ""
		if f.cursor > 0 {
			target = f.check.Matches[f.cursor-1].ID
		}
		m.filing = nil
		m.showDetail = false
		// A chooser opened before an earlier confirm on the same candidate would
		// otherwise file it twice.
		if m.inFlight[f.art.Path] {
			return m, statusCmd(sanitize("already filing " + f.art.Title))
		}
		if m.inFlight == nil {
			m.inFlight = map[string]bool{}
		}
		m.inFlight[f.art.Path] = true
		// Counted from here, not from the commit: a quit while tk is writing
		// would otherwise abandon the archive the ticket is waiting on.
		m.pendingCommits++
		// Sequenced so the filing's own outcome always replaces this line.
		return m, tea.Sequence(statusCmd(sanitize("filing "+f.art.Title+"…")), fileTicketCmd(f.art, f.check.Token, target))
	}
	m.filing = &f
	return m, nil
}

func (m knowledgeModel) filingView() string {
	f := m.filing
	boxWidth := m.width - 4
	if boxWidth < 40 {
		boxWidth = 40
	}
	var b strings.Builder
	// Every field here is data: the candidate is transcript-derived and the
	// matches and diagnostics come from the shared tk store, so each line is
	// stripped of terminal controls before it is truncated or styled.
	b.WriteString(StyleSection.Render(sanitize("File " + f.art.TicketType + " in " + f.art.Scope + ": " + f.art.Title)))
	b.WriteString("\n")
	b.WriteString(StyleDim.Render(sanitize(shortenPath(f.art.Path))))
	b.WriteString("\n\n")
	if f.check.Filed != "" {
		b.WriteString(StyleWarning.Render(sanitize("an earlier filing wrote " + f.check.Filed + " and did not archive the candidate")))
	} else if len(f.check.Matches) == 0 {
		b.WriteString(StyleDim.Render(sanitize("no existing " + f.art.Scope + " ticket matches the title")))
	} else {
		b.WriteString(StyleWarning.Render(sanitize("possible duplicates in " + f.art.Scope + ", best first")))
	}
	b.WriteString("\n")
	if f.check.Incomplete != "" {
		b.WriteString(StyleWarning.Render("! tk store read incomplete — a duplicate may be missing: " + sanitize(f.check.Incomplete)))
		b.WriteString("\n")
	}
	b.WriteString("\n")
	for i, row := range f.rows() {
		prefix := "  "
		if i == f.cursor {
			prefix = "> "
		}
		b.WriteString(truncate(prefix+row, boxWidth-4))
		b.WriteString("\n")
	}
	return StyleOverlayBorder.Width(boxWidth).Render(b.String())
}
