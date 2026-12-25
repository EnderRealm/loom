package sessionreport

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"loom/internal/runs"
)

// ReportQuery selects one session and the span of its events to report.
type ReportQuery struct {
	Agent, SessionID string
	Since, Until     time.Time
	Limit            int
	Cursor           string
}

// Report is one session's document. The session, its tool usage and its
// commits are whole whatever the range; only Events is ranged and paged.
type Report struct {
	State       string          `json:"state"`
	Reason      *Reason         `json:"reason"`
	Since       *time.Time      `json:"since"`
	Until       *time.Time      `json:"until"`
	Session     *Session        `json:"session"`
	ToolUsage   []ToolUsage     `json:"tool_usage"`
	Events      []Event         `json:"events"`
	TotalEvents *int            `json:"total_events"`
	NextCursor  *string         `json:"next_cursor"`
	Coverage    *ReportCoverage `json:"coverage"`
}

// ReportCoverage is what the report could not place.
type ReportCoverage struct {
	Sweep
	CheckoutFailures
	// UntimedEvents counts the session's events with no parseable time. A
	// bounded range leaves them out.
	UntimedEvents int `json:"untimed_events"`
}

// ToolUsage is the session's calls of one kind. TotalMs sums the timed ones,
// and is null when none was.
type ToolUsage struct {
	Kind       string `json:"kind"`
	Calls      int    `json:"calls"`
	Errors     int    `json:"errors"`
	TimedCalls int    `json:"timed_calls"`
	TotalMs    *int64 `json:"total_ms"`
}

// unknownToolKind keys calls recorded with no kind, as cost-report does.
const unknownToolKind = "unknown"

// Event types, in the order they sort at one instant.
const (
	EventTurn       = "turn"
	EventToolCall   = "tool_call"
	EventSubagent   = "subagent"
	EventError      = "error"
	EventCommit     = "commit"
	EventCompaction = "compaction"
)

var eventRank = map[string]int{
	EventTurn: 0, EventToolCall: 1, EventSubagent: 2, EventError: 3, EventCommit: 4, EventCompaction: 5,
}

// Event is one thing the session did. The member named by Type holds what is
// particular to it. An error carries only its source, since its message is
// often tool output, and a compaction nothing: no parser measures the tokens
// around one, and the zeros stored for them would read as measured.
type Event struct {
	ID         string     `json:"id"`
	Type       string     `json:"type"`
	At         *time.Time `json:"at"`
	DurationMs *int64     `json:"duration_ms"`
	TurnIdx    *int64     `json:"turn_idx"`

	Turn     *TurnEvent     `json:"turn,omitempty"`
	ToolCall *ToolCallEvent `json:"tool_call,omitempty"`
	Subagent *SubagentEvent `json:"subagent,omitempty"`
	Error    *ErrorEvent    `json:"error,omitempty"`
	Commit   *Commit        `json:"commit,omitempty"`

	seq int
}

type TurnEvent struct {
	Model            *string `json:"model"`
	Effort           *string `json:"effort"`
	StopReason       *string `json:"stop_reason"`
	CompletionStatus *string `json:"completion_status"`
	Tokens           *Tokens `json:"tokens"`
}

// ToolCallEvent carries the call's key argument as the transcript stated it,
// and never its result. Child is the session a dispatching call names.
type ToolCallEvent struct {
	CallID   *string             `json:"call_id"`
	Kind     string              `json:"kind"`
	Name     string              `json:"name"`
	KeyArg   *string             `json:"key_arg"`
	ExitCode *int64              `json:"exit_code"`
	IsError  bool                `json:"is_error"`
	Child    *runs.TranscriptRef `json:"child"`
}

// SubagentEvent is one dispatch, over the span of its own transcript. CallID is
// the dispatching tool call's.
type SubagentEvent struct {
	CallID    *string             `json:"call_id"`
	AgentType *string             `json:"agent_type"`
	Child     *runs.TranscriptRef `json:"child"`
}

type ErrorEvent struct {
	Source string `json:"source"`
}

func (e Event) position() position {
	p := position{Rank: eventRank[e.Type], Seq: e.seq, ID: e.ID}
	if e.At != nil {
		p.At = *e.At
	}
	return p
}

// span is the event's interval, for overlaps. An unmeasured one is a point.
func (e Event) span() (start, end time.Time) {
	if e.At == nil {
		return
	}
	start, end = *e.At, *e.At
	if e.DurationMs != nil {
		end = start.Add(time.Duration(*e.DurationMs) * time.Millisecond)
	}
	return start, end
}

// Load reports one session, on List's terms for errors. A session the store
// does not hold is a document too, in StateNotFound.
func Load(dbPath string, q ReportQuery) (*Report, error) {
	if err := checkLimit(q.Limit); err != nil {
		return nil, err
	}
	ref := runs.TranscriptRef{Agent: q.Agent, SessionID: q.SessionID}
	after, err := decodeCursor(eventsScope(ref), q.Cursor)
	if err != nil {
		return nil, err
	}
	doc := &Report{State: StateUnavailable, Since: timePtr(q.Since), Until: timePtr(q.Until)}
	if err := doc.fill(dbPath, ref, q, after); err != nil {
		doc.Reason = reasonOf(err)
		return doc, doc.Reason
	}
	if doc.State == StateNotFound {
		return doc, fmt.Errorf("session not found: %s/%s", q.Agent, q.SessionID)
	}
	return doc, nil
}

func (doc *Report) fill(dbPath string, ref runs.TranscriptRef, q ReportQuery, after *position) error {
	db, err := open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	cov := &ReportCoverage{Sweep: readSweep(db)}
	rows, err := loadSessions(db, &ref)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		doc.State, doc.Coverage = StateNotFound, cov
		return nil
	}
	assoc, err := loadAssociations(db)
	if err != nil {
		return err
	}
	resolved, err := resolveCheckouts(rows)
	if err != nil {
		return err
	}
	cov.CheckoutFailures = resolved.CheckoutFailures
	session := newSession(rows[0], resolved.projects[rows[0].cwd], assoc)
	events, err := loadEvents(db, ref, session.Commits)
	if err != nil {
		return err
	}
	usage := toolUsage(events)

	events = slices.DeleteFunc(events, func(e Event) bool {
		if e.At == nil {
			cov.UntimedEvents++
		}
		start, end := e.span()
		return !overlaps(start, end, q.Since, q.Until)
	})
	total := len(events)
	events, next, err := page(eventsScope(ref), events, Event.position, after, q.Limit)
	if err != nil {
		return err
	}
	session.Transcript = readDelivery(session.source)
	doc.State, doc.Session, doc.ToolUsage, doc.Coverage = StateOK, &session, usage, cov
	doc.Events, doc.TotalEvents, doc.NextCursor = events, &total, next
	return nil
}

func toolUsage(events []Event) []ToolUsage {
	out := []ToolUsage{}
	index := map[string]int{}
	for _, e := range events {
		if e.ToolCall == nil {
			continue
		}
		i, ok := index[e.ToolCall.Kind]
		if !ok {
			i = len(out)
			index[e.ToolCall.Kind] = i
			out = append(out, ToolUsage{Kind: e.ToolCall.Kind})
		}
		u := &out[i]
		u.Calls++
		if e.ToolCall.IsError {
			u.Errors++
		}
		if e.DurationMs != nil {
			u.TimedCalls++
			if u.TotalMs == nil {
				u.TotalMs = new(int64)
			}
			*u.TotalMs += *e.DurationMs
		}
	}
	slices.SortFunc(out, func(a, b ToolUsage) int {
		if a.Calls != b.Calls {
			return b.Calls - a.Calls
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	return out
}

// loadEvents reads every event of the session the tables carry, unordered.
func loadEvents(db *sql.DB, ref runs.TranscriptRef, commits []Commit) ([]Event, error) {
	events := []Event{}
	for _, load := range []func(*sql.DB, runs.TranscriptRef) ([]Event, error){
		loadTurns, loadToolCalls, loadSubagents, loadErrors, loadCompactions,
	} {
		loaded, err := load(db, ref)
		if err != nil {
			return nil, err
		}
		events = append(events, loaded...)
	}
	for _, c := range commits {
		events = append(events, Event{ID: EventCommit + ":" + c.Hash, Type: EventCommit, At: c.CommittedAt, Commit: &c})
	}
	return events, nil
}

// queryEvents runs one table's query over ref and scans each row through scan.
func queryEvents(db *sql.DB, ref runs.TranscriptRef, query string, scan func(*sql.Rows) (Event, error)) ([]Event, error) {
	rows, err := db.Query(query, ref.Agent, ref.SessionID)
	if err != nil {
		return nil, fmt.Errorf("query session events: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func newEvent(kind string, seq int, at sql.NullString, turnIdx sql.NullInt64) Event {
	return Event{
		ID: fmt.Sprintf("%s:%d", kind, seq), Type: kind, seq: seq,
		At: timePtr(parseTime(at.String)), TurnIdx: nonNegative(turnIdx),
	}
}

// nonNegative is n, or nil for NULL and for the negative the parsers store
// where they mean none.
func nonNegative(n sql.NullInt64) *int64 {
	if n.Int64 < 0 {
		return nil
	}
	return intPtr(n)
}

func loadTurns(db *sql.DB, ref runs.TranscriptRef) ([]Event, error) {
	return queryEvents(db, ref, `
		SELECT idx, started_at, ended_at, model, effort, stop_reason, completion_status,
		       input_tokens, output_tokens, cache_read_tokens
		FROM turns WHERE agent = ? AND session_id = ?`,
		func(rows *sql.Rows) (Event, error) {
			var (
				idx                               int
				start, end                        sql.NullString
				model, effort, stop, completion   sql.NullString
				inputTok, outputTok, cacheReadTok sql.NullInt64
			)
			if err := rows.Scan(&idx, &start, &end, &model, &effort, &stop, &completion,
				&inputTok, &outputTok, &cacheReadTok); err != nil {
				return Event{}, err
			}
			e := newEvent(EventTurn, idx, start, sql.NullInt64{Int64: int64(idx), Valid: true})
			if ended := parseTime(end.String); e.At != nil && !ended.IsZero() {
				ms := ended.Sub(*e.At).Milliseconds()
				e.DurationMs = &ms
			}
			e.Turn = &TurnEvent{
				Model: strPtr(model.String), Effort: strPtr(effort.String),
				StopReason: strPtr(stop.String), CompletionStatus: strPtr(completion.String),
			}
			if inputTok.Valid {
				e.Turn.Tokens = &Tokens{Input: inputTok.Int64, Output: outputTok.Int64, CacheRead: cacheReadTok.Int64}
			}
			return e, nil
		})
}

func loadToolCalls(db *sql.DB, ref runs.TranscriptRef) ([]Event, error) {
	return queryEvents(db, ref, `
		SELECT seq, turn_idx, started_at, duration_ms, call_id, tool_kind, tool_name,
		       key_arg, exit_code, is_error, child_session_id
		FROM tool_calls WHERE agent = ? AND session_id = ?`,
		func(rows *sql.Rows) (Event, error) {
			var (
				seq                               int
				turnIdx, duration, exit           sql.NullInt64
				at, callID, kind, name, arg, chld sql.NullString
				isError                           sql.NullBool
			)
			if err := rows.Scan(&seq, &turnIdx, &at, &duration, &callID, &kind, &name,
				&arg, &exit, &isError, &chld); err != nil {
				return Event{}, err
			}
			e := newEvent(EventToolCall, seq, at, turnIdx)
			e.DurationMs = nonNegative(duration)
			e.ToolCall = &ToolCallEvent{
				CallID: strPtr(callID.String), Kind: kind.String, Name: name.String, KeyArg: strPtr(arg.String),
				ExitCode: intPtr(exit), IsError: isError.Bool, Child: refPtr(ref.Agent, chld.String),
			}
			if e.ToolCall.Kind == "" {
				e.ToolCall.Kind = unknownToolKind
			}
			return e, nil
		})
}

func loadSubagents(db *sql.DB, ref runs.TranscriptRef) ([]Event, error) {
	return queryEvents(db, ref, `
		SELECT seq, parent_turn_idx, started_at, duration_ms, tool_use_id, agent_type, child_session_id
		FROM subagents WHERE agent = ? AND session_id = ?`,
		func(rows *sql.Rows) (Event, error) {
			var (
				seq                         int
				turnIdx, duration           sql.NullInt64
				at, callID, agentType, chld sql.NullString
			)
			if err := rows.Scan(&seq, &turnIdx, &at, &duration, &callID, &agentType, &chld); err != nil {
				return Event{}, err
			}
			e := newEvent(EventSubagent, seq, at, turnIdx)
			e.DurationMs = nonNegative(duration)
			e.Subagent = &SubagentEvent{
				CallID: strPtr(callID.String), AgentType: strPtr(agentType.String), Child: refPtr(ref.Agent, chld.String),
			}
			return e, nil
		})
}

func loadErrors(db *sql.DB, ref runs.TranscriptRef) ([]Event, error) {
	return queryEvents(db, ref, `
		SELECT seq, turn_idx, ts, source FROM errors WHERE agent = ? AND session_id = ?`,
		func(rows *sql.Rows) (Event, error) {
			var (
				seq        int
				turnIdx    sql.NullInt64
				at, source sql.NullString
			)
			if err := rows.Scan(&seq, &turnIdx, &at, &source); err != nil {
				return Event{}, err
			}
			e := newEvent(EventError, seq, at, turnIdx)
			e.Error = &ErrorEvent{Source: source.String}
			return e, nil
		})
}

func loadCompactions(db *sql.DB, ref runs.TranscriptRef) ([]Event, error) {
	return queryEvents(db, ref, `
		SELECT seq, ts FROM compactions WHERE agent = ? AND session_id = ?`,
		func(rows *sql.Rows) (Event, error) {
			var (
				seq int
				at  sql.NullString
			)
			if err := rows.Scan(&seq, &at); err != nil {
				return Event{}, err
			}
			return newEvent(EventCompaction, seq, at, sql.NullInt64{}), nil
		})
}
