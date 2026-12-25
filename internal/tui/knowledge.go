package tui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"loom/internal/config"
	"loom/internal/knowledge"
	"loom/internal/knowledge/review"
	"loom/internal/knowledge/store"
)

// Artifact is the corpus artifact shape, owned by the knowledge package.
// Aliased here so the TUI model code keeps referring to a local type.
type Artifact = knowledge.Artifact

// KnowledgeRoot and LoadKnowledge wrap the knowledge package so the TUI
// keeps its existing call sites.
func KnowledgeRoot() string { return knowledge.Root() }

func LoadKnowledge() ([]Artifact, error) { return knowledge.Load() }

// ----- TUI model -----

type knowledgeModel struct {
	artifacts []Artifact
	cursor    int
	offset    int
	width     int
	height    int

	showDetail   bool // sub-view: full body of selected artifact
	detailScroll int  // line offset into selected.Body when showDetail

	// filing is the duplicate-check chooser open over a ticket candidate, nil
	// when none is.
	filing *ticketFiling

	// inFlight holds the paths of ticket candidates confirmed in the chooser
	// whose ticketFiledMsg has not yet arrived. Such a candidate is still listed
	// until the archive lands, and filing it again would create a second ticket
	// before the second archive failed.
	inFlight map[string]bool

	// pendingCommits counts the deferred commits still running off the update
	// loop, which App drains before it quits: bubbletea abandons a Cmd's
	// goroutine at exit, so the steps left in the sequence — and the outcome
	// report — never run, and the gesture's file has already moved.
	pendingCommits int
}

func (m *knowledgeModel) setSize(w, h int) {
	m.width = w
	m.height = h
	m.clampOffset()
}

func (m *knowledgeModel) setArtifacts(a []Artifact) {
	var keepID string
	if s := m.selected(); s != nil {
		keepID = s.ID + "|" + s.Path
	}
	m.artifacts = a
	if keepID != "" {
		for i, x := range m.artifacts {
			if x.ID+"|"+x.Path == keepID {
				m.cursor = i
				break
			}
		}
	}
	if m.cursor >= len(m.artifacts) {
		m.cursor = max(0, len(m.artifacts)-1)
	}
	m.clampOffset()
}

func (m knowledgeModel) selected() *Artifact {
	if m.cursor >= 0 && m.cursor < len(m.artifacts) {
		return &m.artifacts[m.cursor]
	}
	return nil
}

func (m knowledgeModel) visibleRows() int {
	rows := m.height - 3 // header + footer counts
	if rows < 1 {
		rows = 1
	}
	return rows
}

func (m *knowledgeModel) clampOffset() {
	visible := m.visibleRows()
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+visible {
		m.offset = m.cursor - visible + 1
	}
	if m.offset < 0 {
		m.offset = 0
	}
}

func (m knowledgeModel) update(msg tea.Msg) (knowledgeModel, tea.Cmd) {
	if checked, ok := msg.(ticketCheckedMsg); ok {
		return m.openFiling(checked)
	}
	km, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	if m.filing != nil {
		return m.updateFiling(km)
	}
	if m.showDetail {
		switch km.String() {
		case "esc", "q", "backspace":
			m.showDetail = false
			m.detailScroll = 0
		case "p":
			return m.promote()
		case "x":
			return m.reject()
		case "e":
			return m.edit()
		case "u":
			return m.promoteToUniversal()
		case "up", "k":
			if m.detailScroll > 0 {
				m.detailScroll--
			}
		case "down", "j":
			m.detailScroll++
		case "pgup":
			m.detailScroll -= m.detailRows()
			if m.detailScroll < 0 {
				m.detailScroll = 0
			}
		case "pgdown":
			m.detailScroll += m.detailRows()
		case "g":
			m.detailScroll = 0
		}
		return m, nil
	}
	switch km.String() {
	case "enter", "v", "right", "l":
		if m.selected() != nil {
			m.showDetail = true
			m.detailScroll = 0
		}
	case "p":
		return m.promote()
	case "x":
		return m.reject()
	case "e":
		return m.edit()
	case "u":
		return m.promoteToUniversal()
	case "s":
		// Skip: leave the candidate in place, advance to the next row.
		if m.cursor < len(m.artifacts)-1 {
			m.cursor++
			m.clampOffset()
		}
		return m, statusCmd("skipped")
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
			m.clampOffset()
		}
	case "down", "j":
		if m.cursor < len(m.artifacts)-1 {
			m.cursor++
			m.clampOffset()
		}
	case "pgup":
		m.cursor -= m.visibleRows()
		if m.cursor < 0 {
			m.cursor = 0
		}
		m.clampOffset()
	case "pgdown":
		m.cursor += m.visibleRows()
		if m.cursor > len(m.artifacts)-1 {
			m.cursor = max(0, len(m.artifacts)-1)
		}
		m.clampOffset()
	case "g":
		m.cursor = 0
		m.clampOffset()
	case "G":
		m.cursor = max(0, len(m.artifacts)-1)
		m.clampOffset()
	}
	return m, nil
}

// reviewer takes the store's review lock for a gesture that runs on the update
// loop, which must not wait there for a filing in flight: a lock held elsewhere
// refuses the gesture. The gesture releases it once its files have moved, before
// its commit, so that the next gesture is not refused for this one's push.
func reviewer() (*review.Reviewer, error) { return review.Open(0) }

// gestureFailed reports a gesture that did not land. A stale one also reloads
// the list, since what it shows is no longer what the store holds.
func gestureFailed(gesture string, err error) tea.Cmd {
	line := sanitize(gesture + " failed: " + err.Error())
	switch review.CodeOf(err) {
	case review.CodeScopeMismatch, review.CodeUnsafeID:
		line += " (e)" // the key that corrects it
	case review.CodeStale:
		return tea.Batch(statusCmd(line), loadKnowledgeCmd())
	}
	return statusCmd(line)
}

// promote and reject act on the selected candidate; both close the detail
// sub-view and trigger a reload so the moved file leaves the list. edit shells
// out to $EDITOR on a draft of any selected artifact, saves what it wrote, and
// reloads on return.
func (m knowledgeModel) promote() (knowledgeModel, tea.Cmd) {
	a := m.selected()
	if a == nil {
		return m, nil
	}
	if a.Status != "candidate" {
		return m, statusCmd("only candidates can be promoted")
	}
	if a.Type == review.TicketType {
		if m.inFlight[a.Path] {
			return m, statusCmd(sanitize("already filing " + a.Title))
		}
		// A ticket is filed rather than moved, and only once the duplicate check
		// has been shown: the check reads the whole tk store, so it runs off the
		// update loop and the chooser opens when it answers.
		return m, tea.Batch(statusCmd(sanitize("checking "+a.Scope+" tickets for duplicates…")), checkTicketCmd(*a))
	}
	r, err := reviewer()
	if err != nil {
		return m, gestureFailed("promote", err)
	}
	defer r.Close()
	dest, commit, leftover, err := r.Promote(*a)
	if err != nil {
		return m, gestureFailed("promote", err)
	}
	m.showDetail = false
	m.pendingCommits++
	status := "promoted → " + shortenPath(dest)
	if leftover != "" {
		// Part of the gesture's own line, not the commit's: the promotion is
		// recorded either way, and what is wrong is the candidate still listed.
		status += " — candidate not removed, will resurface as a duplicate: " + leftover
	}
	// The move has landed, so the status and the reload go first and the git work
	// follows off the update loop: the promoted candidate leaves the list at the
	// gesture rather than at the end of the commit. Sequenced against the status,
	// since the commit's outcome composes onto that line and a batch would let the
	// plain line arrive last and wipe it; the reload stays a batch member so it is
	// not held behind git.
	return m, tea.Batch(loadKnowledgeCmd(),
		tea.Sequence(statusCmd(status), commitCmd(commit, status, " — not committed: ")))
}

func (m knowledgeModel) reject() (knowledgeModel, tea.Cmd) {
	a := m.selected()
	if a == nil {
		return m, nil
	}
	if a.Status != "candidate" {
		return m, statusCmd("only candidates can be rejected")
	}
	r, err := reviewer()
	if err != nil {
		return m, gestureFailed("reject", err)
	}
	defer r.Close()
	_, commit, err := r.Reject(*a)
	if err != nil {
		return m, gestureFailed("reject", err)
	}
	m.showDetail = false
	m.pendingCommits++
	status := "rejected — archived to _rejected/"
	// Not "not committed": the reject's record can also fail to be written at
	// all, when the store has no log.md to append the decision to. Ordered as in
	// promote: the outcome composes onto the gesture's line, so it cannot precede
	// it.
	return m, tea.Batch(loadKnowledgeCmd(),
		tea.Sequence(statusCmd(status), commitCmd(commit, status, " — record not saved: ")))
}

// commitCmd runs a gesture's deferred store commit off the update loop. The git
// work is several invocations in sequence, each bounded on its own by
// gitTimeout, so running it where bubbletea dispatches keys would freeze the
// frame for their sum. status is the line the gesture already set and
// notCommitted its own wording for a record that did not land, both carried
// through so the outcome composes onto that line rather than replacing it.
func commitCmd(commit store.Commit, status, notCommitted string) tea.Cmd {
	return func() tea.Msg {
		return knowledgeCommittedMsg{status: status, notCommitted: notCommitted, warn: commit()}
	}
}

// promoteToUniversal copies the selected validated truth to truths/universal/,
// linked back to the project truth it leaves in place, and, once the copy is
// recorded, opens $EDITOR on the universal file for the project-agnostic
// rewrite. The editor waits on the copy's commit rather than running beside it, so
// that the edit's commit never folds the promotion into it.
func (m knowledgeModel) promoteToUniversal() (knowledgeModel, tea.Cmd) {
	a := m.selected()
	if a == nil {
		return m, nil
	}
	// The artifact's own refusal is the one that applies when there is one, so it
	// is checked before the editor, and both before anything is written.
	if _, err := review.UniversalDest(KnowledgeRoot(), *a); err != nil {
		return m, gestureFailed("promote to universal", err)
	}
	// The rewrite is half the gesture, and copying a truth with no editor to
	// rewrite it would leave a project claim filed as universal.
	if editorFromEnv() == "" {
		return m, statusCmd("$VISUAL/$EDITOR not set")
	}
	r, err := reviewer()
	if err != nil {
		return m, gestureFailed("promote to universal", err)
	}
	defer r.Close()
	dest, commit, err := r.PromoteUniversal(*a)
	if err != nil {
		return m, gestureFailed("promote to universal", err)
	}
	universal := *a
	universal.Path = dest
	universal.Scope = knowledge.UniversalScope
	// The rewrite is an edit of the copy as written, so its text is read back. A
	// copy that cannot be read, or changes before the editor opens, no longer
	// matches and the edit is refused for it.
	body, _ := os.ReadFile(dest)
	universal = universal.WithBody(string(body))
	m.showDetail = false
	m.pendingCommits++
	status := "promoted → " + shortenPath(dest)
	return m, tea.Batch(loadKnowledgeCmd(), tea.Sequence(statusCmd(status), func() tea.Msg {
		return knowledgeCommittedMsg{status: status, notCommitted: " — not committed, rewrite not opened: ",
			warn: commit(), edit: &universal}
	}))
}

// editorFromEnv is the editor the edit gestures run: $VISUAL, else $EDITOR, or
// "" when neither is set.
func editorFromEnv() string {
	if editor := os.Getenv("VISUAL"); editor != "" {
		return editor
	}
	return os.Getenv("EDITOR")
}

func (m knowledgeModel) edit() (knowledgeModel, tea.Cmd) {
	a := m.selected()
	if a == nil {
		return m, nil
	}
	return m.editArtifact(*a)
}

// editArtifact runs $EDITOR on a draft of a and saves what it wrote. The store's
// own file is never handed to the editor: it stays open for as long as the
// person likes, with no review lock held, and its save would overwrite whatever
// was decided meanwhile.
func (m knowledgeModel) editArtifact(a Artifact) (knowledgeModel, tea.Cmd) {
	editor := editorFromEnv()
	if editor == "" {
		return m, statusCmd("$VISUAL/$EDITOR not set")
	}
	// Refused before the editor opens rather than after the person has typed.
	if err := review.Unchanged(a); err != nil {
		return m, gestureFailed("edit", err)
	}
	draft, err := writeDraft(a)
	if err != nil {
		return m, gestureFailed("edit", err)
	}
	// The save and its commit run inside ExecProcess's callback, which bubbletea
	// dispatches off the update loop, so the edit is counted like a gesture's
	// commit: a quit that did not wait for it would kill it. Every path out of the
	// callback reports as knowledgeEditedMsg so the count always comes back down.
	m.pendingCommits++
	return m, tea.ExecProcess(exec.Command(editor, draft), func(err error) tea.Msg {
		return finishEdit(a, draft, err)
	})
}

// draftsDir holds the text of edits in progress and of those that could not be
// saved. Under loom's state rather than the system's temporary directory, which
// is cleared behind a person who comes back for a draft later.
func draftsDir() string { return filepath.Join(config.Home(), "drafts") }

// writeDraft puts a's text in a new draft. Its name is short because its path
// has to fit the status line, and ends in .md for the editor.
func writeDraft(a Artifact) (string, error) {
	if err := os.MkdirAll(draftsDir(), 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(draftsDir(), "edit-*.md")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(a.Body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// finishEdit saves the draft an editor has left over the artifact it was made
// from, commits it, and reloads. An editor quit without saving leaves the draft
// as it was made, and that is nothing to save whatever became of the artifact
// since. The save goes through the review rules, so an artifact somebody else
// changed or moved while the editor was open is left alone; the draft is removed
// only once its text is in the store or was never changed, and otherwise the
// status line says where it is.
func finishEdit(a Artifact, draft string, editorErr error) knowledgeEditedMsg {
	body, err := os.ReadFile(draft)
	switch {
	case err != nil:
		return knowledgeEditedMsg{status: sanitize("edit failed: " + err.Error())}
	case string(body) == a.Body:
		os.Remove(draft)
		if editorErr != nil {
			return knowledgeEditedMsg{status: sanitize("editor exited: " + editorErr.Error())}
		}
		return reloadEdited(store.Warn{})
	case editorErr != nil:
		return draftKept(draft, fmt.Errorf("editor exited: %w", editorErr))
	}
	commit, err := saveEdit(a, string(body))
	if err != nil {
		return draftKept(draft, err)
	}
	os.Remove(draft)
	return reloadEdited(commit())
}

// saveEdit writes an edit under the review lock, which it can wait for: it runs
// off the update loop. As with a gesture, the lock is released before the commit.
func saveEdit(a Artifact, body string) (store.Commit, error) {
	r, err := review.Open(review.LockWait)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.Save(a, body)
}

// draftKept reports an edit that was not saved, the draft's path ahead of the
// reason because the status line is cut to the window. The list is reloaded, since
// the usual reason is that it is out of date.
func draftKept(draft string, err error) knowledgeEditedMsg {
	arts, _ := LoadKnowledge()
	return knowledgeEditedMsg{artifacts: arts, draft: draft,
		status: sanitize("edit not saved, draft kept at " + shortenPath(draft) + ": " + err.Error())}
}

func reloadEdited(warn store.Warn) knowledgeEditedMsg {
	arts, err := LoadKnowledge()
	if err != nil {
		return knowledgeEditedMsg{status: sanitize("edited — reload failed: " + err.Error())}
	}
	return knowledgeEditedMsg{artifacts: arts, warn: warn}
}

func (m knowledgeModel) detailRows() int {
	r := m.height - 4
	if a := m.selected(); a != nil {
		r -= len(contradictionLines(*a))
	}
	if r < 1 {
		r = 1
	}
	return r
}

const (
	colKnowStatus = 11
	colKnowType   = 9
	colKnowScope  = 10
	colKnowID     = 44
	colKnowAge    = 6
)

func (m knowledgeModel) view() string {
	if m.filing != nil {
		return m.filingView()
	}
	if m.showDetail {
		return m.detailView()
	}
	return m.listView()
}

func (m knowledgeModel) listView() string {
	if m.width == 0 || m.height == 0 {
		return ""
	}
	if len(m.artifacts) == 0 {
		return StyleDim.Render("  no artifacts under " + KnowledgeRoot())
	}

	var b strings.Builder
	b.WriteString("  ")
	b.WriteString(padRight(StyleColHeader.Render("STATUS"), colKnowStatus))
	b.WriteString(padRight(StyleColHeader.Render("TYPE"), colKnowType))
	b.WriteString(padRight(StyleColHeader.Render("SCOPE"), colKnowScope))
	b.WriteString(padRight(StyleColHeader.Render("ID"), colKnowID))
	b.WriteString(padRight(StyleColHeader.Render("AGE"), colKnowAge))
	b.WriteString(StyleColHeader.Render("TITLE"))
	b.WriteString("\n")

	visible := m.visibleRows()
	end := m.offset + visible
	if end > len(m.artifacts) {
		end = len(m.artifacts)
	}
	for i := m.offset; i < end; i++ {
		b.WriteString(m.renderRow(m.artifacts[i], i == m.cursor))
		b.WriteString("\n")
	}
	for i := end - m.offset; i < visible; i++ {
		b.WriteString("\n")
	}

	cValid, cCand := 0, 0
	for _, a := range m.artifacts {
		switch a.Status {
		case "validated":
			cValid++
		case "candidate":
			cCand++
		}
	}
	footer := StyleDim.Render("  ") + StyleSuccess.Render(itoa(cValid)) +
		StyleDim.Render(" validated · ") + StyleWarning.Render(itoa(cCand)) +
		StyleDim.Render(" candidate(s)")
	cConflict, cWarn := 0, 0
	for _, a := range m.artifacts {
		cConflict += len(a.Conflicts)
		cWarn += len(a.ContradictsWarnings)
	}
	if cConflict > 0 {
		footer += StyleDim.Render(" · ") + StyleDanger.Render(itoa(cConflict)) +
			StyleDim.Render(" contradiction(s) ") + StyleDanger.Render("!")
	}
	if cWarn > 0 {
		footer += StyleDim.Render(" · ") + StyleWarning.Render(itoa(cWarn)) +
			StyleDim.Render(" unresolved contradicts ") + StyleWarning.Render("?")
	}
	b.WriteString(footer)
	return b.String()
}

func (m knowledgeModel) renderRow(a Artifact, selected bool) string {
	selBg := lipgloss.NewStyle()
	if selected {
		selBg = lipgloss.NewStyle().Background(colorSurface)
	}
	var bg *lipgloss.Style
	if selected {
		bg = &selBg
	}

	var statusCell string
	switch a.Status {
	case "candidate":
		statusCell = padRightBg(selBg.Foreground(colorWarning).Render("candidate"), colKnowStatus, bg)
	case "validated":
		statusCell = padRightBg(selBg.Foreground(colorSuccess).Render("validated"), colKnowStatus, bg)
	default:
		// The frontmatter's status wins over the directory, so this is whatever the
		// file says: deprecated for a truth demoted in place, or any other text.
		statusCell = padRightBg(selBg.Foreground(colorMuted).Render(truncate(sanitize(a.Status), colKnowStatus-1)), colKnowStatus, bg)
	}

	typeCell := padRightBg(selBg.Foreground(colorAccent).Render(a.Type), colKnowType, bg)
	scopeCell := padRightBg(selBg.Foreground(colorInfo).Render(truncate(a.Scope, colKnowScope-1)), colKnowScope, bg)
	idCell := padRightBg(selBg.Foreground(colorWhite).Render(truncate(a.ID, colKnowID-1)), colKnowID, bg)

	// AGE is time since the fact was first noticed (earliest source date),
	// falling back to the file mtime when no source carried a usable date.
	var ageCell string
	basis := a.AgeBasis()
	if basis.IsZero() {
		ageCell = padRightBg(selBg.Foreground(colorMuted).Render("—"), colKnowAge, bg)
	} else {
		ageCell = padRightBg(selBg.Foreground(colorGray).Render(humanDuration(time.Since(basis))), colKnowAge, bg)
	}

	titleW := m.width - (2 + colKnowStatus + colKnowType + colKnowScope + colKnowID + colKnowAge)
	if titleW < 10 {
		titleW = 10
	}
	// A contradiction leads the title so it is seen without opening either
	// side: "!" on a candidate and the validated artifact it contradicts, "?"
	// on a candidate whose contradicts entries resolved to nothing.
	marker := ""
	switch {
	case len(a.Conflicts) > 0 || len(a.ContradictedBy) > 0:
		marker = selBg.Foreground(colorDanger).Render("! ")
	case len(a.ContradictsWarnings) > 0:
		marker = selBg.Foreground(colorWarning).Render("? ")
	}
	titleCell := marker + selBg.Foreground(colorGray).Render(truncate(a.Title, titleW-lipgloss.Width(marker)))

	sp := "  "
	if selected {
		sp = selBg.Render("  ")
	}
	line := sp + statusCell + typeCell + scopeCell + idCell + ageCell + titleCell
	if selected && m.width > 0 {
		rendered := lipgloss.Width(line)
		if rendered < m.width {
			line += selBg.Render(strings.Repeat(" ", m.width-rendered))
		}
	}
	return line
}

func (m knowledgeModel) detailView() string {
	a := m.selected()
	if a == nil {
		return ""
	}
	boxWidth := m.width - 4
	if boxWidth < 40 {
		boxWidth = 40
	}

	var b strings.Builder
	b.WriteString(StyleSection.Render(a.Title))
	b.WriteString("\n")
	b.WriteString(StyleDim.Render(a.Status + " · " + a.Type + " · " + a.Scope + " · " + a.ID))
	b.WriteString("\n")
	for _, line := range contradictionLines(*a) {
		b.WriteString(line)
		b.WriteString("\n")
	}
	b.WriteString(StyleDim.Render(shortenPath(a.Path)))
	b.WriteString("\n\n")

	bodyLines := strings.Split(a.Body, "\n")
	rows := m.detailRows()
	if m.detailScroll >= len(bodyLines) {
		m.detailScroll = max(0, len(bodyLines)-1)
	}
	end := m.detailScroll + rows
	if end > len(bodyLines) {
		end = len(bodyLines)
	}
	for i := m.detailScroll; i < end; i++ {
		b.WriteString(bodyLines[i])
		b.WriteString("\n")
	}
	if end < len(bodyLines) {
		b.WriteString(StyleDim.Render("  … " + itoa(len(bodyLines)-end) + " more line(s)"))
	}
	return StyleOverlayBorder.Width(boxWidth).Render(b.String())
}

// contradictionLines renders the detail header's contradiction links: the
// validated artifacts a candidate contradicts, the candidates contradicting a
// validated artifact, and the candidate's unresolved contradicts entries.
func contradictionLines(a Artifact) []string {
	var out []string
	for _, id := range a.Conflicts {
		out = append(out, StyleDanger.Render("! contradicts validated "+id))
	}
	for _, id := range a.ContradictedBy {
		out = append(out, StyleDanger.Render("! contradicted by candidate "+id))
	}
	for _, w := range a.ContradictsWarnings {
		out = append(out, StyleWarning.Render("? "+w))
	}
	return out
}
