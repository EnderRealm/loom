package sessionreport

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EnderRealm/ticket/v8/pkg/ticket"

	"loom/internal/config"
	"loom/internal/runs"
	"loom/internal/summaries"
	"loom/internal/synthesis"
)

// Session is one session, the same in the list and in its own report. Agent
// and SessionID together are its identity, the pair run-report prints as a
// transcript. A null is a value the transcript did not carry or loom could not
// settle, never a zero.
type Session struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	// Parent is the session that dispatched this one, null for one someone
	// started.
	Parent     *runs.TranscriptRef `json:"parent"`
	Project    *string             `json:"project"`
	Cwd        *string             `json:"cwd"`
	Start      *time.Time          `json:"start"`
	End        *time.Time          `json:"end"`
	DurationMs *int64              `json:"duration_ms"`
	Title      *string             `json:"title"`
	Model      *string             `json:"model"`
	Turns      int                 `json:"turns"`
	ToolCalls  int                 `json:"tool_calls"`
	Errors     int                 `json:"errors"`
	Compacted  bool                `json:"compacted"`
	// Tokens is null when the runtime recorded no usage.
	Tokens     *Tokens     `json:"tokens"`
	Runs       []RunRef    `json:"runs"`
	Tickets    []TicketRef `json:"tickets"`
	Commits    []Commit    `json:"commits"`
	Transcript Delivery    `json:"transcript_delivery"`

	source source
}

// Tokens are a session's or a turn's counters under its runtime's own cache
// semantics: a Codex input includes its cache reads, a Claude input does not.
type Tokens struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	CacheRead int64 `json:"cache_read"`
}

// RunRef is one execution whose transcript is this session, or, with no
// ExecutionID, a run naming the session while none of its executions do.
type RunRef struct {
	RunID           string  `json:"run_id"`
	Ticket          *string `json:"ticket"`
	Origin          string  `json:"origin"`
	ExecutionID     *string `json:"execution_id"`
	Kind            *string `json:"kind"`
	Stage           *string `json:"stage"`
	StageOccurrence *int    `json:"stage_occurrence"`
	Lens            *string `json:"lens"`
	Round           *int    `json:"round"`
	Attempt         *int    `json:"attempt"`
	StartedAt       *string `json:"started_at"`
	EndedAt         *string `json:"ended_at"`
	Outcome         *string `json:"outcome"`
	// TranscriptBasis is how the execution came by this session, in
	// internal/runs' terms.
	TranscriptBasis string `json:"transcript_basis"`
	// Unresolved: the run lists the execution but could not place it in its
	// tree.
	Unresolved bool `json:"unresolved"`

	// attributed is false for an unresolved execution no record declared,
	// which run-report leaves uncounted: it may belong to another run.
	attributed bool
}

// Basis values of a TicketRef.
const (
	BasisRun    = "run"
	BasisCommit = "commit"
)

// TicketRef is one qualified ticket id and what ties the session to it.
type TicketRef struct {
	ID    string   `json:"id"`
	Basis []string `json:"basis"`
}

// Commit is one commit the session landed. CommittedAt is null when the call
// that made it carried no time. Ticket is null for a commit whose subject
// carries no marker, or one naming no project.
type Commit struct {
	Hash        string     `json:"hash"`
	Subject     string     `json:"subject"`
	Branch      *string    `json:"branch"`
	CommittedAt *time.Time `json:"committed_at"`
	Ticket      *string    `json:"ticket"`
}

// projects is what List selects the session by: the one its checkout resolves
// to, and those whose tickets a run or commit marker ties it to. The second
// reaches a session whose checkout is gone, as a Weft attempt's worktree and a
// routed lens' throwaway directory soon are; project_state takes a commit's
// marker over its session's checkout for the same reason.
func (s Session) projects() []string {
	var out []string
	if s.Project != nil {
		out = append(out, *s.Project)
	}
	for _, t := range s.Tickets {
		ns, _ := ticket.ParseNamespacedID(t.ID)
		out = append(out, ns)
	}
	return out
}

// position orders the list by start, a session with none by its end.
func (s Session) position() position {
	p := position{Agent: s.Agent, ID: s.SessionID}
	switch {
	case s.Start != nil:
		p.At = *s.Start
	case s.End != nil:
		p.At = *s.End
	}
	return p
}

type sessionRow struct {
	ref                      runs.TranscriptRef
	parent, cwd              string
	title, model             string
	start, end               time.Time
	turns, toolCalls, errors int
	compacted                bool
	tokens                   *Tokens
	source                   source
}

// loadSessions reads every session, or the one ref names.
func loadSessions(db *sql.DB, ref *runs.TranscriptRef) ([]sessionRow, error) {
	query := `
		SELECT agent, session_id, parent_session_id, COALESCE(NULLIF(cwd_raw, ''), cwd),
		       custom_title, model, start_time, end_time,
		       turn_count, tool_call_count, error_count, compacted,
		       usage_known, input_tokens, output_tokens, cache_read_tokens,
		       source_path, source_size, source_mtime, summarized_at
		FROM sessions`
	var args []any
	if ref != nil {
		query += ` WHERE agent = ? AND session_id = ?`
		args = append(args, ref.Agent, ref.SessionID)
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()
	var out []sessionRow
	for rows.Next() {
		var (
			r                                     sessionRow
			parent, cwd, title, model, start, end sql.NullString
			path, mtime, summarizedAt             sql.NullString
			turns, toolCalls, errs, size          sql.NullInt64
			input, output, cacheRead              sql.NullInt64
			compacted, usageKnown                 sql.NullBool
		)
		if err := rows.Scan(&r.ref.Agent, &r.ref.SessionID, &parent, &cwd,
			&title, &model, &start, &end,
			&turns, &toolCalls, &errs, &compacted,
			&usageKnown, &input, &output, &cacheRead,
			&path, &size, &mtime, &summarizedAt); err != nil {
			return nil, err
		}
		r.parent, r.cwd, r.title, r.model = parent.String, cwd.String, title.String, model.String
		r.start, r.end = parseTime(start.String), parseTime(end.String)
		r.turns, r.toolCalls, r.errors = int(turns.Int64), int(toolCalls.Int64), int(errs.Int64)
		r.compacted = compacted.Bool
		if usageKnown.Bool {
			r.tokens = &Tokens{Input: input.Int64, Output: output.Int64, CacheRead: cacheRead.Int64}
		}
		r.source = source{path: path.String, size: size.Int64, mtime: parseTime(mtime.String), summarizedAt: parseTime(summarizedAt.String)}
		out = append(out, r)
	}
	return out, rows.Err()
}

func newSession(r sessionRow, project string, assoc associations) Session {
	s := Session{
		Agent:     r.ref.Agent,
		SessionID: r.ref.SessionID,
		Parent:    refPtr(r.ref.Agent, r.parent),
		Project:   strPtr(project),
		Cwd:       strPtr(r.cwd),
		Start:     timePtr(r.start),
		End:       timePtr(r.end),
		Title:     strPtr(r.title),
		Model:     strPtr(r.model),
		Turns:     r.turns,
		ToolCalls: r.toolCalls,
		Errors:    r.errors,
		Compacted: r.compacted,
		Tokens:    r.tokens,
		Runs:      append([]RunRef{}, assoc.runs[r.ref]...),
		Tickets:   []TicketRef{},
		Commits:   append([]Commit{}, assoc.commits[r.ref]...),
		source:    r.source,
	}
	if s.Start != nil && s.End != nil {
		ms := r.end.Sub(r.start).Milliseconds()
		s.DurationMs = &ms
	}
	for _, run := range s.Runs {
		if run.attributed && run.Ticket != nil && Qualified(*run.Ticket) {
			s.addTicket(*run.Ticket, BasisRun)
		}
	}
	for _, c := range s.Commits {
		if c.Ticket != nil {
			s.addTicket(*c.Ticket, BasisCommit)
		}
	}
	return s
}

func (s *Session) addTicket(id, basis string) {
	for i := range s.Tickets {
		if t := &s.Tickets[i]; t.ID == id {
			if !slices.Contains(t.Basis, basis) {
				t.Basis = append(t.Basis, basis)
			}
			return
		}
	}
	s.Tickets = append(s.Tickets, TicketRef{ID: id, Basis: []string{basis}})
}

// Qualified reports whether id names its project as well as its ticket.
// Exported for internal/ticketreport, which reads the same stated tickets.
func Qualified(id string) bool {
	ns, bare := ticket.ParseNamespacedID(id)
	return ns != "" && bare != "" && !strings.ContainsAny(id, " \t\n")
}

// associations is every run reference and commit in the store, by session.
type associations struct {
	runs    map[runs.TranscriptRef][]RunRef
	commits map[runs.TranscriptRef][]Commit
}

// loadAssociations reads the runs unbounded: a run may have started before the
// range a session overlaps.
func loadAssociations(db *sql.DB) (associations, error) {
	a := associations{runs: map[runs.TranscriptRef][]RunRef{}, commits: map[runs.TranscriptRef][]Commit{}}
	list, err := runs.List(db, time.Time{}, time.Time{})
	if err != nil {
		return a, err
	}
	undeclared, err := runs.ListUndeclared(db)
	if err != nil {
		return a, err
	}
	list = append(list, undeclared...)
	for i := range list {
		a.addRun(&list[i])
	}
	_, commits, err := summaries.SessionsAndCommits(db)
	if err != nil {
		return a, err
	}
	seen := map[string]bool{}
	// Measured times first, so that of two records of one commit the timed one
	// is kept and an untimed commit goes last.
	for _, inferred := range []bool{false, true} {
		for _, c := range commits {
			// A retried commit command prints the same commit again.
			key := summaries.SessionKey(c.Agent, c.SessionID) + "\x00" + c.Hash
			if c.TimeInferred != inferred || seen[key] {
				continue
			}
			seen[key] = true
			out := Commit{Hash: c.Hash, Subject: c.Subject, Branch: strPtr(c.Branch)}
			if !inferred {
				out.CommittedAt = timePtr(c.CommittedAt)
			}
			if Qualified(c.TicketID) {
				out.Ticket = &c.TicketID
			}
			ref := runs.TranscriptRef{Agent: c.Agent, SessionID: c.SessionID}
			a.commits[ref] = append(a.commits[ref], out)
		}
	}
	return a, nil
}

func (a associations) addRun(run *runs.Run) {
	named := false
	var walk func(n *runs.Node, unresolved bool)
	walk = func(n *runs.Node, unresolved bool) {
		if n.Transcript != nil {
			basis := runs.BasisTranscript
			switch {
			case n == run.Root && run.TranscriptBasis != "":
				basis = run.TranscriptBasis
			case n.Source != nil:
				basis = runs.BasisDeclared
			}
			named = named || run.Transcript != nil && *n.Transcript == *run.Transcript
			a.runs[*n.Transcript] = append(a.runs[*n.Transcript], RunRef{
				RunID: run.RunID, Ticket: strPtr(run.Ticket), Origin: run.Origin,
				ExecutionID: strPtr(n.ExecutionID), Kind: strPtr(n.Kind),
				Stage: strPtr(n.Stage), StageOccurrence: n.StageOccurrence,
				Lens: strPtr(n.Lens), Round: n.Round, Attempt: n.Attempt,
				StartedAt: strPtr(n.StartedAt), EndedAt: strPtr(n.EndedAt), Outcome: strPtr(n.Outcome),
				TranscriptBasis: basis, Unresolved: unresolved,
				attributed: !unresolved || n.Source != nil,
			})
		}
		for _, c := range n.Children {
			walk(c, unresolved)
		}
	}
	if run.Root != nil {
		walk(run.Root, false)
	}
	for _, n := range run.Unresolved {
		walk(n, true)
	}
	// A run record names its session with or without a root execution beside
	// it.
	if run.Transcript != nil && !named {
		a.runs[*run.Transcript] = append(a.runs[*run.Transcript], RunRef{
			RunID: run.RunID, Ticket: strPtr(run.Ticket), Origin: run.Origin,
			StartedAt: strPtr(run.StartedAt), EndedAt: strPtr(run.EndedAt), Outcome: strPtr(run.Outcome),
			TranscriptBasis: run.TranscriptBasis, attributed: true,
		})
	}
}

// resolvers bounds how many checkouts are resolved at once. Each costs up to
// three git processes, and a store holds about a thousand distinct ones.
const resolvers = 8

// checkouts is what each checkout resolved to, "" for no project.
type checkouts struct {
	projects map[string]string
	CheckoutFailures
}

// CheckoutFailures is the checkouts whose project could not be read, as opposed to
// those that have none. Their sessions carry no project. CheckoutError is the
// first failure, by path.
type CheckoutFailures struct {
	CheckoutsFailed int     `json:"checkouts_failed"`
	CheckoutError   *string `json:"checkout_error"`
}

// checkProjects fails when tk's project configuration cannot be read at all,
// where every checkout would resolve to nothing.
func checkProjects() error {
	server, err := config.HostedTickets()
	if err == nil && server.URL == "" {
		// An unconfigured store resolves every checkout to nothing without an
		// error.
		_, err = config.CentralTicketsDir()
	}
	if err == nil {
		// The root directory names no project, so only the configuration
		// itself can fail here.
		_, err = synthesis.Namespace("/")
	}
	if err != nil {
		return &Reason{ReasonProjectsUnreadable, err.Error()}
	}
	return nil
}

func resolveCheckouts(rows []sessionRow) (checkouts, error) {
	out := checkouts{projects: map[string]string{}}
	if err := checkProjects(); err != nil {
		return out, err
	}
	for _, r := range rows {
		out.projects[r.cwd] = ""
	}
	cwds := make(chan string, len(out.projects))
	for cwd := range out.projects {
		cwds <- cwd
	}
	close(cwds)
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		failed = map[string]error{}
	)
	for range resolvers {
		wg.Go(func() {
			for cwd := range cwds {
				ns, err := synthesis.Namespace(cwd)
				mu.Lock()
				out.projects[cwd] = ns
				if err != nil {
					failed[cwd] = err
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(failed) > 0 {
		first := slices.Min(slices.Collect(maps.Keys(failed)))
		out.CheckoutFailures = CheckoutFailures{len(failed), strPtr(fmt.Sprintf("resolve %s: %v", first, failed[first]))}
	}
	return out, nil
}
