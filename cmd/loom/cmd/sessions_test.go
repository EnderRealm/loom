package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"loom/internal/parse/summary"
	"loom/internal/runreport"
	"loom/internal/sessionreport"
	"loom/internal/summaries"
	"loom/internal/workreport"
	"loom/transport/cursor"
)

var sessionsBase = time.Date(2026, 9, 10, 9, 0, 0, 0, time.UTC)

// secretText stands in for message and tool result text, which neither
// document may carry.
const secretText = "SECRET-TRANSCRIPT-BODY"

type sessionsFixture struct {
	home, db string
	st       *summaries.Store
}

// write folds one session as the summarizer does, its source file a path under
// this home's received tree. received is whether that file exists.
func (f *sessionsFixture) write(t *testing.T, sum *summary.SessionSummary, cwd string, received bool) string {
	t.Helper()
	path := filepath.Join(f.home, "received", string(sum.Agent), "slug", sum.SessionID+".jsonl")
	src := summaries.SourceInfo{Project: "slug", Path: path, CwdRaw: cwd, Size: 10, Mtime: sessionsBase}
	if received {
		writeSized(t, path, 10)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		src.Mtime = info.ModTime()
	}
	if err := f.st.WriteSummary(context.Background(), sum, src); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeSized(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// span is a session of one turn covering [from, to) minutes past sessionsBase.
func span(agent summary.Agent, id string, from, to int) *summary.SessionSummary {
	start := sessionsBase.Add(time.Duration(from) * time.Minute)
	end := sessionsBase.Add(time.Duration(to) * time.Minute)
	return &summary.SessionSummary{
		SessionID: id, Agent: agent, StartTime: start, EndTime: end, Model: "claude-opus-5",
		InputTokens: 100, OutputTokens: 40, CacheReadTokens: 7,
		Turns: []summary.Turn{{
			Idx: 0, UserMessage: secretText, AssistantText: secretText, StartedAt: start, EndedAt: end,
			Model: "claude-opus-5", InputTokens: 100, OutputTokens: 40, CacheReadTokens: 7,
		}},
	}
}

// seedSessions builds a store of three projects, loom, ticket and forge, whose
// checkouts exist and whose Weft attempts ran in worktrees that no longer do:
//
//	root-1    loom    09:00-10:00  a declared run's root, with a commit, a failed
//	                               call, a dispatch and a compaction
//	try-1     (gone)  09:10-09:20  stage work, attempt 1, failed
//	try-2     (gone)  09:20-09:40  stage work, attempt 2, completed
//	orphan-1  (gone)  09:41-09:42  a lens whose parent execution nobody declared
//	tick-1    ticket  09:30-12:00  two /work invocations
//	child-1   ticket  09:45-09:50  a child of tick-1, of one run or the other
//	solo-1    loom    10:00-11:00  no run; its transcript file is gone
//	stray-1   none    10:10-10:20
//	forge-1   forge   09:00-12:00
//	dark-1    loom    no times and no usage
func seedSessions(t *testing.T) *sessionsFixture {
	t.Helper()
	loomRepo, ticketRepo, forgeRepo := t.TempDir(), t.TempDir(), t.TempDir()
	gone := filepath.Join(t.TempDir(), "gone")
	tkStoreFor(t, "loom", loomRepo, "ticket", ticketRepo, "forge", forgeRepo)
	if err := os.Mkdir(filepath.Join(os.Getenv("TK_STORE_ROOT"), "tickets"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &sessionsFixture{home: t.TempDir()}
	t.Setenv("LOOM_HOME", f.home)
	f.db = filepath.Join(f.home, "summaries.db")
	st, err := summaries.Open(f.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st

	root := span(summary.AgentClaude, "root-1", 0, 60)
	root.CustomTitle = "Expose sessions"
	root.Compacted = true
	root.Turns[0].UserMessage = "<command-message>work</command-message>\n<command-name>/work</command-name>\n<command-args>loom/expose-0001</command-args>"
	exit := 1
	root.ToolCalls = []summary.ToolCall{
		{
			TurnIdx: 0, CallID: "c0", Kind: summary.KindBash, ToolName: "Bash", KeyArg: "go test ./...",
			StartedAt: sessionsBase.Add(5 * time.Minute), DurationMs: 60_000,
			ExitCode: &exit, IsError: true, ResultSummary: secretText,
		},
		{
			TurnIdx: 0, CallID: "c1", Kind: summary.KindBash, ToolName: "Bash", KeyArg: "git commit",
			StartedAt: sessionsBase.Add(50 * time.Minute), DurationUnavailable: true,
			ResultSummary: "[main abc1234] [loom/expose-0001] Expose sessions\n 2 files changed",
		},
		{TurnIdx: 0, CallID: "c2", Kind: summary.KindRead, ToolName: "Read", KeyArg: "README.md"},
	}
	root.Errors = []summary.ErrorEvent{{TurnIdx: 0, Source: "tool_error", Message: secretText, Time: sessionsBase.Add(6 * time.Minute)}}
	root.Compactions = []summary.Compaction{{Time: sessionsBase.Add(40 * time.Minute)}}
	root.Subagents = []summary.Subagent{{ParentTurnIdx: 0, AgentType: "reviewer", ToolUseID: "c9", Prompt: secretText, ResultSummary: secretText}}
	rootPath := f.write(t, root, loomRepo, true)
	staged := filepath.Join(f.home, "transport", "staging", strings.TrimPrefix(rootPath, filepath.Join(f.home, "received")))
	writeSized(t, staged, 25)
	if err := cursor.Write(cursor.KindShip, "claude-code", "root-1", 10); err != nil {
		t.Fatal(err)
	}

	f.write(t, span(summary.AgentClaude, "try-1", 10, 20), gone, true)
	f.write(t, span(summary.AgentClaude, "try-2", 20, 40), gone, true)
	f.write(t, span(summary.AgentCodex, "orphan-1", 41, 42), gone, true)

	tick := span(summary.AgentCodex, "tick-1", 30, 180)
	tick.Turns = []summary.Turn{
		{Idx: 0, UserMessage: "$work ticket/join-0002", StartedAt: tick.StartTime, EndedAt: tick.StartTime.Add(time.Minute)},
		{Idx: 1, UserMessage: "$work ticket/build-0003", StartedAt: tick.StartTime.Add(time.Hour + 234*time.Millisecond), EndedAt: tick.EndTime},
	}
	f.write(t, tick, ticketRepo, true)
	child := span(summary.AgentCodex, "child-1", 45, 50)
	child.ParentSessionID, child.SpawnDepth = "tick-1", 1
	f.write(t, child, ticketRepo, true)

	solo := span(summary.AgentCodex, "solo-1", 60, 120)
	solo.ToolCalls = []summary.ToolCall{{
		Kind: summary.KindBash, ToolName: "shell", KeyArg: "git commit", StartedAt: sessionsBase.Add(90 * time.Minute),
		ResultSummary: "[main def5678] [fix-thing] Unqualified marker",
	}}
	f.write(t, solo, loomRepo, false)
	f.write(t, span(summary.AgentClaude, "stray-1", 70, 80), "/", true)
	f.write(t, span(summary.AgentClaude, "forge-1", 0, 180), forgeRepo, true)
	f.write(t, &summary.SessionSummary{
		SessionID: "dark-1", Agent: summary.AgentCursor, UsageUnavailable: true,
		Turns: []summary.Turn{{Idx: 0, UserMessage: secretText}},
	}, loomRepo, true)

	f.importRecords(t,
		`{"v":1,"kind":"run","run_id":"run-1","ticket":"loom/expose-0001","runtime":"claude-code","agent":"claude-code","session_id":"root-1","started_at":"2026-09-10T09:00:00Z","ended_at":"2026-09-10T10:00:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"x-root","run_id":"run-1","execution_kind":"root","agent":"claude-code","session_id":"root-1","started_at":"2026-09-10T09:00:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"x-try-1","run_id":"run-1","parent_execution_id":"x-root","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"try-1","started_at":"2026-09-10T09:10:00Z","outcome":"failed"}`,
		`{"v":1,"kind":"execution","execution_id":"x-try-2","run_id":"run-1","parent_execution_id":"x-root","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":2,"agent":"claude-code","session_id":"try-2","started_at":"2026-09-10T09:20:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"x-orphan","run_id":"run-1","parent_execution_id":"nobody","execution_kind":"lens","lens":"security","round":1,"attempt":1,"agent":"codex-cli","session_id":"orphan-1","started_at":"2026-09-10T09:41:00Z","outcome":"completed"}`,
	)
	if err := st.SetLastSweep(sessionsBase.Add(5 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	return f
}

// importRecords folds execution records from a file, as the sweep does.
func (f *sessionsFixture) importRecords(t *testing.T, lines ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "executions.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	info, err := r.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ImportExecutions(context.Background(), path, r, info.Size(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// runDocument runs cmd and decodes what it printed, nil for nothing.
func runDocument[T any](t *testing.T, cmd *cobra.Command, args ...string) (*T, string, error) {
	t.Helper()
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := cmd.Execute()
	if out.Len() == 0 {
		return nil, "", err
	}
	doc := new(T)
	if jsonErr := json.Unmarshal(out.Bytes(), doc); jsonErr != nil {
		t.Fatalf("output is not one JSON document: %v\n%s", jsonErr, out.String())
	}
	return doc, out.String(), err
}

func listSessions(t *testing.T, args ...string) (*sessionreport.Sessions, string) {
	t.Helper()
	doc, out, err := runDocument[sessionreport.Sessions](t, newSessionsCmd(), args...)
	if err != nil {
		t.Fatalf("sessions %v: %v\n%s", args, err, out)
	}
	return doc, out
}

func sessionIDs(doc *sessionreport.Sessions) string {
	var ids []string
	for _, s := range doc.Sessions {
		ids = append(ids, s.SessionID)
	}
	return strings.Join(ids, " ")
}

func eventIDs(doc *sessionreport.Report) string {
	var ids []string
	for _, e := range doc.Events {
		ids = append(ids, e.ID)
	}
	return strings.Join(ids, " ")
}

func sessionByID(t *testing.T, doc *sessionreport.Sessions, id string) sessionreport.Session {
	t.Helper()
	i := slices.IndexFunc(doc.Sessions, func(s sessionreport.Session) bool { return s.SessionID == id })
	if i < 0 {
		t.Fatalf("no session %s in %s", id, sessionIDs(doc))
	}
	return doc.Sessions[i]
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSessionsListsSelectedProjects(t *testing.T) {
	seedSessions(t)
	doc, out := listSessions(t, "--project", "loom", "--project", "ticket")

	if doc.State != sessionreport.StateOK || doc.Reason != nil || *doc.Total != 8 || doc.NextCursor != nil {
		t.Fatalf("state %s reason %v total %d next %v", doc.State, doc.Reason, *doc.Total, doc.NextCursor)
	}
	// Oldest first, the untimed one last; forge's and the unattributed session
	// are not selected.
	if got, want := sessionIDs(doc), "root-1 try-1 try-2 tick-1 orphan-1 child-1 solo-1 dark-1"; got != want {
		t.Fatalf("sessions = %s, want %s", got, want)
	}
	if got, want := asJSON(t, doc.Projects), `[{"project":"loom","sessions":6,"sessions_in_range":6},{"project":"ticket","sessions":2,"sessions_in_range":2}]`; got != want {
		t.Errorf("projects = %s, want %s", got, want)
	}
	// stray-1 and the three whose checkout is gone.
	if c := doc.Coverage; c.Untimed != 1 || c.Unattributed != 4 || c.LastSweepAt == nil || !c.LastSweepAt.Equal(sessionsBase.Add(5*time.Hour)) {
		t.Errorf("coverage = %+v", c)
	}
	if strings.Contains(out, secretText) {
		t.Errorf("the list carries message or tool result text:\n%s", out)
	}

	root := sessionByID(t, doc, "root-1")
	if root.Agent != "claude-code" || *root.Project != "loom" || *root.Title != "Expose sessions" || *root.Model != "claude-opus-5" ||
		*root.DurationMs != 3_600_000 || root.Turns != 1 || root.ToolCalls != 3 || root.Errors != 1 || !root.Compacted ||
		*root.Tokens != (sessionreport.Tokens{Input: 100, Output: 40, CacheRead: 7}) || root.Parent != nil {
		t.Errorf("root-1 = %s", asJSON(t, root))
	}
	if got, want := asJSON(t, root.Tickets), `[{"id":"loom/expose-0001","basis":["run","commit"]}]`; got != want {
		t.Errorf("root-1 tickets = %s, want %s", got, want)
	}
	if len(root.Commits) != 1 || root.Commits[0].Hash != "abc1234" || *root.Commits[0].Ticket != "loom/expose-0001" {
		t.Errorf("root-1 commits = %s", asJSON(t, root.Commits))
	}
	d := root.Transcript
	if d.Received.State != sessionreport.FilePresent || *d.Received.Bytes != 10 || !*d.SummaryCurrent ||
		d.Staged.State != sessionreport.FilePresent || *d.Staged.Bytes != 25 || *d.Staged.ShippedBytes != 10 || *d.Staged.PendingBytes != 15 {
		t.Errorf("root-1 delivery = %s", asJSON(t, d))
	}

	all, _ := listSessions(t)
	if *all.Total != 10 || len(all.Projects) != 3 {
		t.Errorf("every session: total %d projects %s, want 10 over three", *all.Total, asJSON(t, all.Projects))
	}
}

func TestSessionsKeepRetriesAndAbsentRunsApart(t *testing.T) {
	seedSessions(t)
	doc, out := listSessions(t, "--project", "loom", "--project", "ticket")

	// Two attempts of one stage are two sessions, each under its own
	// execution. Their checkout is gone, so only the run ties them to loom.
	for id, want := range map[string]struct {
		attempt int
		outcome string
	}{"try-1": {1, "failed"}, "try-2": {2, "completed"}} {
		s := sessionByID(t, doc, id)
		if len(s.Runs) != 1 {
			t.Fatalf("%s runs = %s, want one", id, asJSON(t, s.Runs))
		}
		r := s.Runs[0]
		if r.RunID != "run-1" || *r.ExecutionID != "x-"+id || *r.Kind != "stage" || *r.Stage != "work" ||
			*r.StageOccurrence != 1 || *r.Attempt != want.attempt || *r.Outcome != want.outcome ||
			r.TranscriptBasis != "declared" || r.Unresolved {
			t.Errorf("%s run = %s", id, asJSON(t, r))
		}
		if s.Project != nil || asJSON(t, s.Tickets) != `[{"id":"loom/expose-0001","basis":["run"]}]` {
			t.Errorf("%s project = %v tickets = %s", id, s.Project, asJSON(t, s.Tickets))
		}
	}

	// A lens under an undeclared parent is this run's, and unplaced in it.
	if r := sessionByID(t, doc, "orphan-1").Runs; len(r) != 1 || !r[0].Unresolved || *r[0].Lens != "security" || *r[0].Round != 1 {
		t.Errorf("orphan-1 runs = %s", asJSON(t, r))
	}

	// child-1 is one of tick-1's two runs' and nothing says which: listed under
	// both as unresolved, and tied to neither's ticket.
	child := sessionByID(t, doc, "child-1")
	if len(child.Runs) != 2 || !child.Runs[0].Unresolved || !child.Runs[1].Unresolved || len(child.Tickets) != 0 {
		t.Errorf("child-1 runs = %s tickets = %s", asJSON(t, child.Runs), asJSON(t, child.Tickets))
	}
	if child.Parent == nil || child.Parent.Agent != "codex-cli" || child.Parent.SessionID != "tick-1" {
		t.Errorf("child-1 parent = %v", child.Parent)
	}

	// No run and no qualified ticket: empty lists, whatever else overlaps it.
	solo := sessionByID(t, doc, "solo-1")
	if len(solo.Runs) != 0 || len(solo.Tickets) != 0 {
		t.Errorf("solo-1 runs = %s tickets = %s", asJSON(t, solo.Runs), asJSON(t, solo.Tickets))
	}
	if len(solo.Commits) != 1 || solo.Commits[0].Ticket != nil {
		t.Errorf("solo-1 commits = %s, want one with no ticket", asJSON(t, solo.Commits))
	}
	for _, key := range []string{`"runs": null`, `"tickets": null`, `"commits": null`} {
		if strings.Contains(out, key) {
			t.Errorf("output renders %s", key)
		}
	}
}

func TestSessionsReportMissingTelemetryAsUnknown(t *testing.T) {
	f := seedSessions(t)
	doc, _ := listSessions(t, "--project", "loom")

	dark := sessionByID(t, doc, "dark-1")
	if dark.Tokens != nil || dark.Start != nil || dark.End != nil || dark.DurationMs != nil || dark.Turns != 1 {
		t.Errorf("dark-1 = %s, want null usage and times", asJSON(t, dark))
	}
	solo := sessionByID(t, doc, "solo-1").Transcript
	if solo.Received.State != sessionreport.FileAbsent || solo.Received.Bytes != nil || solo.SummaryCurrent != nil ||
		solo.Staged.State != sessionreport.FileAbsent || solo.Staged.PendingBytes != nil {
		t.Errorf("solo-1 delivery = %s, want absent and null", asJSON(t, solo))
	}

	// Bytes received since the fold leave the summary behind its transcript,
	// and a ship cursor that cannot be read is not one with nothing pending.
	writeSized(t, filepath.Join(f.home, "received", "claude-code", "slug", "root-1.jsonl"), 25)
	shipCursor := filepath.Join(f.home, "transport", "cursors", "ship", "claude-code", "root-1.cursor")
	if err := os.WriteFile(shipCursor, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, _ = listSessions(t, "--project", "loom")
	d := sessionByID(t, doc, "root-1").Transcript
	if *d.SummaryCurrent || d.Staged.State != sessionreport.FileUnreadable || d.Staged.Error == nil || d.Staged.PendingBytes != nil {
		t.Errorf("root-1 delivery = %s", asJSON(t, d))
	}

	rep, _, err := runDocument[sessionreport.Report](t, newSessionReportCmd(), "--agent", "cursor-cli", "--session", "dark-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Events) != 1 || rep.Events[0].At != nil || rep.Events[0].DurationMs != nil ||
		rep.Events[0].Turn.Tokens != nil || rep.Coverage.UntimedEvents != 1 {
		t.Errorf("dark-1 events = %s coverage = %+v", asJSON(t, rep.Events), rep.Coverage)
	}
}

func TestSessionsRangeSelectsOverlap(t *testing.T) {
	seedSessions(t)
	for _, c := range []struct{ since, until, want string }{
		// Started before and ended after; ended exactly at since; tick-1 starts
		// exactly at until, which is out.
		{"2026-09-10T09:20:00Z", "2026-09-10T09:30:00Z", "root-1 try-1 try-2"},
		{"2026-09-10T09:20:00.001Z", "2026-09-10T09:30:00.001Z", "root-1 try-2 tick-1"},
		{"2026-09-10T11:30:00Z", "2026-09-10T11:31:00Z", "tick-1"},
		{"2026-09-10T10:30:00Z", "", "tick-1 solo-1"},
		{"", "2026-09-10T09:10:00Z", "root-1"},
	} {
		doc, _ := listSessions(t, "--project", "loom", "--project", "ticket", "--since", c.since, "--until", c.until)
		if got := sessionIDs(doc); got != c.want {
			t.Errorf("[%s, %s) = %s, want %s", c.since, c.until, got, c.want)
		}
		if doc.Coverage.Untimed != 1 || doc.Projects[0].Sessions != 6 {
			t.Errorf("[%s, %s) untimed = %d loom = %+v", c.since, c.until, doc.Coverage.Untimed, doc.Projects[0])
		}
	}
}

func TestSessionsPageWithoutLossOrRepeats(t *testing.T) {
	seedSessions(t)
	whole, _ := listSessions(t)
	var pages []string
	args := []string{"--limit", "3"}
	for {
		doc, _ := listSessions(t, args...)
		if *doc.Total != 10 || len(doc.Sessions) > 3 {
			t.Fatalf("page total = %d, holds %d", *doc.Total, len(doc.Sessions))
		}
		pages = append(pages, sessionIDs(doc))
		if doc.NextCursor == nil {
			break
		}
		if len(pages) > 10 {
			t.Fatal("paging does not end")
		}
		args = []string{"--limit", "3", "--cursor", *doc.NextCursor}
	}
	if joined := strings.Join(pages, " "); joined != sessionIDs(whole) {
		t.Errorf("pages = %s, want %s", joined, sessionIDs(whole))
	}

	first, _ := listSessions(t, "--limit", "1")
	report := []string{"--agent", "claude-code", "--session", "root-1"}
	for _, c := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		{"junk cursor", newSessionsCmd(), []string{"--cursor", "junk"}},
		{"another list's cursor", newSessionReportCmd(), append(report, "--cursor", *first.NextCursor)},
		{"limit of none", newSessionsCmd(), []string{"--limit", "0"}},
		{"limit past the maximum", newSessionsCmd(), []string{"--limit", "1001"}},
		{"empty project", newSessionsCmd(), []string{"--project", ""}},
		{"unparseable since", newSessionsCmd(), []string{"--since", "yesterday"}},
		{"empty range", newSessionsCmd(), []string{"--since", "2026-09-10", "--until", "2026-09-10"}},
	} {
		if doc, _, err := runDocument[map[string]any](t, c.cmd, c.args...); err == nil || doc != nil {
			t.Errorf("%s: doc = %v err = %v, want an error and no document", c.name, doc, err)
		}
	}
}

func TestSessionReportFollowsOneSession(t *testing.T) {
	seedSessions(t)
	report := func(args ...string) (*sessionreport.Report, string) {
		t.Helper()
		doc, out, err := runDocument[sessionreport.Report](t, newSessionReportCmd(),
			append([]string{"--agent", "claude-code", "--session", "root-1"}, args...)...)
		if err != nil {
			t.Fatalf("session-report %v: %v", args, err)
		}
		return doc, out
	}

	doc, out := report()
	list, _ := listSessions(t, "--project", "loom")
	if asJSON(t, doc.Session) != asJSON(t, sessionByID(t, list, "root-1")) {
		t.Errorf("the report's session differs from the list's:\n%s", asJSON(t, doc.Session))
	}
	if strings.Contains(out, secretText) {
		t.Errorf("the report carries message or tool result text:\n%s", out)
	}
	if got, want := asJSON(t, doc.ToolUsage), `[{"kind":"bash","calls":2,"errors":1,"timed_calls":1,"total_ms":60000},{"kind":"read","calls":1,"errors":0,"timed_calls":1,"total_ms":0}]`; got != want {
		t.Errorf("tool usage = %s, want %s", got, want)
	}
	// The untimed call and dispatch come last.
	const whole = "turn:0 tool_call:0 error:0 compaction:0 tool_call:1 commit:abc1234 tool_call:2 subagent:0"
	if got := eventIDs(doc); got != whole || *doc.TotalEvents != 8 || doc.Coverage.UntimedEvents != 2 {
		t.Fatalf("events = %s total = %d untimed = %d", got, *doc.TotalEvents, doc.Coverage.UntimedEvents)
	}
	if e := doc.Events[1]; *e.ToolCall.KeyArg != "go test ./..." || *e.ToolCall.ExitCode != 1 || !e.ToolCall.IsError || *e.DurationMs != 60_000 || *e.TurnIdx != 0 {
		t.Errorf("tool_call:0 = %s", asJSON(t, e))
	}
	if e := doc.Events[4]; e.DurationMs != nil {
		t.Errorf("tool_call:1 duration = %d, want null", *e.DurationMs)
	}

	// The turn covers the range and the call ends inside it; the untimed stay
	// out, and the session's own figures stay whole.
	ranged, _ := report("--since", "2026-09-10T09:05:30Z", "--until", "2026-09-10T09:40:00Z")
	if got := eventIDs(ranged); got != "turn:0 tool_call:0 error:0" || ranged.Coverage.UntimedEvents != 2 {
		t.Errorf("ranged events = %s untimed = %d", got, ranged.Coverage.UntimedEvents)
	}
	if asJSON(t, ranged.ToolUsage) != asJSON(t, doc.ToolUsage) {
		t.Errorf("ranged tool usage = %s", asJSON(t, ranged.ToolUsage))
	}

	var pages []string
	for args := []string{"--limit", "3"}; ; {
		p, _ := report(args...)
		pages = append(pages, eventIDs(p))
		if p.NextCursor == nil || len(pages) > 5 {
			break
		}
		args = []string{"--limit", "3", "--cursor", *p.NextCursor}
	}
	if got := strings.Join(pages, " "); got != whole || len(pages) != 3 {
		t.Errorf("pages = %v", pages)
	}
}

// The joins docs/session-report.md gives reach the existing reports.
func TestSessionsCorrelateWithRunAndCostReports(t *testing.T) {
	f := seedSessions(t)
	list, _ := listSessions(t, "--project", "loom", "--project", "ticket")

	root := sessionByID(t, list, "root-1")
	out, err := runRunReport(t, "--db", f.db, "--run", root.Runs[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	var run runreport.Report
	if err := json.Unmarshal([]byte(out), &run); err != nil {
		t.Fatal(err)
	}
	if ref := run.Run.Transcript; ref.Agent != root.Agent || ref.SessionID != root.SessionID {
		t.Errorf("run-report transcript = %+v, want root-1", ref)
	}

	out, err = runCostReport(t, "--db", f.db)
	if err != nil {
		t.Fatal(err)
	}
	var cost workreport.CostReport
	if err := json.Unmarshal([]byte(out), &cost); err != nil {
		t.Fatal(err)
	}
	ticketAt := map[string]string{}
	for _, r := range cost.Runs {
		ticketAt[r.Agent+" "+r.SessionID+" "+r.InvokedAt] = r.Ticket
	}
	tick := sessionByID(t, list, "tick-1")
	if len(tick.Runs) != 2 {
		t.Fatalf("tick-1 runs = %s, want its two invocations", asJSON(t, tick.Runs))
	}
	for _, r := range tick.Runs {
		// cost-report prints whole seconds.
		started, err := time.Parse(time.RFC3339Nano, *r.StartedAt)
		if err != nil {
			t.Fatal(err)
		}
		if got := ticketAt[tick.Agent+" "+tick.SessionID+" "+started.Format(time.RFC3339)]; got != *r.Ticket {
			t.Errorf("cost-report has %q for %s at %s, want %s", got, r.RunID, *r.StartedAt, *r.Ticket)
		}
	}
}

// A run no record declared is known from its executions alone, and is still
// the run its sessions belong to.
func TestSessionsListRunsKnownOnlyFromExecutions(t *testing.T) {
	f := seedSessions(t)
	f.write(t, span(summary.AgentClaude, "lost-1", 0, 10), "/", true)
	f.write(t, span(summary.AgentClaude, "lost-2", 10, 20), "/", true)
	f.importRecords(t,
		`{"v":1,"kind":"execution","execution_id":"y-root","run_id":"run-lost","execution_kind":"root","agent":"claude-code","session_id":"lost-1","started_at":"2026-09-10T09:00:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"y-try-2","run_id":"run-lost","parent_execution_id":"y-root","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":2,"agent":"claude-code","session_id":"lost-2","started_at":"2026-09-10T09:10:00Z"}`,
	)
	doc, _ := listSessions(t)
	for id, execution := range map[string]string{"lost-1": "y-root", "lost-2": "y-try-2"} {
		s := sessionByID(t, doc, id)
		if len(s.Runs) != 1 || len(s.Tickets) != 0 {
			t.Fatalf("%s runs = %s tickets = %s, want one and none", id, asJSON(t, s.Runs), asJSON(t, s.Tickets))
		}
		if r := s.Runs[0]; r.RunID != "run-lost" || *r.ExecutionID != execution || r.Ticket != nil ||
			r.Origin != "record" || r.TranscriptBasis != "declared" || r.Unresolved {
			t.Errorf("%s run = %s", id, asJSON(t, r))
		}
	}
	if r := sessionByID(t, doc, "lost-2").Runs[0]; *r.Stage != "work" || *r.Attempt != 2 {
		t.Errorf("lost-2 run = %s", asJSON(t, r))
	}
	if _, err := runRunReport(t, "--db", f.db, "--run", "run-lost"); err != nil {
		t.Errorf("run-report: %v", err)
	}
}

// The store holds the start of the session that made a commit where its call
// carried no time, which is not when the commit was made.
func TestSessionsReportAnUntimedCommitAsUntimed(t *testing.T) {
	f := seedSessions(t)
	commit := func(hash string, at time.Time) summary.ToolCall {
		return summary.ToolCall{
			Kind: summary.KindBash, ToolName: "Bash", KeyArg: "git commit", StartedAt: at,
			ResultSummary: "[main " + hash + "] [loom/late-0004] Change " + hash,
		}
	}
	late := span(summary.AgentClaude, "late-1", 0, 60)
	late.ToolCalls = []summary.ToolCall{
		commit("aaa1111", time.Time{}),
		// The same commit read twice, timed once.
		commit("ccc3333", time.Time{}),
		commit("ccc3333", sessionsBase.Add(20*time.Minute)),
	}
	f.write(t, late, "/", true)
	// Attributed to its parent, whose start is not the time stored for it.
	sub := span(summary.AgentClaude, "agent-late", 30, 40)
	sub.ParentSessionID, sub.SpawnDepth = "late-1", 1
	sub.ToolCalls = []summary.ToolCall{commit("bbb2222", time.Time{})}
	f.write(t, sub, "/", true)

	report := []string{"--agent", "claude-code", "--session", "late-1"}
	doc, _, err := runDocument[sessionreport.Report](t, newSessionReportCmd(), report...)
	if err != nil {
		t.Fatal(err)
	}
	var commits []string
	for _, c := range doc.Session.Commits {
		at := "null"
		if c.CommittedAt != nil {
			at = c.CommittedAt.Format(time.TimeOnly)
		}
		commits = append(commits, c.Hash+" "+at)
	}
	if got, want := strings.Join(commits, ", "), "ccc3333 09:20:00, aaa1111 null, bbb2222 null"; got != want {
		t.Errorf("commits = %s, want %s", got, want)
	}
	if got, want := eventIDs(doc), "turn:0 tool_call:2 commit:ccc3333 tool_call:0 tool_call:1 commit:aaa1111 commit:bbb2222"; got != want || doc.Coverage.UntimedEvents != 4 {
		t.Errorf("events = %s untimed = %d, want %s and 4", got, doc.Coverage.UntimedEvents, want)
	}
	doc, _, err = runDocument[sessionreport.Report](t, newSessionReportCmd(), append(report, "--until", "2026-09-10T09:01:00Z")...)
	if err != nil {
		t.Fatal(err)
	}
	if got := eventIDs(doc); got != "turn:0" {
		t.Errorf("events in the first minute = %s, want the turn alone", got)
	}
}

// One project tk cannot open costs its own attribution and no other's; a
// configuration it cannot read costs every one.
func TestSessionsKeepOneBadCheckoutToItself(t *testing.T) {
	seedSessions(t)
	store := os.Getenv("TK_STORE_ROOT")
	// A file where tk expects the project's directory.
	writeSized(t, filepath.Join(store, "tickets", "forge"), 1)

	doc, _ := listSessions(t, "--project", "loom", "--project", "forge")
	if doc.Projects[0].Sessions != 6 || doc.Projects[1].Sessions != 0 {
		t.Errorf("projects = %+v", doc.Projects)
	}
	if c := doc.Coverage; c.CheckoutsFailed != 1 || c.CheckoutError == nil || !strings.Contains(*c.CheckoutError, "forge") || c.Unattributed != 5 {
		t.Errorf("coverage = %s", asJSON(t, c))
	}
	rep, _, err := runDocument[sessionreport.Report](t, newSessionReportCmd(), "--agent", "claude-code", "--session", "forge-1")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Session.Project != nil || rep.Coverage.CheckoutsFailed != 1 {
		t.Errorf("forge-1 project = %v coverage = %s", rep.Session.Project, asJSON(t, rep.Coverage))
	}

	if err := os.WriteFile(filepath.Join(store, "config.yaml"), []byte("projects: [half-written"), 0o644); err != nil {
		t.Fatal(err)
	}
	un, _, err := runDocument[sessionreport.Sessions](t, newSessionsCmd())
	if err == nil || un.State != sessionreport.StateUnavailable || un.Reason.Code != sessionreport.ReasonProjectsUnreadable {
		t.Errorf("unreadable config: state = %s err = %v", un.State, err)
	}
}

// With no --project, a project whose checkouts are all gone is still named.
func TestSessionsNameProjectsKnownOnlyFromTickets(t *testing.T) {
	f := seedSessions(t)
	f.write(t, span(summary.AgentClaude, "weft-1", 0, 10), "/", true)
	f.importRecords(t,
		`{"v":1,"kind":"run","run_id":"run-weft","ticket":"weft/zoo-0005","runtime":"weft","root_transcript":"none","started_at":"2026-09-10T09:00:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"z-root","run_id":"run-weft","execution_kind":"root","started_at":"2026-09-10T09:00:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"z-try-1","run_id":"run-weft","parent_execution_id":"z-root","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"weft-1","started_at":"2026-09-10T09:00:00Z"}`,
	)
	doc, _ := listSessions(t)
	if got := asJSON(t, doc.Projects); !strings.HasSuffix(got, `{"project":"weft","sessions":1,"sessions_in_range":1}]`) || len(doc.Projects) != 4 {
		t.Errorf("projects = %s, want weft named with its one session", got)
	}
}

// On a machine that reads tk through a server there is no local store to check
// a name against, and a checkout that is gone resolves to its directory's name.
func TestSessionsAttributeWithoutALocalStore(t *testing.T) {
	f := seedSessions(t)
	config, err := os.ReadFile(filepath.Join(os.Getenv("TK_STORE_ROOT"), ".ticket", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	os.Unsetenv("TK_STORE_ROOT")
	path := filepath.Join(os.Getenv("HOME"), ".ticket", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("server: https://tk.invalid\n"), config...), 0o644); err != nil {
		t.Fatal(err)
	}
	doc, _ := listSessions(t, "--project", "loom")
	if got, want := sessionIDs(doc), "root-1 try-1 try-2 orphan-1 solo-1 dark-1"; got != want {
		t.Errorf("sessions = %s, want %s", got, want)
	}
	if p := sessionByID(t, doc, "try-1").Project; p == nil || *p != "gone" || doc.Coverage.Unattributed != 1 {
		t.Errorf("try-1 project = %v unattributed = %d", p, doc.Coverage.Unattributed)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	un, _, err := runDocument[sessionreport.Sessions](t, newSessionsCmd(), "--db", f.db)
	if err == nil || un.State != sessionreport.StateUnavailable || un.Reason.Code != sessionreport.ReasonProjectsUnreadable {
		t.Errorf("with no tk config: state = %s err = %v", un.State, err)
	}
}

// Nothing matching, no such session and no answer each read differently, in
// the document and in the exit status, and a failure is one line on stderr.
func TestSessionsOutcomesAreDistinct(t *testing.T) {
	f := seedSessions(t)
	f.st.Close()
	tkEnv := []string{"TK_STORE_ROOT=" + os.Getenv("TK_STORE_ROOT")}
	report := []string{"session-report", "--agent", "claude-code", "--session", "root-1"}

	missing, corrupt, outdated := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(corrupt, "summaries.db"), []byte(strings.Repeat("not a database ", 100)), 0o644); err != nil {
		t.Fatal(err)
	}
	old, err := summaries.Open(filepath.Join(outdated, "summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.DB().Exec(`UPDATE schema_meta SET value = '11' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	for _, c := range []struct {
		name, home string
		env        []string
		args       []string
		state      string
		reason     string
		known      bool
	}{
		{"nothing in range", f.home, tkEnv, []string{"sessions", "--project", "loom", "--since", "2027-01-01"}, sessionreport.StateEmpty, "", true},
		{"unknown project", f.home, tkEnv, []string{"sessions", "--project", "lom"}, sessionreport.StateEmpty, "", false},
		{"missing store", missing, tkEnv, []string{"sessions"}, sessionreport.StateUnavailable, sessionreport.ReasonStoreMissing, false},
		{"corrupt store", corrupt, tkEnv, []string{"sessions"}, sessionreport.StateUnavailable, sessionreport.ReasonStoreUnreadable, false},
		{"outdated store", outdated, tkEnv, []string{"sessions"}, sessionreport.StateUnavailable, sessionreport.ReasonStoreOutdated, false},
		{"no tk store", f.home, nil, []string{"sessions", "--project", "loom"}, sessionreport.StateUnavailable, sessionreport.ReasonProjectsUnreadable, false},
		{"report, missing store", missing, tkEnv, report, sessionreport.StateUnavailable, sessionreport.ReasonStoreMissing, false},
		{"report, no tk store", f.home, nil, report, sessionreport.StateUnavailable, sessionreport.ReasonProjectsUnreadable, false},
		{"report, unknown session", f.home, tkEnv, []string{"session-report", "--agent", "codex-cli", "--session", "root-1"}, sessionreport.StateNotFound, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			stdout, stderr, code := runLoomEnv(t, c.home, c.env, c.args...)
			var doc struct {
				State    string                       `json:"state"`
				Reason   *sessionreport.Reason        `json:"reason"`
				Projects []sessionreport.ProjectCount `json:"projects"`
				Sessions []sessionreport.Session      `json:"sessions"`
				Session  *sessionreport.Session       `json:"session"`
			}
			// The child is a test binary, which prints its verdict on exit 0.
			stdout = strings.TrimSuffix(stdout, "PASS\n")
			if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
				t.Fatalf("stdout is not one JSON document: %v\n%s\nstderr: %s", err, stdout, stderr)
			}
			if doc.State != c.state || doc.Session != nil {
				t.Fatalf("state = %s session = %v, want %s and none\nstderr: %s", doc.State, doc.Session, c.state, stderr)
			}
			if c.state == sessionreport.StateEmpty {
				if code != 0 || stderr != "" || doc.Sessions == nil {
					t.Errorf("exit = %d stderr = %q sessions = %v, want 0, nothing and []", code, stderr, doc.Sessions)
				}
				// A misspelled project has no sessions at all; one with nothing
				// in the range still counts its own.
				if known := doc.Projects[0].Sessions > 0; known != c.known {
					t.Errorf("projects = %+v", doc.Projects)
				}
				return
			}
			if code != 1 || doc.Sessions != nil {
				t.Errorf("exit = %d sessions = %v, want 1 and null", code, doc.Sessions)
			}
			want := fmt.Sprintln("session not found: codex-cli/root-1")
			if c.state == sessionreport.StateUnavailable {
				if doc.Reason == nil || doc.Reason.Code != c.reason {
					t.Fatalf("reason = %+v, want %s", doc.Reason, c.reason)
				}
				want = doc.Reason.Detail + "\n"
			}
			if stderr != want {
				t.Errorf("stderr = %q, want %q", stderr, want)
			}
		})
	}
}
