// Package ticketreport adds the runs in summaries.db up by ticket: how many it
// took, on which agents, how they ended, and how many review rounds and human
// interactions they cost. It is the read surface for `loom ticket-report`.
//
// Nothing is measured here. The runs are internal/runs' list, the outcome and
// the human interactions are run-report's figures, and the review rounds are
// work-report's, so a ticket's row reconciles with the reports on its runs. A
// figure that could not be measured is null, and each sum says how many of the
// ticket's runs it covers.
package ticketreport

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"loom/internal/runreport"
	"loom/internal/runs"
	"loom/internal/sessionreport"
	"loom/internal/workreport"
)

// agentUnknown keys the runs whose record names no runtime.
const agentUnknown = "unknown"

// reviewStage is the stage a Weft review pass is recorded under
// (docs/execution-records.md).
const reviewStage = "review"

// Report is the whole document. It carries no generation timestamp: two reports
// are meant to be diffed as a before and an after.
type Report struct {
	Since   string   `json:"since"`
	Until   string   `json:"until"`
	Project string   `json:"project"`
	Tickets []Ticket `json:"tickets"`
	// NoTicket is the runs naming no ticket. They belong to no project
	// either, so a project filter leaves them as they are.
	NoTicket NoTicket `json:"no_ticket"`
	Totals   Totals   `json:"totals"`
}

// Ticket is one ticket, under its qualified id where that is known: a run that
// states a bare id is placed by qualifyTickets.
type Ticket struct {
	Ticket string `json:"ticket"`
	Tally
}

// NoTicket is the ticketless runs, tallied as a ticket's are and then listed,
// since nothing else identifies them.
type NoTicket struct {
	Tally
	RunList []Run `json:"run_list"`
}

// Tally is what a set of runs adds up to. LastEndedAt is the latest end any of
// them has: a run still going has none, and shows in RunsByOutcome.
type Tally struct {
	Runs              int            `json:"runs"`
	RunsByAgent       map[string]int `json:"runs_by_agent"`
	RunsByOutcome     map[string]int `json:"runs_by_outcome"`
	ReviewRounds      ReviewRounds   `json:"review_rounds"`
	HumanInteractions Interactions   `json:"human_interactions"`
	FirstStartedAt    *string        `json:"first_started_at"`
	LastEndedAt       *string        `json:"last_ended_at"`
}

// ReviewRounds is the rounds over the runs that could be measured, RunsMeasured
// of them; Total and MaxInRun are null when none could.
type ReviewRounds struct {
	Total        *int `json:"total"`
	MaxInRun     *int `json:"max_in_run"`
	RunsMeasured int  `json:"runs_measured"`
}

// Interactions is the human interactions on the same terms.
type Interactions struct {
	Total        *int `json:"total"`
	RunsMeasured int  `json:"runs_measured"`
}

// Run is one run's figures.
type Run struct {
	RunID             string  `json:"run_id"`
	Agent             string  `json:"agent"`
	Outcome           string  `json:"outcome"`
	StartedAt         *string `json:"started_at"`
	EndedAt           *string `json:"ended_at"`
	ReviewRounds      *int    `json:"review_rounds"`
	HumanInteractions *int    `json:"human_interactions"`

	ticket         string
	started, ended time.Time
	// roundsOf identifies what ReviewRounds was read from. A run stopped and
	// resumed in one session is several recorded runs joined to one /work
	// invocation, and the invocation's rounds are summed once.
	roundsOf string
}

// Totals covers every run in the report, the ticketless ones included. The
// rankings are of tickets: by runs, and by review rounds for the tickets that
// have a figure.
type Totals struct {
	Runs                  int            `json:"runs"`
	Tickets               int            `json:"tickets"`
	RunsByAgent           map[string]int `json:"runs_by_agent"`
	RunsByOutcome         map[string]int `json:"runs_by_outcome"`
	TicketsByRuns         []RunsRank     `json:"tickets_by_runs"`
	TicketsByReviewRounds []RoundsRank   `json:"tickets_by_review_rounds"`
}

// RunsRank is one ticket in the ranking by runs.
type RunsRank struct {
	Ticket string `json:"ticket"`
	Runs   int    `json:"runs"`
}

// RoundsRank is one ticket in the ranking by review rounds.
type RoundsRank struct {
	Ticket       string `json:"ticket"`
	ReviewRounds int    `json:"review_rounds"`
}

// Load reads dbPath and reports every run started in [since, until) by ticket.
// A zero since or until is unbounded, and a run with no start is reported only
// when both are. A non-empty project keeps the tickets whose id it qualifies,
// once a bare id that names only one ticket has been resolved to it.
func Load(dbPath string, since, until time.Time, project string) (*Report, error) {
	db, table, err := runreport.Open(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	list, err := runs.List(db, since, until)
	if err != nil {
		return nil, err
	}
	if since.IsZero() && until.IsZero() {
		undeclared, err := runs.ListUndeclared(db)
		if err != nil {
			return nil, err
		}
		list = append(list, undeclared...)
	}
	if err := qualifyTickets(db, list); err != nil {
		return nil, err
	}
	if project != "" {
		var kept []runs.Run
		for _, run := range list {
			if run.Ticket == "" || strings.HasPrefix(run.Ticket, project+"/") {
				kept = append(kept, run)
			}
		}
		list = kept
	}

	all := make([]Run, 0, len(list))
	err = runreport.BuildEach(db, table, list, func(run *runs.Run, rep *runreport.Report) error {
		r, err := measure(db, run, rep)
		if err != nil {
			return err
		}
		all = append(all, r)
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := build(all)
	out.Project = project
	if !since.IsZero() {
		out.Since = since.Format(time.RFC3339)
	}
	if !until.IsZero() {
		out.Until = until.Format(time.RFC3339)
	}
	return out, nil
}

// qualifyTickets gives each run stating a bare ticket id the qualified id it
// stands for, when exactly one in the database ends in it. The ids come from
// every run rather than from list, so that what a ticket is called does not
// depend on the range being reported. A stated ticket is whatever was typed
// after /work, so one holding a slash is not always a qualified id.
func qualifyTickets(db *sql.DB, list []runs.Run) error {
	stated, err := statedTickets(db)
	if err != nil {
		return err
	}
	qualified := map[string][]string{}
	seen := map[string]bool{}
	for _, id := range stated {
		if !sessionreport.Qualified(id) || seen[id] {
			continue
		}
		seen[id] = true
		_, bare, _ := strings.Cut(id, "/")
		qualified[bare] = append(qualified[bare], id)
	}
	for i := range list {
		if ids := qualified[list[i].Ticket]; len(ids) == 1 {
			list[i].Ticket = ids[0]
		}
	}
	return nil
}

// statedTickets is the ticket of every declared run and every /work invocation
// in the database, repeats included.
func statedTickets(db *sql.DB) ([]string, error) {
	invocations, err := workreport.Invocations(db)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, inv := range invocations {
		out = append(out, inv.Ticket)
	}
	rows, err := db.Query(`SELECT DISTINCT ticket FROM runs WHERE ticket IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("query run tickets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// measure reads one run's figures off its record and its report.
func measure(db *sql.DB, run *runs.Run, rep *runreport.Report) (Run, error) {
	out := Run{
		RunID:   run.RunID,
		Agent:   run.Runtime,
		Outcome: rep.Run.Outcome,
		ticket:  run.Ticket,
		started: parseTime(run.StartedAt),
		ended:   parseTime(run.EndedAt),
	}
	if out.Agent == "" {
		out.Agent = agentUnknown
	}
	out.StartedAt, out.EndedAt = isoOrNil(out.started), isoOrNil(out.ended)

	var err error
	if out.ReviewRounds, out.roundsOf, err = reviewRounds(db, run, rep); err != nil {
		return Run{}, fmt.Errorf("%s: %w", run.RunID, err)
	}
	// The parent scope counts nobody when its transcript held no turn to
	// read, which is not a measured none. A root declared to have no
	// transcript is measured by the interactions its producer declared.
	parent := rep.Metrics.Parent
	if parent.Turns > 0 || (run.Root != nil && run.TranscriptBasis == runs.BasisNone) {
		out.HumanInteractions = &parent.HumanInteractions
	}
	return out, nil
}

// reviewRounds is work-report's review_iterations for the /work invocation the
// run is joined to or, for a run with none, the highest pass through a Weft
// review stage, with what the figure was read from. It is nil when neither
// says, and when the invocation is another ticket's: a session can go on to a
// second ticket with no second /work, and its rounds are not then this run's.
func reviewRounds(db *sql.DB, run *runs.Run, rep *runreport.Report) (*int, string, error) {
	if inv := run.Invocation; inv != nil {
		if !sameTicket(run.Ticket, inv.Ticket) {
			return nil, "", nil
		}
		n, err := workreport.ReviewIterations(db, *inv)
		// Zero is work-report's reading of commitment lines none of which
		// names a round it can parse.
		if err != nil || n == nil || *n == 0 {
			return nil, "", err
		}
		return n, fmt.Sprintf("%s\x00%s\x00%d", inv.Agent, inv.SessionID, inv.TurnIdx), nil
	}
	highest := 0
	for _, s := range rep.Stages {
		if s.Stage == reviewStage && s.Occurrence > highest {
			highest = s.Occurrence
		}
	}
	if highest == 0 {
		return nil, "", nil
	}
	return &highest, run.RunID, nil
}

// sameTicket compares the ticket a run states with the one its invocation was
// typed with, which may be missing or lack its project.
func sameTicket(run, invoked string) bool {
	return run == "" || invoked == "" || run == invoked ||
		strings.HasSuffix(run, "/"+invoked) || strings.HasSuffix(invoked, "/"+run)
}

func build(all []Run) *Report {
	byTicket := map[string][]Run{}
	ticketless := []Run{}
	for _, r := range all {
		if r.ticket == "" {
			ticketless = append(ticketless, r)
			continue
		}
		byTicket[r.ticket] = append(byTicket[r.ticket], r)
	}
	sort.Slice(ticketless, func(i, j int) bool {
		if !ticketless[i].started.Equal(ticketless[j].started) {
			return ticketless[i].started.Before(ticketless[j].started)
		}
		return ticketless[i].RunID < ticketless[j].RunID
	})

	total := tally(all)
	rep := &Report{
		Tickets:  []Ticket{},
		NoTicket: NoTicket{Tally: tally(ticketless), RunList: ticketless},
		Totals: Totals{
			Runs:                  total.Runs,
			Tickets:               len(byTicket),
			RunsByAgent:           total.RunsByAgent,
			RunsByOutcome:         total.RunsByOutcome,
			TicketsByRuns:         []RunsRank{},
			TicketsByReviewRounds: []RoundsRank{},
		},
	}
	for id, list := range byTicket {
		rep.Tickets = append(rep.Tickets, Ticket{Ticket: id, Tally: tally(list)})
	}
	sort.Slice(rep.Tickets, func(i, j int) bool { return rep.Tickets[i].Ticket < rep.Tickets[j].Ticket })

	// Ranked from the id order with a stable sort, so ties stay in it.
	for _, t := range rep.Tickets {
		rep.Totals.TicketsByRuns = append(rep.Totals.TicketsByRuns, RunsRank{t.Ticket, t.Runs})
		if n := t.ReviewRounds.Total; n != nil {
			rep.Totals.TicketsByReviewRounds = append(rep.Totals.TicketsByReviewRounds, RoundsRank{t.Ticket, *n})
		}
	}
	byRuns, byRounds := rep.Totals.TicketsByRuns, rep.Totals.TicketsByReviewRounds
	sort.SliceStable(byRuns, func(i, j int) bool { return byRuns[i].Runs > byRuns[j].Runs })
	sort.SliceStable(byRounds, func(i, j int) bool { return byRounds[i].ReviewRounds > byRounds[j].ReviewRounds })
	return rep
}

func tally(list []Run) Tally {
	t := Tally{Runs: len(list), RunsByAgent: map[string]int{}, RunsByOutcome: map[string]int{}}
	var first, last time.Time
	summed := map[string]bool{}
	for _, r := range list {
		t.RunsByAgent[r.Agent]++
		t.RunsByOutcome[r.Outcome]++
		if n := r.ReviewRounds; n != nil {
			t.ReviewRounds.RunsMeasured++
			if t.ReviewRounds.MaxInRun == nil || *n > *t.ReviewRounds.MaxInRun {
				t.ReviewRounds.MaxInRun = n
			}
			if !summed[r.roundsOf] {
				summed[r.roundsOf] = true
				t.ReviewRounds.Total = plus(t.ReviewRounds.Total, *n)
			}
		}
		if n := r.HumanInteractions; n != nil {
			t.HumanInteractions.RunsMeasured++
			t.HumanInteractions.Total = plus(t.HumanInteractions.Total, *n)
		}
		if !r.started.IsZero() && (first.IsZero() || r.started.Before(first)) {
			first = r.started
		}
		if r.ended.After(last) {
			last = r.ended
		}
	}
	t.FirstStartedAt, t.LastEndedAt = isoOrNil(first), isoOrNil(last)
	return t
}

func plus(sum *int, n int) *int {
	if sum != nil {
		n += *sum
	}
	return &n
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func isoOrNil(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}
