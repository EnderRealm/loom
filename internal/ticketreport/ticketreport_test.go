package ticketreport

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/parse/summary"
	"loom/internal/summaries"
	"loom/internal/workreport"
)

var day = time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)

func clock(hour, minute int) time.Time {
	return day.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
}

func openStore(t *testing.T) (*summaries.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "summaries.db")
	st, err := summaries.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func importLines(t *testing.T, st *summaries.Store, lines ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "executions.jsonl")
	body := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := st.ImportExecutions(context.Background(), path, strings.NewReader(body), int64(len(body)), day)
	if err != nil {
		t.Fatalf("import: %v (%+v)", err, res)
	}
}

// session folds a transcript whose first turn invokes /work on ticket, with one
// further turn per message: the user's text and what the assistant answered.
func session(t *testing.T, st *summaries.Store, agent summary.Agent, id, ticket string, start time.Time, invocationText string, more ...[2]string) {
	t.Helper()
	message := "<command-message>work</command-message>\n<command-name>/work</command-name>\n<command-args>" + ticket + "</command-args>"
	if agent == summary.AgentCodex {
		message = "#work " + ticket
	}
	sum := &summary.SessionSummary{SessionID: id, Agent: agent, StartTime: start, EndTime: start.Add(50 * time.Minute)}
	for i, m := range append([][2]string{{message, invocationText}}, more...) {
		at := start.Add(time.Duration(i) * 10 * time.Minute)
		sum.Turns = append(sum.Turns, summary.Turn{
			Idx: i, UserMessage: m[0], AssistantText: m[1], StartedAt: at, EndedAt: at.Add(time.Minute),
		})
	}
	if err := st.WriteSummary(context.Background(), sum, summaries.SourceInfo{Project: "loom"}); err != nil {
		t.Fatal(err)
	}
}

// dispatched is the commitment lines a run writes for rounds 1 through n.
func dispatched(n int) string {
	var out []string
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("dispatching (round %d): contract, quality, security", i))
	}
	return strings.Join(out, "\n")
}

// record is a run record and its root execution, both naming the transcript.
func record(id, ticket, agent, sessionID, startedAt, endedAt, outcome string) []string {
	return []string{
		fmt.Sprintf(`{"v":1,"kind":"run","run_id":%q,"ticket":%q,"runtime":%q,"agent":%q,"session_id":%q,"started_at":%q,"ended_at":%q,"outcome":%q,"reporting_cutoff":%q}`,
			id, ticket, agent, agent, sessionID, startedAt, endedAt, outcome, endedAt),
		fmt.Sprintf(`{"v":1,"kind":"execution","execution_id":%q,"run_id":%q,"execution_kind":"root","agent":%q,"session_id":%q,"started_at":%q,"ended_at":%q,"outcome":%q}`,
			"root-"+id, id, agent, sessionID, startedAt, endedAt, outcome),
	}
}

func iso(t time.Time) string { return t.Format(time.RFC3339Nano) }

func load(t *testing.T, path string, since, until time.Time, project string) *Report {
	t.Helper()
	rep, err := Load(path, since, until, project)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func ticket(t *testing.T, rep *Report, id string) Ticket {
	t.Helper()
	for _, tk := range rep.Tickets {
		if tk.Ticket == id {
			return tk
		}
	}
	t.Fatalf("no ticket %s in %+v", id, rep.Tickets)
	return Ticket{}
}

func show(p *int) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprint(*p)
}

func rounds(r ReviewRounds) string {
	return fmt.Sprintf("total=%s max=%s measured=%d", show(r.Total), show(r.MaxInRun), r.RunsMeasured)
}

func interactions(i Interactions) string {
	return fmt.Sprintf("total=%s measured=%d", show(i.Total), i.RunsMeasured)
}

const threeRuns = "loom/three-runs-0001"

// seedThreeRuns is one ticket worked three times: on Claude to a stop after two
// rounds, on Codex through three, and on Claude again through one.
func seedThreeRuns(t *testing.T, st *summaries.Store) {
	t.Helper()
	session(t, st, summary.AgentClaude, "s-first", threeRuns, clock(9, 0), dispatched(2), [2]string{"carry on", "ok"})
	session(t, st, summary.AgentCodex, "s-second", threeRuns, clock(11, 0), dispatched(3))
	session(t, st, summary.AgentClaude, "s-third", threeRuns, clock(13, 0), dispatched(1))
	importLines(t, st, append(append(
		record("run-first", threeRuns, "claude-code", "s-first", iso(clock(9, 0)), iso(clock(9, 30)), "stopped"),
		record("run-second", threeRuns, "codex-cli", "s-second", iso(clock(11, 0)), iso(clock(11, 30)), "completed")...),
		record("run-third", threeRuns, "claude-code", "s-third", iso(clock(13, 0)), iso(clock(13, 30)), "completed")...)...)
}

func TestTicketAddsItsRunsUpAcrossAgents(t *testing.T) {
	st, path := openStore(t)
	seedThreeRuns(t, st)
	rep := load(t, path, day, time.Time{}, "")

	if len(rep.Tickets) != 1 {
		t.Fatalf("tickets = %+v, want one", rep.Tickets)
	}
	tk := ticket(t, rep, threeRuns)
	if tk.Runs != 3 {
		t.Errorf("runs = %d, want 3", tk.Runs)
	}
	if want := map[string]int{"claude-code": 2, "codex-cli": 1}; !reflect.DeepEqual(tk.RunsByAgent, want) {
		t.Errorf("runs_by_agent = %v, want %v", tk.RunsByAgent, want)
	}
	if want := map[string]int{"completed": 2, "stopped": 1}; !reflect.DeepEqual(tk.RunsByOutcome, want) {
		t.Errorf("runs_by_outcome = %v, want %v", tk.RunsByOutcome, want)
	}
	if got, want := rounds(tk.ReviewRounds), "total=6 max=3 measured=3"; got != want {
		t.Errorf("review_rounds: %s, want %s", got, want)
	}
	if got, want := interactions(tk.HumanInteractions), "total=1 measured=3"; got != want {
		t.Errorf("human_interactions: %s, want %s", got, want)
	}
	if tk.FirstStartedAt == nil || *tk.FirstStartedAt != "2026-09-10T09:00:00Z" ||
		tk.LastEndedAt == nil || *tk.LastEndedAt != "2026-09-10T13:30:00Z" {
		t.Errorf("span = %v to %v", tk.FirstStartedAt, tk.LastEndedAt)
	}

	// The same rounds work-report gives for the same invocations.
	work, err := workreport.Load(path, day, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	sum := 0
	for _, r := range work.Runs {
		sum += *r.ReviewIterations
	}
	if len(work.Runs) != 3 || sum != *tk.ReviewRounds.Total {
		t.Errorf("work-report sums %d rounds over %d runs, ticket-report %d", sum, len(work.Runs), *tk.ReviewRounds.Total)
	}
}

// A figure nothing measured is null, a measured none is zero, and a sum over
// some of the runs says how many it covers.
func TestUnmeasuredIsNullAndNotZero(t *testing.T) {
	st, path := openStore(t)
	// No commitment line: no rounds to read, and a transcript with no human turn.
	session(t, st, summary.AgentClaude, "s-quiet", "loom/quiet-0001", clock(9, 0), "blocked at the gate")
	// A commitment line whose round cannot be read.
	session(t, st, summary.AgentClaude, "s-garbled", "loom/garbled-0001", clock(10, 0), "dispatching (final): contract, quality")
	// A run measured and one whose transcript never arrived.
	session(t, st, summary.AgentClaude, "s-half", "loom/half-0001", clock(11, 0), dispatched(2))
	lines := record("run-half", "loom/half-0001", "claude-code", "s-half", iso(clock(11, 0)), iso(clock(11, 30)), "completed")
	lines = append(lines, record("run-lost", "loom/half-0001", "claude-code", "s-lost", iso(clock(12, 0)), iso(clock(12, 30)), "failed")...)
	lines = append(lines, record("run-gone", "loom/gone-0001", "claude-code", "s-gone", iso(clock(13, 0)), iso(clock(13, 30)), "failed")...)
	// Started and not ended.
	lines = append(lines, fmt.Sprintf(`{"v":1,"kind":"run","run_id":"run-open","ticket":"loom/open-0001","runtime":"claude-code","started_at":%q}`, iso(clock(14, 0))))
	importLines(t, st, lines...)
	rep := load(t, path, day, time.Time{}, "")

	for _, tc := range []struct{ id, rounds, human string }{
		{"loom/quiet-0001", "total=null max=null measured=0", "total=0 measured=1"},
		{"loom/garbled-0001", "total=null max=null measured=0", "total=0 measured=1"},
		{"loom/half-0001", "total=2 max=2 measured=1", "total=0 measured=1"},
		{"loom/gone-0001", "total=null max=null measured=0", "total=null measured=0"},
		{"loom/open-0001", "total=null max=null measured=0", "total=null measured=0"},
	} {
		tk := ticket(t, rep, tc.id)
		if got := rounds(tk.ReviewRounds); got != tc.rounds {
			t.Errorf("%s review_rounds: %s, want %s", tc.id, got, tc.rounds)
		}
		if got := interactions(tk.HumanInteractions); got != tc.human {
			t.Errorf("%s human_interactions: %s, want %s", tc.id, got, tc.human)
		}
	}
	open := ticket(t, rep, "loom/open-0001")
	if open.LastEndedAt != nil || open.RunsByOutcome["running"] != 1 {
		t.Errorf("open run: last_ended_at=%v outcomes=%v, want null and running", open.LastEndedAt, open.RunsByOutcome)
	}
	if want := []RoundsRank{{"loom/half-0001", 2}}; !reflect.DeepEqual(rep.Totals.TicketsByReviewRounds, want) {
		t.Errorf("ranked by rounds = %v, want %v: an unmeasured ticket has no rank", rep.Totals.TicketsByReviewRounds, want)
	}
	raw, err := json.Marshal(ticket(t, rep, "loom/gone-0001"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"total":null`, `"max_in_run":null`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s lacks %s", raw, want)
		}
	}
}

// A run stopped for an answer and resumed is two runs in one invocation, whose
// rounds are summed once; a run on another ticket in it has no figure.
func TestRunsSharingAnInvocationCountItsRoundsOnce(t *testing.T) {
	st, path := openStore(t)
	session(t, st, summary.AgentClaude, "s-shared", "loom/resumed-0001", clock(9, 0), "one question",
		[2]string{"yes", dispatched(3)}, [2]string{"and the other ticket", "done"})
	lines := record("run-asked", "loom/resumed-0001", "claude-code", "s-shared", iso(clock(9, 0)), iso(clock(9, 2)), "stopped")
	lines = append(lines, record("run-resumed", "loom/resumed-0001", "claude-code", "s-shared", iso(clock(9, 10)), iso(clock(9, 15)), "completed")...)
	lines = append(lines, record("run-other", "loom/other-0001", "claude-code", "s-shared", iso(clock(9, 20)), iso(clock(9, 25)), "completed")...)
	importLines(t, st, lines...)
	rep := load(t, path, day, time.Time{}, "")

	resumed := ticket(t, rep, "loom/resumed-0001")
	if got, want := rounds(resumed.ReviewRounds), "total=3 max=3 measured=2"; resumed.Runs != 2 || got != want {
		t.Errorf("resumed: %d runs, %s, want 2 runs, %s", resumed.Runs, got, want)
	}
	if got, want := rounds(ticket(t, rep, "loom/other-0001").ReviewRounds), "total=null max=null measured=0"; got != want {
		t.Errorf("other ticket: %s, want %s", got, want)
	}
}

func TestWeftRunCountsItsReviewPasses(t *testing.T) {
	st, path := openStore(t)
	weft := func(id, ticket string, hour int, more ...string) []string {
		start, end := iso(clock(hour, 0)), iso(clock(hour, 30))
		return append([]string{
			fmt.Sprintf(`{"v":1,"kind":"run","run_id":%q,"ticket":%q,"runtime":"weft","root_transcript":"none","started_at":%q,"ended_at":%q,"outcome":"failed"}`, id, ticket, start, end),
			fmt.Sprintf(`{"v":1,"kind":"execution","execution_id":%q,"run_id":%q,"execution_kind":"root","started_at":%q,"ended_at":%q,"outcome":"failed"}`, "root-"+id, id, start, end),
		}, more...)
	}
	stage := func(run, name string, occurrence, attempt int) string {
		return fmt.Sprintf(`{"v":1,"kind":"execution","execution_id":"%s-%s-%d-%d","run_id":%q,"parent_execution_id":"root-%s","execution_kind":"stage","stage":%q,"stage_occurrence":%d,"attempt":%d,"outcome":"completed"}`,
			run, name, occurrence, attempt, run, run, name, occurrence, attempt)
	}
	lines := weft("w-reviewed", "weft/reviewed-0001", 9,
		stage("w-reviewed", "work", 1, 1), stage("w-reviewed", "review", 1, 1), stage("w-reviewed", "review", 1, 2),
		stage("w-reviewed", "work", 3, 1), stage("w-reviewed", "review", 2, 1),
		`{"v":1,"kind":"execution","execution_id":"answer","run_id":"w-reviewed","parent_execution_id":"root-w-reviewed","execution_kind":"human","outcome":"completed"}`)
	lines = append(lines, weft("w-early", "weft/early-0001", 10, stage("w-early", "work", 1, 1))...)
	importLines(t, st, lines...)
	rep := load(t, path, day, time.Time{}, "")

	for _, tc := range []struct{ id, rounds, human string }{
		{"weft/reviewed-0001", "total=2 max=2 measured=1", "total=1 measured=1"},
		{"weft/early-0001", "total=null max=null measured=0", "total=0 measured=1"},
	} {
		tk := ticket(t, rep, tc.id)
		if got := rounds(tk.ReviewRounds); got != tc.rounds {
			t.Errorf("%s review_rounds: %s, want %s", tc.id, got, tc.rounds)
		}
		if got := interactions(tk.HumanInteractions); got != tc.human {
			t.Errorf("%s human_interactions: %s, want %s", tc.id, got, tc.human)
		}
		if tk.RunsByAgent["weft"] != 1 {
			t.Errorf("%s runs_by_agent = %v, want one weft", tc.id, tk.RunsByAgent)
		}
	}
}

// A run naming no ticket is listed by itself, in the totals, and whatever the
// project; one known only from its executions has no start, so it is there only
// when the range is unbounded.
func TestTicketlessRunsAreListedApart(t *testing.T) {
	st, path := openStore(t)
	seedThreeRuns(t, st)
	importLines(t, st,
		fmt.Sprintf(`{"v":1,"kind":"run","run_id":"run-anonymous","runtime":"cursor-cli","started_at":%q,"ended_at":%q,"outcome":"failed"}`, iso(clock(15, 0)), iso(clock(15, 5))),
		`{"v":1,"kind":"execution","execution_id":"orphan-lens","run_id":"run-undeclared","execution_kind":"lens","lens":"security","round":1}`)

	for _, project := range []string{"", "ticket"} {
		rep := load(t, path, day, time.Time{}, project)
		if len(rep.NoTicket.RunList) != 1 || rep.NoTicket.Runs != 1 {
			t.Fatalf("project %q: no_ticket = %+v, want the one run", project, rep.NoTicket)
		}
		r := rep.NoTicket.RunList[0]
		if r.RunID != "run-anonymous" || r.Agent != "cursor-cli" || r.Outcome != "failed" ||
			r.StartedAt == nil || r.ReviewRounds != nil || r.HumanInteractions != nil {
			t.Errorf("project %q: ticketless run = %+v", project, r)
		}
	}

	rep := load(t, path, day, time.Time{}, "")
	if rep.Totals.Runs != 4 || rep.Totals.Tickets != 1 || rep.Totals.RunsByOutcome["failed"] != 1 || rep.Totals.RunsByAgent["cursor-cli"] != 1 {
		t.Errorf("totals = %+v, want the ticketless run counted and no ticket for it", rep.Totals)
	}
	all := load(t, path, time.Time{}, time.Time{}, "")
	if all.NoTicket.Runs != 2 || all.NoTicket.RunsByAgent["unknown"] != 1 || all.NoTicket.RunsByOutcome["unknown"] != 1 {
		t.Errorf("unbounded no_ticket = %+v, want the undeclared run too", all.NoTicket)
	}
}

func TestProjectKeepsItsOwnTickets(t *testing.T) {
	st, path := openStore(t)
	seedThreeRuns(t, st)
	session(t, st, summary.AgentClaude, "s-near", "loom2/near-0001", clock(16, 0), dispatched(9))
	session(t, st, summary.AgentClaude, "s-bare", "bare-0001", clock(17, 0), dispatched(9))

	rep := load(t, path, day, time.Time{}, "loom")
	if len(rep.Tickets) != 1 || rep.Tickets[0].Ticket != threeRuns || rep.Totals.Runs != 3 || rep.Project != "loom" {
		t.Errorf("report = %+v, want only %s", rep, threeRuns)
	}
}

// A ticket typed without its project is the qualified ticket it names when only
// one in the database carries that id, whatever the project filter.
func TestBareTicketFoldsIntoItsQualifiedOne(t *testing.T) {
	st, path := openStore(t)
	session(t, st, summary.AgentClaude, "s-bare", "folded-0001", clock(9, 0), dispatched(2))
	session(t, st, summary.AgentClaude, "s-qualified", "loom/folded-0001", clock(11, 0), dispatched(1))
	session(t, st, summary.AgentClaude, "s-declared-bare", "declared-0001", clock(12, 0), dispatched(1))
	importLines(t, st, record("run-declared", "loom/declared-0001", "claude-code", "s-declared", iso(clock(13, 0)), iso(clock(13, 30)), "completed")...)

	for _, project := range []string{"", "loom"} {
		rep := load(t, path, day, time.Time{}, project)
		if len(rep.Tickets) != 2 || rep.Totals.Runs != 4 {
			t.Errorf("project %q: %d tickets over %d runs, want 2 over 4: %+v", project, len(rep.Tickets), rep.Totals.Runs, rep.Tickets)
		}
		folded := ticket(t, rep, "loom/folded-0001")
		if got, want := rounds(folded.ReviewRounds), "total=3 max=2 measured=2"; folded.Runs != 2 || got != want {
			t.Errorf("project %q: %d runs, %s, want 2 runs, %s", project, folded.Runs, got, want)
		}
		if n := ticket(t, rep, "loom/declared-0001").Runs; n != 2 {
			t.Errorf("project %q: %d runs on the declared ticket, want 2", project, n)
		}
	}

	// The qualified run is outside the range and still names the bare one.
	rep := load(t, path, day, clock(10, 0), "loom")
	if len(rep.Tickets) != 1 || ticket(t, rep, "loom/folded-0001").Runs != 1 {
		t.Errorf("before the qualified run: %+v, want the bare run under loom/folded-0001", rep.Tickets)
	}
}

// A bare id two projects share, or none has, says nothing about its project:
// it is listed as typed and no project filter keeps it.
func TestBareTicketWithoutOneMatchKeepsItsRow(t *testing.T) {
	st, path := openStore(t)
	session(t, st, summary.AgentClaude, "s-loom", "loom/shared-0001", clock(9, 0), dispatched(1))
	session(t, st, summary.AgentClaude, "s-shared", "shared-0001", clock(10, 0), dispatched(1))
	session(t, st, summary.AgentClaude, "s-lone", "lone-0001", clock(11, 0), dispatched(1))
	importLines(t, st, record("run-ticket", "ticket/shared-0001", "claude-code", "s-ticket", iso(clock(15, 0)), iso(clock(15, 30)), "completed")...)

	for _, tc := range []struct {
		name    string
		until   time.Time
		project string
		want    []RunsRank
	}{
		{"every run", time.Time{}, "", []RunsRank{{"lone-0001", 1}, {"loom/shared-0001", 1}, {"shared-0001", 1}, {"ticket/shared-0001", 1}}},
		{"one project", time.Time{}, "loom", []RunsRank{{"loom/shared-0001", 1}}},
		// Ambiguous in the database though only one match is in the range.
		{"one match in range", clock(12, 0), "", []RunsRank{{"lone-0001", 1}, {"loom/shared-0001", 1}, {"shared-0001", 1}}},
	} {
		if got := load(t, path, day, tc.until, tc.project).Totals.TicketsByRuns; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// What was typed after /work is the ticket as stated, so it can hold a slash and
// be no qualified id: it is then no match for a bare one, nor a second match.
func TestBareTicketIgnoresTextThatIsNotAnID(t *testing.T) {
	st, path := openStore(t)
	session(t, st, summary.AgentClaude, "s-alone-text", "resume loom/alone-0001", clock(9, 0), dispatched(1))
	session(t, st, summary.AgentClaude, "s-alone", "alone-0001", clock(10, 0), dispatched(1))
	session(t, st, summary.AgentClaude, "s-stated-text", "resume loom/stated-0001", clock(11, 0), dispatched(1))
	session(t, st, summary.AgentClaude, "s-stated-bare", "stated-0001", clock(12, 0), dispatched(1))
	session(t, st, summary.AgentClaude, "s-stated", "loom/stated-0001", clock(13, 0), dispatched(1))

	for project, want := range map[string][]RunsRank{
		"":     {{"loom/stated-0001", 2}, {"alone-0001", 1}, {"resume loom/alone-0001", 1}, {"resume loom/stated-0001", 1}},
		"loom": {{"loom/stated-0001", 2}},
	} {
		if got := load(t, path, day, time.Time{}, project).Totals.TicketsByRuns; !reflect.DeepEqual(got, want) {
			t.Errorf("project %q: %v, want %v", project, got, want)
		}
	}
}

// A project typed with no ticket after it is no match for the runs naming none.
func TestBareTicketLeavesTicketlessRunsAlone(t *testing.T) {
	st, path := openStore(t)
	session(t, st, summary.AgentClaude, "s-project", "loom/", clock(9, 0), dispatched(1))
	importLines(t, st, fmt.Sprintf(`{"v":1,"kind":"run","run_id":"run-anonymous","runtime":"cursor-cli","started_at":%q,"ended_at":%q,"outcome":"failed"}`, iso(clock(15, 0)), iso(clock(15, 5))))

	rep := load(t, path, day, time.Time{}, "")
	if len(rep.NoTicket.RunList) != 1 || rep.NoTicket.RunList[0].RunID != "run-anonymous" {
		t.Errorf("no_ticket = %+v, want run-anonymous", rep.NoTicket.RunList)
	}
	if want := []RunsRank{{"loom/", 1}}; !reflect.DeepEqual(rep.Totals.TicketsByRuns, want) {
		t.Errorf("tickets = %v, want %v", rep.Totals.TicketsByRuns, want)
	}
}

func TestRankingsAreFullyOrdered(t *testing.T) {
	st, path := openStore(t)
	seedThreeRuns(t, st)
	session(t, st, summary.AgentClaude, "s-b", "loom/tie-b", clock(15, 0), dispatched(7))
	session(t, st, summary.AgentClaude, "s-a", "loom/tie-a", clock(16, 0), dispatched(7))
	rep := load(t, path, day, time.Time{}, "")

	if want := []RunsRank{{threeRuns, 3}, {"loom/tie-a", 1}, {"loom/tie-b", 1}}; !reflect.DeepEqual(rep.Totals.TicketsByRuns, want) {
		t.Errorf("by runs = %v, want %v", rep.Totals.TicketsByRuns, want)
	}
	if want := []RoundsRank{{"loom/tie-a", 7}, {"loom/tie-b", 7}, {threeRuns, 6}}; !reflect.DeepEqual(rep.Totals.TicketsByReviewRounds, want) {
		t.Errorf("by rounds = %v, want %v", rep.Totals.TicketsByReviewRounds, want)
	}

	first, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		again, err := json.Marshal(load(t, path, day, time.Time{}, ""))
		if err != nil {
			t.Fatal(err)
		}
		if string(again) != string(first) {
			t.Fatalf("two reports over one range differ:\n%s\n%s", first, again)
		}
	}
}

// As strings, "…00Z" sorts after "…00.5Z".
func TestSpanComparesTimesNotStrings(t *testing.T) {
	st, path := openStore(t)
	run := func(id, start, end string) string {
		return fmt.Sprintf(`{"v":1,"kind":"run","run_id":%q,"ticket":"loom/span-0001","runtime":"weft","started_at":%q,"ended_at":%q,"outcome":"completed"}`, id, start, end)
	}
	importLines(t, st,
		run("run-whole", "2026-09-10T09:00:00Z", "2026-09-10T10:00:00Z"),
		run("run-fraction", "2026-09-10T09:00:00.5Z", "2026-09-10T10:00:00.5Z"))
	tk := ticket(t, load(t, path, day, time.Time{}, ""), "loom/span-0001")
	if *tk.FirstStartedAt != "2026-09-10T09:00:00Z" || *tk.LastEndedAt != "2026-09-10T10:00:00.5Z" {
		t.Errorf("span = %s to %s", *tk.FirstStartedAt, *tk.LastEndedAt)
	}
}

func TestEmptyRangePrintsEmptyLists(t *testing.T) {
	st, path := openStore(t)
	seedThreeRuns(t, st)
	raw, err := json.Marshal(load(t, path, clock(20, 0), time.Time{}, ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"tickets":[]`, `"run_list":[]`, `"tickets_by_runs":[]`, `"tickets_by_review_rounds":[]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s lacks %s", raw, want)
		}
	}
}

func TestMissingDatabaseIsAnError(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "absent.db"), day, time.Time{}, ""); err == nil {
		t.Fatal("a missing database was reported as no runs")
	}
}
