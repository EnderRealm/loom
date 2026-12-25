package review

import (
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"loom/internal/knowledge"
	"loom/internal/knowledge/store"
)

// Reject moves a candidate into the _rejected/ archive, preserving its
// contents and timestamped filename and commits the archive together with the
// log.md entry that records the decision — the archive is the store's only
// corpus of what was judged wrong, so it belongs in history rather than in
// untracked working-tree state. The record is still the log.md entry alone and
// stays independent of the archive, which is passed as droppable: a store that
// gitignores the archive gets its record anyway. The commit is deferred like
// promote's: the archive move has landed when it returns, and the returned
// Commit performs the record and yields the reason it did not land or was not
// published. Returns the destination path and that Commit, which is nil only
// alongside an error.
func (r *Reviewer) Reject(a knowledge.Artifact) (string, store.Commit, error) {
	if !isCandidate(a) {
		return "", nil, refuse(CodeNotApplicable, "not a candidate")
	}
	dest := filepath.Join(r.root, "_candidates", "_rejected", knowledge.TypeDir(a.Type), a.Scope, filepath.Base(a.Path))
	if err := unoccupied(dest); err != nil {
		return "", nil, err
	}
	// The source stays in the pathspec — its removal is a real change to the
	// candidates tree — and the store drops it when it was never tracked. The
	// archive is declared droppable: an ignored one leaves the pathspec instead
	// of sinking the record, which is what keeps the decision independent of
	// the archive's storage policy. The pathspec is file-granular, so a log.md
	// entry nobody has committed is absorbed into this commit. Every writer of
	// that file commits its own entry now, so what is left pending is an entry
	// whose commit failed, which this then carries. Accepted: every writer
	// shares one append-only file, and keeping the decision in log.md rather
	// than in the archived file is what makes it durable.
	archived := false
	commit, err := store.ApplyDeferred(r.root, Subject("reject", a), func(tx *store.Tx) error {
		if err := unchanged(tx.ReadFile, a); err != nil {
			return err
		}
		if err := tx.Rename(a.Path, dest); err != nil {
			return err
		}
		archived = true
		tx.Droppable(dest)
		return tx.Append(r.logPath(), decisionLogEntry(rejectLogFormat, a))
	})
	if err != nil {
		// As with promote: once the file has moved, a failed record surfaces as
		// a warning instead of undoing the archive. Only a failure before the
		// move — the store has no log.md to append the decision to is the one
		// after it — leaves the gesture itself unlanded.
		if !archived {
			return "", nil, err
		}
		return dest, withReason(commit, store.ShortReason(err)), nil
	}
	return dest, commit, nil
}

// Restore moves a rejected item back among the candidates it was rejected
// from, contents and filename preserved, and records that in log.md as the
// rejection was: the log would otherwise still read as the item's last
// decision. It never overwrites a candidate that has taken the place since.
// Returns the destination path and the deferred Commit, as Reject does.
func (r *Reviewer) Restore(a knowledge.Artifact) (string, store.Commit, error) {
	if a.State != knowledge.StateRejected {
		return "", nil, refuse(CodeNotApplicable, "not a rejected item")
	}
	dest := filepath.Join(r.root, "_candidates", knowledge.TypeDir(a.Type), a.Scope, filepath.Base(a.Path))
	if err := unoccupied(dest); err != nil {
		return "", nil, err
	}
	restored := false
	commit, err := store.ApplyDeferred(r.root, Subject("restore", a), func(tx *store.Tx) error {
		if err := unchanged(tx.ReadFile, a); err != nil {
			return err
		}
		if err := tx.Rename(a.Path, dest); err != nil {
			return err
		}
		restored = true
		return tx.Append(r.logPath(), decisionLogEntry(restoreLogFormat, a))
	})
	if err != nil {
		if !restored {
			return "", nil, err
		}
		return dest, withReason(commit, store.ShortReason(err)), nil
	}
	return dest, commit, nil
}

// withReason overrides a deferred commit's record reason while keeping the rest
// of the store's own outcome: the part of a gesture that landed is still
// committed and pushed, and a commit that landed unpublished has to reach the
// status line too. The wrapper is deferred like the commit it wraps, since that
// outcome is not known until it runs.
func withReason(commit store.Commit, reason string) store.Commit {
	return func() store.Warn {
		w := commit()
		w.NotCommitted = reason
		return w
	}
}

// The store's log.md conventions for a reject decision and for its reversal.
const (
	rejectLogFormat  = "## [%s] reject %s | %s | %s candidate %s archived"
	restoreLogFormat = "## [%s] restore %s | %s | %s candidate %s restored"
)

// Per-field rune bounds for a decision's log entry. Bounding each field before
// composition is what keeps truncation per-field: a bound on the composed line
// alone would cut the tail, and the tail is the scope, the type and the
// basename.
const (
	logFieldIDMax    = 50
	logFieldScopeMax = 20
	logFieldTypeMax  = 12
)

// logFieldBaseMax is the basename's bound under one format. It is derived
// rather than chosen — from the format's own scaffolding, the date plus the
// literal text around the four fields — so the worst-case entry, every field at
// its bound, still fits store.MessageMax however the other three or the format
// change.
func logFieldBaseMax(format string) int {
	fixed := len([]rune(fmt.Sprintf(format, "2006-01-02", "", "", "", "")))
	return store.MessageMax - fixed - logFieldIDMax - logFieldScopeMax - logFieldTypeMax
}

// logFieldDisallowed matches every rune outside the store's own name grammar
// (SCHEMA.md § "Scope = project"), which every legitimate id, scope, type and
// candidate filename already satisfies.
var logFieldDisallowed = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// logFieldRunes allow-lists one interpolated field of a log.md entry. An
// allow-list because log.md is rendered markdown — the store is also an Obsidian
// vault — and a denylist of markdown and HTML constructs never closes: one
// unterminated HTML comment from a frontmatter id hides every entry below
// it, and an injected " | " misstates the entry's own field boundaries.
// Disallowed runes become "?" rather than vanishing, so a rewritten field still
// reads as an honest record of an odd value instead of a well-formed one.
func logFieldRunes(s string) []rune {
	return []rune(logFieldDisallowed.ReplaceAllString(s, "?"))
}

// logField bounds a field by runes, cutting the tail — the shape that suits a
// value whose distinguishing part comes first.
func logField(s string, max int) string {
	field := logFieldRunes(s)
	if len(field) <= max {
		return string(field)
	}
	return string(field[:max-1]) + "…"
}

// logFieldTail bounds a field by runes, cutting the head. Used for the candidate
// basename, which is "<id>--YYYYMMDD-HHMMSS.md": the id already has its own
// field, so the timestamp suffix is the basename's whole marginal value, and a
// tail cut would drop exactly the discriminator the basename is in the entry for.
func logFieldTail(s string, max int) string {
	field := logFieldRunes(s)
	if len(field) <= max {
		return string(field)
	}
	return "…" + string(field[len(field)-(max-1):])
}

// decisionLogEntry renders a reject or a restore in the store's log.md convention:
// one "## [YYYY-MM-DD] <verb> <subject> | <scope> | <summary>" entry per event.
// The basename is load-bearing — candidates can be siblings sharing one id, so
// id and scope alone don't say which candidate was decided on. Fields are
// sanitized and bounded before composition; store.SanitizeRecord then backstops
// the composed line, as it does the commit subject.
func decisionLogEntry(format string, a knowledge.Artifact) string {
	entry := fmt.Sprintf(format,
		time.Now().Format("2006-01-02"),
		logField(a.ID, logFieldIDMax),
		logField(a.Scope, logFieldScopeMax),
		logField(a.Type, logFieldTypeMax),
		logFieldTail(filepath.Base(a.Path), logFieldBaseMax(format)))
	return "\n" + store.SanitizeRecord(entry) + "\n"
}
