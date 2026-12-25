package review

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"loom/internal/knowledge"
	"loom/internal/knowledge/store"
)

// State values of a document. The contract is docs/knowledge-review.md.
const (
	StateOK = "ok"
	// StateEmpty: the store was read in full and no item matches.
	StateEmpty = "empty"
	// StateNotFound: the store holds no item at the ref.
	StateNotFound = "not_found"
	// StateUnavailable: the store or tk could not be read. Nothing was written.
	StateUnavailable = "unavailable"
	// StateRefused: the request does not apply as things stand. Nothing was
	// written.
	StateRefused = "refused"
	// StateFailed: a write was attempted and did not land.
	StateFailed = "failed"
	// StatePartial: the first of an action's two writes landed and the second
	// did not.
	StatePartial = "partial"
)

func stateOf(code string) string {
	switch code {
	case CodeNotFound:
		return StateNotFound
	case CodeStoreMissing, CodeStoreUnreadable, CodeItemUnreadable, CodeTicketsUnavailable:
		return StateUnavailable
	case CodeWriteFailed, CodeTicketWriteFailed:
		return StateFailed
	case CodeNotArchived, CodeNotRemoved:
		return StatePartial
	}
	return StateRefused
}

// reasonOf is err as a document's reason. An error with no code of its own is
// the filesystem's, from a write.
func reasonOf(err error) *Reason {
	var r *Reason
	if errors.As(err, &r) {
		return r
	}
	return &Reason{Code: CodeWriteFailed, Detail: err.Error()}
}

// Coverage is what a reading of the store left out, of the whole store whatever
// was asked for.
type Coverage struct {
	Complete bool      `json:"complete"`
	Skipped  []Skipped `json:"skipped"`
}

// Skipped is one file or directory that could not be read as items.
type Skipped struct {
	Path   string `json:"path"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// Item is one artifact or candidate, without its text.
type Item struct {
	Ref          string    `json:"ref"`
	Revision     string    `json:"revision"`
	ID           string    `json:"id"`
	Type         string    `json:"type"`
	Scope        string    `json:"scope"`
	State        string    `json:"state"`
	Status       string    `json:"status"`
	Title        string    `json:"title"`
	TicketType   *string   `json:"ticket_type"`
	FirstNoticed *string   `json:"first_noticed"`
	ModifiedAt   time.Time `json:"modified_at"`

	Evidence []Evidence `json:"evidence"`
	Sources  []Source   `json:"sources"`
	Tickets  []string   `json:"tickets"`
	FiledAs  *string    `json:"filed_as"`

	Conflicts           []Link   `json:"conflicts"`
	ContradictedBy      []Link   `json:"contradicted_by"`
	ContradictsWarnings []string `json:"contradicts_warnings"`
}

// Evidence is one `evidence:` entry; what the entry does not carry is null.
type Evidence struct {
	Path   *string `json:"path"`
	Line   *string `json:"line"`
	Commit *string `json:"commit"`
	Note   *string `json:"note"`
}

// Source is one `sources:` entry that names more than a ticket.
type Source struct {
	Session *string `json:"session"`
	Project *string `json:"project"`
	Date    *string `json:"date"`
	Role    *string `json:"role"`
	Note    *string `json:"note"`
}

// Link is a contradiction's other side: an id, and every item carrying it.
type Link struct {
	ID   string   `json:"id"`
	Refs []string `json:"refs"`
}

// ListDocument answers List. Items and Skipped are null when unavailable.
type ListDocument struct {
	State  string  `json:"state"`
	Reason *Reason `json:"reason"`
	Coverage
	Items []Item `json:"items"`
}

// ShowDocument answers Show.
type ShowDocument struct {
	State  string  `json:"state"`
	Reason *Reason `json:"reason"`
	Coverage
	Item *ItemWithBody `json:"item"`
}

// ItemWithBody is an item and its whole file, frontmatter included.
type ItemWithBody struct {
	Item
	Body string `json:"body"`
}

// DuplicatesDocument answers Duplicates. Revision is the candidate's the check
// was made for, and CheckResult is null unless the state is ok.
type DuplicatesDocument struct {
	State      string       `json:"state"`
	Reason     *Reason      `json:"reason"`
	Ref        string       `json:"ref"`
	Revision   *string      `json:"revision"`
	Duplicates *CheckResult `json:"duplicates"`
}

// CheckResult is a Check as a document carries it.
type CheckResult struct {
	Check      string  `json:"check"`
	Matches    []Match `json:"matches"`
	Incomplete *string `json:"incomplete"`
	FiledAs    *string `json:"filed_as"`
}

func newCheckResult(c Check) *CheckResult {
	return &CheckResult{Check: c.Token, Matches: c.Matches, Incomplete: optional(c.Incomplete), FiledAs: optional(c.Filed)}
}

// States are the item states, in the order List reports them.
var States = []string{knowledge.StateCandidate, knowledge.StateValidated, knowledge.StateRejected, knowledge.StateFiled}

// List reports the store's items in the given scopes and states, or in all when
// none is given. An unavailable document comes back with its Reason as the
// error.
func List(scopes, states []string) (*ListDocument, error) {
	c, err := readCatalog()
	if err != nil {
		doc := &ListDocument{Reason: reasonOf(err)}
		doc.State = stateOf(doc.Reason.Code)
		return doc, doc.Reason
	}
	doc := &ListDocument{State: StateOK, Coverage: c.coverage, Items: []Item{}}
	for _, a := range c.items {
		if (len(scopes) == 0 || slices.Contains(scopes, a.Scope)) && (len(states) == 0 || slices.Contains(states, a.State)) {
			doc.Items = append(doc.Items, c.item(a))
		}
	}
	if len(doc.Items) == 0 && doc.Complete {
		doc.State = StateEmpty
	}
	return doc, nil
}

// Show reports the item at ref with its text.
func Show(ref string) (*ShowDocument, error) {
	doc := &ShowDocument{State: StateOK}
	c, err := readCatalog()
	if err == nil {
		doc.Coverage = c.coverage
		var a knowledge.Artifact
		if a, err = c.find(ref); err == nil {
			doc.Item = &ItemWithBody{Item: c.item(a), Body: a.Body}
			return doc, nil
		}
	}
	doc.Reason = reasonOf(err)
	doc.State = stateOf(doc.Reason.Code)
	return doc, doc.Reason
}

// Duplicates runs the duplicate check for the ticket candidate at ref.
func Duplicates(ref string) (*DuplicatesDocument, error) {
	doc := &DuplicatesDocument{State: StateOK, Ref: ref}
	if err := doc.fill(); err != nil {
		doc.Reason = reasonOf(err)
		doc.State = stateOf(doc.Reason.Code)
		return doc, doc.Reason
	}
	return doc, nil
}

func (doc *DuplicatesDocument) fill() error {
	c, err := readCatalog()
	if err != nil {
		return err
	}
	a, err := c.find(doc.Ref)
	if err != nil {
		return err
	}
	doc.Revision = optional(a.Revision())
	if err := fileable(a); err != nil {
		return err
	}
	check, err := CheckDuplicates(a)
	if err != nil {
		return err
	}
	doc.Duplicates = newCheckResult(check)
	return nil
}

// Review actions, as Request.Action.
const (
	ActionValidate = "validate"
	ActionReject   = "reject"
	ActionRestore  = "restore"
	ActionEdit     = "edit"
	ActionCopy     = "copy_to_universal"
	ActionFile     = "file"
)

// Request is one review decision: the item, the revision of it the person saw,
// and what the action needs. Body is edit's. Check is the token of the
// duplicate check file is made on, with either Create or the Ticket to note.
type Request struct {
	Action   string `json:"action"`
	Ref      string `json:"ref"`
	Revision string `json:"revision"`
	Body     string `json:"body"`
	Check    string `json:"check"`
	Create   bool   `json:"create"`
	Ticket   string `json:"ticket"`
}

// validate refuses a request that is not one decision: a required field left
// out, or one the action does not take, which would otherwise be dropped.
func (q Request) validate() error {
	switch q.Action {
	case ActionValidate, ActionReject, ActionRestore, ActionCopy, ActionEdit, ActionFile:
	case "":
		return fmt.Errorf("request: action is required")
	default:
		return fmt.Errorf("request: unknown action %q", q.Action)
	}
	if q.Ref == "" || q.Revision == "" {
		return fmt.Errorf("request: %s requires ref and revision", q.Action)
	}
	if q.Action == ActionEdit && q.Body == "" {
		return fmt.Errorf("request: edit requires body")
	}
	if q.Action == ActionFile {
		if q.Check == "" {
			return fmt.Errorf("request: file requires check, from `loom knowledge duplicates`")
		}
		if q.Create == (q.Ticket != "") {
			return fmt.Errorf("request: file requires either create or ticket")
		}
	}
	for _, f := range []struct {
		name, action string
		set          bool
	}{
		{"body", ActionEdit, q.Body != ""},
		{"check", ActionFile, q.Check != ""},
		{"create", ActionFile, q.Create},
		{"ticket", ActionFile, q.Ticket != ""},
	} {
		if f.set && f.action != q.Action {
			return fmt.Errorf("request: %s does not take %s", q.Action, f.name)
		}
	}
	return nil
}

// ReviewDocument is what became of a Request. Item is where the item stands
// now. It is null when the store was never read (busy, store_missing,
// store_unreadable) or the item could not be (item_unreadable), which says
// nothing of whether the item is there; when no item was found at the ref; and
// when its file could not be read back afterwards, which on a stale refusal
// means it is gone. Ticket is the ticket a filing
// is on. Record is how the store recorded what landed, null when nothing did.
// Duplicates is the check as it stands, on a filing refused because it changed.
type ReviewDocument struct {
	State      string       `json:"state"`
	Reason     *Reason      `json:"reason"`
	Action     string       `json:"action"`
	Ref        string       `json:"ref"`
	Item       *ItemState   `json:"item"`
	Ticket     *TicketState `json:"ticket"`
	Record     *Record      `json:"record"`
	Duplicates *CheckResult `json:"duplicates"`
}

// ItemState is an item's identity and where it stands.
type ItemState struct {
	Ref      string `json:"ref"`
	Revision string `json:"revision"`
	State    string `json:"state"`
}

// TicketState is the ticket a candidate landed on and how: an Outcome constant.
type TicketState struct {
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
}

// Record is store.Warn as a document carries it.
type Record struct {
	Committed   bool    `json:"committed"`
	CommitError *string `json:"commit_error"`
	Pushed      bool    `json:"pushed"`
	PushError   *string `json:"push_error"`
}

// Do performs one review decision. A request that is not one comes back with no
// document; anything short of done, with a document and its Reason as the error.
// The review lock is held until the record is committed and pushed, so that the
// next decision is not taken on an item, or a log.md, whose last change is still
// uncommitted.
func Do(q Request) (*ReviewDocument, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	doc := &ReviewDocument{State: StateOK, Action: q.Action, Ref: q.Ref}
	if err := doc.apply(q); err != nil {
		doc.Reason = reasonOf(err)
		doc.State = stateOf(doc.Reason.Code)
		return doc, doc.Reason
	}
	return doc, nil
}

func (doc *ReviewDocument) apply(q Request) error {
	r, err := Open(LockWait)
	if err != nil {
		return err
	}
	defer r.Close()
	c, err := readCatalog()
	if err != nil {
		return err
	}
	a, err := c.find(q.Ref)
	if err != nil {
		return err
	}
	doc.Item = r.itemState(a.Path, a.State)
	if a.Revision() != q.Revision {
		return refuse(CodeStale, "%s has changed since revision %s", q.Ref, q.Revision)
	}
	if err := doc.act(r, a, q); err != nil {
		// With nothing landed the item is where it was, but not always as it was:
		// another writer's change is what stale refuses, and a write that failed
		// part-way has changed the file.
		if doc.Record == nil {
			doc.Item = r.itemState(a.Path, a.State)
		}
		return err
	}
	return nil
}

func (doc *ReviewDocument) act(r *Reviewer, a knowledge.Artifact, q Request) error {
	landed := func(path, state string, commit store.Commit) {
		doc.Item = r.itemState(path, state)
		w := commit()
		doc.Record = &Record{
			Committed: w.NotCommitted == "", CommitError: optional(w.NotCommitted),
			Pushed: w == store.Warn{}, PushError: optional(w.NotPushed),
		}
	}
	switch q.Action {
	case ActionValidate:
		dest, commit, leftover, err := r.Promote(a)
		if err != nil {
			return err
		}
		landed(dest, knowledge.StateValidated, commit)
		if leftover != "" {
			return refuse(CodeNotRemoved, "validated, but the candidate was not removed: %s", leftover)
		}
	case ActionReject:
		dest, commit, err := r.Reject(a)
		if err != nil {
			return err
		}
		landed(dest, knowledge.StateRejected, commit)
	case ActionRestore:
		dest, commit, err := r.Restore(a)
		if err != nil {
			return err
		}
		landed(dest, knowledge.StateCandidate, commit)
	case ActionCopy:
		dest, commit, err := r.PromoteUniversal(a)
		if err != nil {
			return err
		}
		landed(dest, knowledge.StateValidated, commit)
	case ActionEdit:
		commit, err := r.Edit(a, q.Body)
		if err != nil {
			return err
		}
		landed(a.Path, a.State, commit)
	case ActionFile:
		f, err := r.File(a, q.Check, q.Ticket)
		if f.Ticket != "" {
			doc.Ticket = &TicketState{ID: f.Ticket, Outcome: f.Outcome}
		}
		if f.Fresh != nil {
			doc.Duplicates = newCheckResult(*f.Fresh)
		}
		if err != nil {
			return err
		}
		landed(f.Path, knowledge.StateFiled, f.Commit)
	}
	return nil
}

// itemState is the item at path as it is on disk, nil when none is there.
func (r *Reviewer) itemState(path, state string) *ItemState {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return &ItemState{Ref: refOf(r.root, path), Revision: knowledge.RevisionOf(body), State: state}
}

// refOf is an item's identity: its path within the store, slash-separated.
func refOf(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

// catalog is one reading of the store as the documents report it.
type catalog struct {
	root     string
	items    []knowledge.Artifact
	coverage Coverage
	filed    map[string][]string // log.md's filings
}

func readCatalog() (*catalog, error) {
	reading, err := knowledge.ReadAll()
	if err != nil {
		return nil, storeReason(err)
	}
	c := &catalog{root: knowledge.Root(), items: reading.Artifacts, coverage: Coverage{Skipped: []Skipped{}}}
	skip := func(path, code, detail string) {
		c.coverage.Skipped = append(c.coverage.Skipped, Skipped{Path: refOf(c.root, path), Code: code, Detail: detail})
	}
	for _, s := range reading.Skips {
		skip(s.Path, s.Code, s.Detail)
	}
	if slices.ContainsFunc(c.items, func(a knowledge.Artifact) bool { return a.State == knowledge.StateFiled }) {
		path := filepath.Join(c.root, logName)
		log, err := os.ReadFile(path)
		if err != nil {
			skip(path, knowledge.SkipUnreadable, err.Error())
		}
		c.filed = filedTickets(string(log))
	}
	c.coverage.Complete = len(c.coverage.Skipped) == 0
	return c, nil
}

// find is the item whose ref is ref. The ref is only ever compared with what
// was read, never opened.
func (c *catalog) find(ref string) (knowledge.Artifact, error) {
	for _, a := range c.items {
		if refOf(c.root, a.Path) == ref {
			return a, nil
		}
	}
	for _, s := range c.coverage.Skipped {
		if s.Path == ref {
			return knowledge.Artifact{}, refuse(CodeItemUnreadable, "%s: %s", ref, s.Detail)
		}
	}
	return knowledge.Artifact{}, refuse(CodeNotFound, "no item at %s", ref)
}

func (c *catalog) item(a knowledge.Artifact) Item {
	it := Item{
		Ref: refOf(c.root, a.Path), Revision: a.Revision(), ID: a.ID, Type: a.Type, Scope: a.Scope,
		State: a.State, Status: a.Status, Title: a.Title, TicketType: optional(a.TicketType), ModifiedAt: a.Modified,
		Evidence: []Evidence{}, Sources: []Source{}, Tickets: []string{},
		Conflicts: []Link{}, ContradictedBy: []Link{}, ContradictsWarnings: append([]string{}, a.ContradictsWarnings...),
	}
	if !a.FirstNoticed.IsZero() {
		it.FirstNoticed = optional(a.FirstNoticed.Format(time.DateOnly))
	}
	for _, e := range a.Evidence {
		it.Evidence = append(it.Evidence, Evidence{Path: optional(e.Path), Line: optional(e.Line), Commit: optional(e.Commit), Note: optional(e.Note)})
	}
	for _, s := range a.Sources {
		if s.Ticket != "" && !slices.Contains(it.Tickets, s.Ticket) {
			it.Tickets = append(it.Tickets, s.Ticket)
		}
		if s.Ticket = ""; s != (knowledge.Source{}) {
			it.Sources = append(it.Sources, Source{Session: optional(s.Session), Project: optional(s.Project),
				Date: optional(s.Date), Role: optional(s.Role), Note: optional(s.Note)})
		}
	}
	if a.State == knowledge.StateFiled {
		it.FiledAs = optional(filedTicket(c.filed, a))
	}
	for _, id := range a.Conflicts {
		it.Conflicts = append(it.Conflicts, c.link(id, func(b knowledge.Artifact) bool { return b.Status == knowledge.StateValidated }))
	}
	for _, id := range a.ContradictedBy {
		it.ContradictedBy = append(it.ContradictedBy, c.link(id, func(b knowledge.Artifact) bool { return slices.Contains(b.Conflicts, a.ID) }))
	}
	return it
}

// link names every listed item carrying id that is the other side of a
// contradiction. Archived items are not linked, so they are never one.
func (c *catalog) link(id string, other func(knowledge.Artifact) bool) Link {
	l := Link{ID: id, Refs: []string{}}
	for _, b := range c.items {
		if b.ID == id && (b.State == knowledge.StateValidated || b.State == knowledge.StateCandidate) && other(b) {
			l.Refs = append(l.Refs, refOf(c.root, b.Path))
		}
	}
	return l
}

// optional is s, or null for a value that is not known.
func optional(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}
