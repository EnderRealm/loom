// Package review is the one implementation of the decisions a person takes on
// the knowledge store's items: validate, reject, restore, edit, copy to
// universal and file as a ticket. The TUI's gestures and the `loom knowledge`
// review commands both run on it. The rules are docs/candidate-review.md, the
// commands' contract docs/knowledge-review.md.
//
// Every action re-reads the item inside the unit of work that writes it and
// refuses one whose file is no longer the one the person saw, and every action
// is a method of a Reviewer, which holds the store's one review lock: two
// processes cannot both act on what each of them checked.
package review

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"loom/internal/knowledge"
	"loom/internal/knowledge/store"
)

// LockWait is how long a caller that may block waits for a review in progress
// elsewhere. A filing holds the lock over a tk read, a tk write, a commit and a
// push, normally a few seconds.
const LockWait = 30 * time.Second

// Reviewer performs review actions on one store under its review lock.
type Reviewer struct {
	root string
	dir  *os.File
}

// Open takes the review lock of the store at knowledge.Root(), waiting up to
// wait for another holder; past it the refusal is CodeBusy. The lock is an
// flock on the store directory itself, so it follows the store rather than the
// caller's LOOM_HOME, leaves no file in the tree, and is released by the kernel
// when the holder dies.
func Open(wait time.Duration) (*Reviewer, error) {
	root := knowledge.Root()
	dir, err := store.Flock(root, wait)
	if errors.Is(err, store.ErrLocked) {
		return nil, refuse(CodeBusy, "another review is in progress — try again")
	}
	if err != nil {
		return nil, storeReason(err)
	}
	return &Reviewer{root: root, dir: dir}, nil
}

// Close releases the lock. A Commit an action returned may run after it.
func (r *Reviewer) Close() { r.dir.Close() }

func (r *Reviewer) logPath() string { return filepath.Join(r.root, logName) }

// logName is the store's append-only record of decisions.
const logName = "log.md"

// Reason is why an action or a document came back short. Detail is what the
// TUI's status line shows and the commands print on stderr.
type Reason struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

func (r *Reason) Error() string { return r.Detail }

// Reason codes. All but the last group are refusals: nothing was written.
const (
	CodeStale             = "stale"
	CodeBusy              = "busy"
	CodeNotApplicable     = "not_applicable"
	CodeOccupied          = "destination_exists"
	CodeScopeMismatch     = "scope_mismatch"
	CodeUnsafeID          = "unsafe_id"
	CodeNoFrontmatter     = "no_frontmatter"
	CodeStatusChange      = "status_change"
	CodeNoChange          = "no_change"
	CodeNotFileable       = "not_fileable"
	CodeDuplicatesChanged = "duplicates_changed"
	CodeTicketNotFound    = "ticket_not_found"

	CodeNotFound           = "not_found"
	CodeStoreMissing       = "store_missing"
	CodeStoreUnreadable    = "store_unreadable"
	CodeItemUnreadable     = "item_unreadable"
	CodeTicketsUnavailable = "tickets_unavailable"

	CodeWriteFailed       = "write_failed"
	CodeTicketWriteFailed = "ticket_write_failed"
	CodeNotArchived       = "not_archived"
	CodeNotRemoved        = "candidate_not_removed"
)

func refuse(code, format string, args ...any) error {
	return &Reason{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// CodeOf is the reason code err carries, "" when it carries none.
func CodeOf(err error) string {
	var r *Reason
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}

func storeReason(err error) error {
	code := CodeStoreUnreadable
	if errors.Is(err, fs.ErrNotExist) {
		code = CodeStoreMissing
	}
	return refuse(code, "knowledge store: %v", err)
}

// isCandidate reports an item awaiting review. Both halves are checked: the
// frontmatter of a rejected file still says candidate, and a candidate's may
// say something else.
func isCandidate(a knowledge.Artifact) bool {
	return a.State == knowledge.StateCandidate && a.Status == "candidate"
}

// Unchanged refuses an item whose file is no longer the one a was loaded from.
func Unchanged(a knowledge.Artifact) error { return unchanged(os.ReadFile, a) }

// unchanged is Unchanged through the reader the caller writes with, so that an
// action's own check is made inside its unit of work.
func unchanged(read func(string) ([]byte, error), a knowledge.Artifact) error {
	body, err := read(a.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse(CodeStale, "%s is gone: moved or removed since it was read", filepath.Base(a.Path))
	}
	if err != nil {
		return err
	}
	if knowledge.RevisionOf(body) != a.Revision() {
		return refuse(CodeStale, "%s has changed since it was read", filepath.Base(a.Path))
	}
	return nil
}

func unoccupied(dest string) error {
	if _, err := os.Stat(dest); err == nil {
		return refuse(CodeOccupied, "%s already exists", store.ShortenPath(dest))
	}
	return nil
}

// Subject is the one-line commit subject for a gesture — promote, reject,
// edit — naming the artifact's type, scope and id so the history reads as the
// review decisions it records.
func Subject(gesture string, a knowledge.Artifact) string {
	return gesture + " " + a.Type + " " + a.Scope + "/" + a.ID
}
