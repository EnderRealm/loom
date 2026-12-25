// Package sessionreport is the machine-readable read of the sessions in
// summaries.db: List enumerates them for a set of projects and a time range,
// Load follows one to its tool usage, commits and time-ordered events. The
// contract both documents keep is docs/session-report.md.
//
// Nothing here measures or attributes on its own terms. A session's project is
// the namespace internal/synthesis resolves its checkout to, its runs are
// internal/runs' executions, its commits summaries.SessionsAndCommits', and
// cost stays with run-report and cost-report.
package sessionreport

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"

	_ "modernc.org/sqlite"

	"loom/internal/runs"
	"loom/internal/summaries"
)

// State values of a document.
const (
	StateOK = "ok"
	// StateEmpty: the store was read and no session matches.
	StateEmpty = "empty"
	// StateNotFound: the store was read and holds no such session.
	StateNotFound = "not_found"
	// StateUnavailable: the question could not be answered; Reason says why.
	StateUnavailable = "unavailable"
)

// Reason codes of an unavailable document.
const (
	ReasonStoreMissing    = "store_missing"
	ReasonStoreOutdated   = "store_outdated"
	ReasonStoreUnreadable = "store_unreadable"
	// ReasonProjectsUnreadable: tk's project configuration could not be read,
	// so no session can be attributed. Reading on would report every project
	// as having no sessions. One checkout failing is a CheckoutFailures count.
	ReasonProjectsUnreadable = "projects_unreadable"
)

// Limits on one page of either document.
const (
	DefaultLimit = 200
	MaxLimit     = 1000
)

// schemaVersion is the summaries.db schema these reads need: 12 is the one
// that files each Claude subagent transcript as a session of its own.
const schemaVersion = 12

// Reason is why a document is unavailable. Detail is also the command's stderr.
type Reason struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

func (r *Reason) Error() string { return r.Detail }

// Query selects the sessions List reports. No Projects means every session; a
// zero bound is unbounded.
type Query struct {
	Projects     []string
	Since, Until time.Time
	Limit        int
	Cursor       string
}

// Sessions is the list document. Sessions, Projects, Total and Coverage are
// null only when State is unavailable.
type Sessions struct {
	State      string         `json:"state"`
	Reason     *Reason        `json:"reason"`
	Since      *time.Time     `json:"since"`
	Until      *time.Time     `json:"until"`
	Projects   []ProjectCount `json:"projects"`
	Sessions   []Session      `json:"sessions"`
	Total      *int           `json:"total"`
	NextCursor *string        `json:"next_cursor"`
	Coverage   *Coverage      `json:"coverage"`
}

// ProjectCount is how many sessions a project has at all and in the range: a
// project with none at all is unknown to loom or misspelled.
type ProjectCount struct {
	Project         string `json:"project"`
	Sessions        int    `json:"sessions"`
	SessionsInRange int    `json:"sessions_in_range"`
}

// Sweep is when the summarizer last completed a pass. LastSweepAt is null when
// it never recorded one, or could not be read, which LastSweepError then says.
type Sweep struct {
	LastSweepAt    *time.Time `json:"last_sweep_at"`
	LastSweepError *string    `json:"last_sweep_error"`
}

// Coverage is what the list could not place.
type Coverage struct {
	Sweep
	CheckoutFailures
	// Untimed counts the selected projects' sessions with no parseable time.
	// A bounded range leaves them out.
	Untimed int `json:"untimed"`
	// Unattributed counts the sessions in the range, whatever the selection,
	// whose checkout resolves to no project.
	Unattributed int `json:"unattributed"`
}

// List reports the sessions q selects. An unavailable document comes back with
// its Reason as the error; a query that cannot be answered as asked, with no
// document.
func List(dbPath string, q Query) (*Sessions, error) {
	if err := checkLimit(q.Limit); err != nil {
		return nil, err
	}
	after, err := decodeCursor(sessionsScope, q.Cursor)
	if err != nil {
		return nil, err
	}
	doc := &Sessions{State: StateUnavailable, Since: timePtr(q.Since), Until: timePtr(q.Until)}
	if err := doc.fill(dbPath, q, after); err != nil {
		doc.Reason = reasonOf(err)
		return doc, doc.Reason
	}
	return doc, nil
}

func (doc *Sessions) fill(dbPath string, q Query, after *position) error {
	db, err := open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := loadSessions(db, nil)
	if err != nil {
		return err
	}
	// Side by side: each takes seconds over a large store, one in sqlite and
	// the other in git.
	var resolved checkouts
	var resolveErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		resolved, resolveErr = resolveCheckouts(rows)
	}()
	assoc, err := loadAssociations(db)
	<-done
	if err != nil {
		return err
	}
	if resolveErr != nil {
		return resolveErr
	}

	cov := Coverage{Sweep: readSweep(db), CheckoutFailures: resolved.CheckoutFailures}
	sessions := make([]Session, len(rows))
	for i, row := range rows {
		sessions[i] = newSession(row, resolved.projects[row.cwd], assoc)
	}
	names := slices.Clone(q.Projects)
	all := len(names) == 0
	if all {
		for _, s := range sessions {
			names = append(names, s.projects()...)
		}
		slices.Sort(names)
	}
	names = distinct(names)
	counts := make([]ProjectCount, len(names))
	for i, n := range names {
		counts[i].Project = n
	}

	selected := []Session{}
	for i, row := range rows {
		s := sessions[i]
		in := overlaps(row.start, row.end, q.Since, q.Until)
		if in && s.Project == nil {
			cov.Unattributed++
		}
		wanted, of := all, s.projects()
		for i := range counts {
			if !slices.Contains(of, counts[i].Project) {
				continue
			}
			wanted = true
			counts[i].Sessions++
			if in {
				counts[i].SessionsInRange++
			}
		}
		if !wanted {
			continue
		}
		if row.start.IsZero() && row.end.IsZero() {
			cov.Untimed++
		}
		if in {
			selected = append(selected, s)
		}
	}

	total := len(selected)
	selected, next, err := page(sessionsScope, selected, Session.position, after, q.Limit)
	if err != nil {
		return err
	}
	for i := range selected {
		selected[i].Transcript = readDelivery(selected[i].source)
	}
	doc.State = StateOK
	if total == 0 {
		doc.State = StateEmpty
	}
	doc.Projects, doc.Sessions, doc.Total, doc.NextCursor, doc.Coverage = counts, selected, &total, next, &cov
	return nil
}

// open opens dbPath read-only at a schema these reads understand. A database
// that is absent, too old or unreadable is told apart here because sqlite
// would report all three as a failed query.
func open(dbPath string) (*sql.DB, error) {
	if _, err := os.Stat(dbPath); errors.Is(err, fs.ErrNotExist) {
		return nil, &Reason{ReasonStoreMissing, fmt.Sprintf("summaries.db not found at %s — run `loom summarize`", dbPath)}
	} else if err != nil {
		return nil, err
	}
	// mode=ro keeps us out of the summarizer's way; it holds the only writer.
	dsn := "file:" + (&url.URL{Path: dbPath}).EscapedPath() + "?mode=ro&_pragma=busy_timeout(2000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	var recorded string
	if err := db.QueryRow(`SELECT value FROM schema_meta WHERE key = 'schema_version'`).Scan(&recorded); err != nil {
		db.Close()
		return nil, fmt.Errorf("read the schema version of %s: %w", dbPath, err)
	}
	v, err := strconv.Atoi(recorded)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("parse the schema version of %s: %w", dbPath, err)
	}
	if v < schemaVersion {
		db.Close()
		return nil, &Reason{ReasonStoreOutdated, fmt.Sprintf("summaries.db is at schema %d and predates subagent sessions (want %d) — run `loom summarize --rebuild`", v, schemaVersion)}
	}
	return db, nil
}

// reasonOf is err as an unavailable document carries it. Whatever names no
// reason of its own is a read of the store that failed.
func reasonOf(err error) *Reason {
	var r *Reason
	if errors.As(err, &r) {
		return r
	}
	return &Reason{ReasonStoreUnreadable, err.Error()}
}

func readSweep(db *sql.DB) Sweep {
	at, _, err := summaries.LastSweep(db)
	if err != nil {
		msg := err.Error()
		return Sweep{LastSweepError: &msg}
	}
	return Sweep{LastSweepAt: timePtr(at)}
}

func checkLimit(n int) error {
	if n < 1 || n > MaxLimit {
		return fmt.Errorf("--limit: %d is not between 1 and %d", n, MaxLimit)
	}
	return nil
}

// overlaps places an interval in [since, until). One bound missing reads as a
// point at the other, and an interval with neither fits only an unbounded
// range, the rule internal/runs applies to a run with no start.
func overlaps(start, end, since, until time.Time) bool {
	if since.IsZero() && until.IsZero() {
		return true
	}
	if start.IsZero() {
		start = end
	}
	if end.IsZero() {
		end = start
	}
	if start.IsZero() {
		return false
	}
	return !end.Before(since) && (until.IsZero() || start.Before(until))
}

// distinct is list without its repeats, in first-seen order.
func distinct(list []string) []string {
	seen := map[string]bool{}
	return slices.DeleteFunc(list, func(s string) bool {
		dup := seen[s]
		seen[s] = true
		return dup
	})
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func intPtr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func refPtr(agent, sessionID string) *runs.TranscriptRef {
	if sessionID == "" {
		return nil
	}
	return &runs.TranscriptRef{Agent: agent, SessionID: sessionID}
}
