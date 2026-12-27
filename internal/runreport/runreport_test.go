package runreport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/parse/claudeparse"
	"loom/internal/parse/codexparse"
	"loom/internal/parse/lens"
	"loom/internal/parse/summary"
	"loom/internal/pricing"
	"loom/internal/runs"
	"loom/internal/summaries"
	"loom/internal/workreport"
)

// fixtureRun is the run docs/execution-records.md and
// internal/runs/testdata/executions.jsonl describe: a Claude root, a Claude
// subagent with a Codex child under it, a routed Codex lens, two Weft work
// attempts and a review attempt, a command with no transcript, and a human
// interaction Weft declared.
const (
	fixtureRun     = "0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31"
	fixtureTicket  = "loom/persist-execution-identities-2149"
	rootSession    = "195f819e-1e11-4e08-8c16-a340f512f892"
	agentSession   = "agent-a0e0c89b977fd6273"
	codexSession   = "01a0029b-b39f-7802-8b5f-56ffe644403b"
	lensSession    = "01a0029c-4d61-7f0e-a2b3-9c7d5e1f2a44"
	work1Session   = "2b7d4c1e-8f3a-4e5b-9d6c-1a2b3c4d5e6f"
	work2Session   = "3c8e5d2f-9a4b-4f6c-8e7d-2b3c4d5e6f7a"
	reviewSession  = "4d9f6e3a-0b5c-4a7d-9f8e-3c4d5e6f7a8b"
	lensDispatchID = "toolu_01Wq9LensSecurityR1"
	claudeModel    = "claude-opus-5"
	codexModel     = "gpt-5.6-sol"
)

var runStart = time.Date(2026, 9, 10, 17, 2, 11, 0, time.UTC)

func at(hhmmss string) time.Time {
	t, err := time.Parse("15:04:05", hhmmss)
	if err != nil {
		panic(err)
	}
	return time.Date(2026, 9, 10, t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
}

func openStore(t *testing.T) (*summaries.Store, string) {
	t.Helper()
	return openStoreAt(t, filepath.Join(t.TempDir(), "summaries.db"))
}

func openStoreAt(t *testing.T, path string) (*summaries.Store, string) {
	t.Helper()
	st, err := summaries.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func importFile(t *testing.T, st *summaries.Store, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportExecutions(context.Background(), path, f, info.Size(), info.ModTime()); err != nil {
		t.Fatalf("import %s: %v", path, err)
	}
}

func importLines(t *testing.T, st *summaries.Store, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "executions.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	importFile(t, st, path)
	return path
}

func writeSession(t *testing.T, st *summaries.Store, sum *summary.SessionSummary) {
	t.Helper()
	if err := st.WriteSummary(context.Background(), sum, summaries.SourceInfo{Project: "loom"}); err != nil {
		t.Fatal(err)
	}
}

func workInvocation(ticket string) string {
	return "<command-message>work</command-message>\n<command-name>/work</command-name>\n<command-args>" + ticket + "</command-args>"
}

// notification is the shape a Claude lens verdict comes back in.
func notification(dispatchID, body string) string {
	return "<task-notification><tool-use-id>" + dispatchID + "</tool-use-id><result>```json\n" + body + "\n```</result></task-notification>"
}

// oneTurn is a child session with one metered turn and one tool call.
func oneTurn(agent summary.Agent, sessionID, model string, start, end time.Time, input, cacheRead, output int64, kind summary.ToolKind, toolMs int64) *summary.SessionSummary {
	return &summary.SessionSummary{
		SessionID: sessionID,
		Agent:     agent,
		StartTime: start,
		EndTime:   end,
		Turns: []summary.Turn{{
			Idx: 0, UserMessage: "review", AssistantText: "fine", StartedAt: start, EndedAt: end,
			Model: model, InputTokens: input, CacheReadTokens: cacheRead, OutputTokens: output,
		}},
		ToolCalls: []summary.ToolCall{{TurnIdx: 0, Kind: kind, ToolName: string(kind), StartedAt: start, DurationMs: toolMs}},
	}
}

func codexLensSession(t *testing.T, sessionID, lensName, text string, start time.Time) *summary.SessionSummary {
	t.Helper()
	fenced := "```json\n" + `{"lens":"` + lensName + `","verdict":"satisfied","summary":"` + text + `","context":{"state":"clean","received":[]},"criteria":[],"findings":[]}` + "\n```"
	records := []map[string]any{
		{"timestamp": start.Format(time.RFC3339Nano), "type": "session_meta", "payload": map[string]any{
			"id": sessionID, "timestamp": start.Format(time.RFC3339Nano), "cwd": "/tmp/lens", "cli_version": "0.160.0", "source": "cli", "model_provider": "openai",
		}},
		{"timestamp": start.Add(time.Second).Format(time.RFC3339Nano), "type": "turn_context", "payload": map[string]any{
			"turn_id": "t1", "cwd": "/tmp/lens", "model": codexModel, "effort": "high",
		}},
		{"timestamp": start.Add(2 * time.Second).Format(time.RFC3339Nano), "type": "response_item", "payload": map[string]any{
			"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "review"}},
		}},
		{"timestamp": start.Add(3 * time.Second).Format(time.RFC3339Nano), "type": "response_item", "payload": map[string]any{
			"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": fenced}},
		}},
	}
	var lines []string
	for _, record := range records {
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(raw))
	}
	sum, err := codexparse.Parse(bytes.NewBufferString(strings.Join(lines, "\n") + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// rootSessionSummary is the fixture run's own transcript: the /work
// invocation, a human turn, the lens verdict coming back, and a second /work
// invocation after the run ended that bounds the parent-only span.
func rootSessionSummary() *summary.SessionSummary {
	verdict := notification(lensDispatchID, `{"lens": "security", "verdict": "satisfied", "summary": "No exposure."}`)
	sum := &summary.SessionSummary{
		SessionID: rootSession,
		Agent:     summary.AgentClaude,
		StartTime: runStart,
		EndTime:   at("17:50:00"),
		Turns: []summary.Turn{
			{
				Idx: 0, UserMessage: workInvocation(fixtureTicket),
				AssistantText: "dispatching (" + fixtureTicket + " round 1): security",
				StartedAt:     runStart, EndedAt: runStart.Add(time.Minute),
				Model: claudeModel, Effort: "high", CLIVersion: "2.1.0",
				InputTokens: 100, OutputTokens: 50, CacheReadTokens: 900, CacheCreationTokens: 300, CacheCreation1hTokens: 100,
			},
			{
				Idx: 1, UserMessage: "carry on", AssistantText: "working",
				StartedAt: at("17:10:00"), EndedAt: at("17:12:00"),
				Model: claudeModel, Effort: "high", CLIVersion: "2.1.0",
				InputTokens: 200, OutputTokens: 80, CacheReadTokens: 1200,
			},
			{
				Idx: 2, UserMessage: verdict, AssistantText: "merged",
				StartedAt: at("17:16:00"), EndedAt: at("17:17:00"),
				Model: claudeModel, InputTokens: 50, OutputTokens: 10,
			},
			{
				Idx: 3, UserMessage: workInvocation("loom/other-0001"), AssistantText: "next",
				StartedAt: at("17:45:00"), EndedAt: at("17:46:00"),
				Model: claudeModel, InputTokens: 999, OutputTokens: 999,
			},
		},
		ToolCalls: []summary.ToolCall{
			{TurnIdx: 0, CallID: "toolu_read", Kind: summary.KindRead, ToolName: "Read", StartedAt: at("17:02:30"), DurationMs: 500},
			{TurnIdx: 0, CallID: lensDispatchID, Kind: summary.KindTask, ToolName: "Agent", KeyArg: "security lens review", StartedAt: at("17:03:00"), DurationMs: 200000},
			{TurnIdx: 1, CallID: "toolu_bash", Kind: summary.KindBash, ToolName: "Bash", KeyArg: "go test", StartedAt: at("17:11:00"), DurationMs: 1000, IsError: true},
			{TurnIdx: 3, CallID: "toolu_later", Kind: summary.KindRead, ToolName: "Read", StartedAt: at("17:45:30"), DurationMs: 100},
		},
		Errors: []summary.ErrorEvent{
			{TurnIdx: 0, Source: "stop_hook", Time: at("17:03:00")},
			{TurnIdx: 1, Source: "api_error", Time: at("17:11:00")},
			{TurnIdx: 1, Source: "tool_error", Time: at("17:11:30")},
			{TurnIdx: 1, Source: "turn_aborted", Time: at("17:12:00")},
			{TurnIdx: 3, Source: "api_error", Time: at("17:45:00")},
		},
	}
	for _, b := range lens.Extract(verdict) {
		sum.LensResponses = append(sum.LensResponses, summary.LensResponse{
			TurnIdx: 2, Origin: summary.OriginTaskNotification, DispatchID: lensDispatchID, SourceLine: 5, At: at("17:16:00"), Block: b,
		})
	}
	return sum
}

// fixture folds the record fixture and every session but the review stage's,
// which stays missing so partial coverage has something to name.
func fixture(t *testing.T) (*summaries.Store, string) {
	t.Helper()
	return fixtureAt(t, filepath.Join(t.TempDir(), "summaries.db"))
}

func fixtureAt(t *testing.T, path string) (*summaries.Store, string) {
	t.Helper()
	st, path := openStoreAt(t, path)
	importFile(t, st, filepath.Join("..", "runs", "testdata", "executions.jsonl"))
	writeSession(t, st, rootSessionSummary())
	writeSession(t, st, oneTurn(summary.AgentClaude, agentSession, claudeModel, at("17:05:40"), at("17:08:00"), 1000, 0, 200, summary.KindBash, 3000))
	codex := oneTurn(summary.AgentCodex, codexSession, codexModel, at("17:06:00"), at("17:08:00"), 1000, 600, 100, summary.KindBash, 2000)
	codex.Errors = []summary.ErrorEvent{{TurnIdx: 0, Source: "exec_error", Time: at("17:07:00")}}
	writeSession(t, st, codex)
	writeSession(t, st, oneTurn(summary.AgentCodex, lensSession, codexModel, at("17:12:00"), at("17:15:00"), 500, 100, 50, summary.KindBash, 1500))
	writeSession(t, st, oneTurn(summary.AgentClaude, work1Session, claudeModel, at("17:20:00"), at("17:24:00"), 300, 0, 30, summary.KindEdit, 700))
	writeSession(t, st, oneTurn(summary.AgentClaude, work2Session, claudeModel, at("17:25:00"), at("17:33:00"), 400, 0, 40, summary.KindEdit, 800))
	return st, path
}

func build(t *testing.T, st *summaries.Store, runID string) *Report {
	t.Helper()
	run, err := runs.Load(st.DB(), runID)
	if err != nil {
		t.Fatal(err)
	}
	table, err := pricing.Default()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Build(st.DB(), run, table)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func execution(t *testing.T, rep *Report, id string) ExecutionMetrics {
	t.Helper()
	for _, e := range rep.Executions {
		if e.ExecutionID == id {
			return e
		}
	}
	t.Fatalf("no execution %s in report", id)
	return ExecutionMetrics{}
}

func deref(p *float64) float64 {
	if p == nil {
		return -1
	}
	return *p
}

func ids(list []ExecutionMetrics) []string {
	var out []string
	for _, e := range list {
		out = append(out, e.ExecutionID)
	}
	return out
}

func tokens(t *testing.T, m Metrics, runtime string) Tokens {
	t.Helper()
	tok := m.TokensByRuntime[runtime]
	if tok == nil {
		t.Fatalf("no %s tokens in %+v", runtime, m.TokensByRuntime)
	}
	return *tok
}

func TestReportingCutoffBoundsDeclaredRootSpan(t *testing.T) {
	st, _ := openStore(t)
	const (
		runID   = "run-cutoff"
		ticket  = "loom/cutoff-0001"
		session = "sess-cutoff"
	)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"`+runID+`","ticket":"`+ticket+`","runtime":"claude-code","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:00:00Z","ended_at":"2026-09-10T10:10:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T10:10:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-cutoff","run_id":"`+runID+`","execution_kind":"root","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:00:00Z","ended_at":"2026-09-10T10:10:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
	sum := &summary.SessionSummary{
		SessionID: session,
		Agent:     summary.AgentClaude,
		StartTime: begin,
		EndTime:   begin.Add(40 * time.Minute),
		Turns: []summary.Turn{
			{Idx: 0, UserMessage: workInvocation(ticket), AssistantText: "working", StartedAt: begin, EndedAt: begin.Add(time.Minute), Model: claudeModel, InputTokens: 100, OutputTokens: 10},
			{Idx: 1, UserMessage: "finish the run", AssistantText: "done", StartedAt: begin.Add(10 * time.Minute), EndedAt: begin.Add(12 * time.Minute), Model: claudeModel, InputTokens: 200, OutputTokens: 20},
			{Idx: 2, UserMessage: "follow-up one", AssistantText: "later", StartedAt: begin.Add(20 * time.Minute), EndedAt: begin.Add(21 * time.Minute), Model: claudeModel, InputTokens: 300, OutputTokens: 30},
			{Idx: 3, UserMessage: "follow-up two", AssistantText: "later still", StartedAt: begin.Add(30 * time.Minute), EndedAt: begin.Add(31 * time.Minute), Model: claudeModel, InputTokens: 400, OutputTokens: 40},
		},
		ToolCalls: []summary.ToolCall{
			{TurnIdx: 0, Kind: summary.KindRead, ToolName: "Read", StartedAt: begin.Add(time.Minute), DurationMs: 100},
			{TurnIdx: 1, Kind: summary.KindBash, ToolName: "Bash", StartedAt: begin.Add(11 * time.Minute), DurationMs: 200},
			{TurnIdx: 2, Kind: summary.KindRead, ToolName: "Read", StartedAt: begin.Add(20 * time.Minute), DurationMs: 300},
			{TurnIdx: 3, Kind: summary.KindRead, ToolName: "Read", StartedAt: begin.Add(30 * time.Minute), DurationMs: 400},
		},
	}
	writeSession(t, st, sum)

	first := build(t, st, runID)
	second := build(t, st, runID)
	for _, rep := range []*Report{first, second} {
		parent := rep.Metrics.Parent
		if parent.Turns != 2 || parent.ToolCalls != 2 || parent.TotalTokens != 330 || parent.HumanInteractions != 1 {
			t.Errorf("parent after cutoff = %d turns %d calls %d tokens %d human interactions, want 2/2/330/1",
				parent.Turns, parent.ToolCalls, parent.TotalTokens, parent.HumanInteractions)
		}
		if rep.Time.RootSpan != RootSpanInvocationCutoff {
			t.Errorf("time.root_span = %q, want %q", rep.Time.RootSpan, RootSpanInvocationCutoff)
		}
	}
	if !reflect.DeepEqual(first.Metrics.Parent, second.Metrics.Parent) {
		t.Errorf("subsequent read changed parent metrics:\n%+v\n%+v", first.Metrics.Parent, second.Metrics.Parent)
	}

	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-next","ticket":"loom/next-0001","runtime":"claude-code","agent":"claude-code","session_id":"sess-next","started_at":"2026-09-10T11:00:00Z","ended_at":"2026-09-10T11:30:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T11:30:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-next","run_id":"run-next","execution_kind":"root","agent":"claude-code","session_id":"sess-next","started_at":"2026-09-10T11:00:00Z","ended_at":"2026-09-10T11:30:00Z","outcome":"completed"}`,
	)
	next := oneTurn(summary.AgentClaude, "sess-next", claudeModel, begin.Add(time.Hour), begin.Add(100*time.Minute), 100, 0, 10, summary.KindRead, 100)
	next.Turns = append(next.Turns,
		summary.Turn{Idx: 1, UserMessage: "still working", AssistantText: "yes", StartedAt: begin.Add(65 * time.Minute), EndedAt: begin.Add(66 * time.Minute), Model: claudeModel, InputTokens: 200, OutputTokens: 20},
		summary.Turn{Idx: 2, UserMessage: workInvocation("loom/other-0001"), AssistantText: "next run", StartedAt: begin.Add(70 * time.Minute), EndedAt: begin.Add(71 * time.Minute), Model: claudeModel, InputTokens: 300, OutputTokens: 30},
	)
	next.Turns[0].UserMessage = workInvocation("loom/next-0001")
	writeSession(t, st, next)

	boundedByNext := build(t, st, "run-next")
	if boundedByNext.Metrics.Parent.Turns != 2 || boundedByNext.Metrics.Parent.TotalTokens != 330 {
		t.Errorf("next-invocation bound metrics = %+v, want the first two turns", boundedByNext.Metrics.Parent)
	}
	if boundedByNext.Time.RootSpan != RootSpanInvocationNext {
		t.Errorf("next-invocation time.root_span = %q, want %q", boundedByNext.Time.RootSpan, RootSpanInvocationNext)
	}
}

func TestDeclaredRunsPartitionOneInvocationAtStartedAt(t *testing.T) {
	st, _ := openStore(t)
	const (
		ticket  = "loom/shared-invocation"
		session = "sess-shared-invocation"
	)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-part-1","ticket":"`+ticket+`","runtime":"claude-code","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:00:30Z","ended_at":"2026-09-10T10:19:00Z","outcome":"stopped","reporting_cutoff":"2026-09-10T10:19:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-part-1","run_id":"run-part-1","execution_kind":"root","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:00:30Z","ended_at":"2026-09-10T10:19:00Z","outcome":"stopped"}`,
		`{"v":1,"kind":"run","run_id":"run-part-2","ticket":"`+ticket+`","runtime":"claude-code","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:19:30Z","ended_at":"2026-09-10T10:39:00Z","outcome":"stopped","reporting_cutoff":"2026-09-10T10:39:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-part-2","run_id":"run-part-2","execution_kind":"root","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:19:30Z","ended_at":"2026-09-10T10:39:00Z","outcome":"stopped"}`,
		`{"v":1,"kind":"run","run_id":"run-part-3","ticket":"`+ticket+`","runtime":"claude-code","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:39:30Z","ended_at":"2026-09-10T11:00:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T11:00:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-part-3","run_id":"run-part-3","execution_kind":"root","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:39:30Z","ended_at":"2026-09-10T11:00:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
	sum := &summary.SessionSummary{
		SessionID: session,
		Agent:     summary.AgentClaude,
		StartTime: begin,
		EndTime:   begin.Add(time.Hour),
	}
	for i := 0; i < 6; i++ {
		start := begin.Add(time.Duration(i*10) * time.Minute)
		sum.Turns = append(sum.Turns, summary.Turn{
			Idx: i, UserMessage: "continue", AssistantText: "working",
			StartedAt: start, EndedAt: start.Add(time.Minute), Model: claudeModel,
			InputTokens: int64((i + 1) * 100), OutputTokens: int64((i + 1) * 10),
		})
		sum.ToolCalls = append(sum.ToolCalls, summary.ToolCall{
			TurnIdx: i, Kind: summary.KindRead, ToolName: "Read",
			StartedAt: start.Add(30 * time.Second), DurationMs: int64((i + 1) * 100),
		})
	}
	sum.Turns[0].UserMessage = workInvocation(ticket)
	writeSession(t, st, sum)

	type want struct {
		tokens int64
		span   string
		bound  string
	}
	wants := []want{
		{tokens: 330, span: SpanInvocation, bound: RootSpanInvocationCutoff},
		{tokens: 770, span: SpanStartedAt, bound: RootSpanStartedAtCutoff},
		{tokens: 1210, span: SpanStartedAt, bound: RootSpanStartedAtCutoff},
	}
	var turns, calls int
	var tokens int64
	for i, w := range wants {
		rep := build(t, st, "run-part-"+strconv.Itoa(i+1))
		parent := rep.Metrics.Parent
		if parent.Turns != 2 || parent.ToolCalls != 2 || parent.TotalTokens != w.tokens {
			t.Errorf("run %d parent = %d turns %d calls %d tokens, want 2/2/%d",
				i+1, parent.Turns, parent.ToolCalls, parent.TotalTokens, w.tokens)
		}
		if rep.Telemetry.RootSpan != w.span || rep.Time.RootSpan != w.bound {
			t.Errorf("run %d root span = telemetry %q time %q, want %q/%q",
				i+1, rep.Telemetry.RootSpan, rep.Time.RootSpan, w.span, w.bound)
		}
		turns += parent.Turns
		calls += parent.ToolCalls
		tokens += parent.TotalTokens
	}
	if turns != 6 || calls != 6 || tokens != 2310 {
		t.Errorf("partition totals = %d turns %d calls %d tokens, want 6/6/2310", turns, calls, tokens)
	}
}

// resumedSession is one Codex session holding one /work invocation: its turn,
// a second turn, and the reply that resumes the stopped run, last in the
// session and long enough for a run to start and end inside it. Each turn has
// one tool call, and tokens no sum of the others equals.
func resumedSession(sessionID, ticket string, begin time.Time) *summary.SessionSummary {
	sum := &summary.SessionSummary{SessionID: sessionID, Agent: summary.AgentCodex, StartTime: begin, EndTime: begin.Add(40 * time.Minute)}
	for i, message := range []string{workInvocation(ticket), "keep the flag", "resume with option one"} {
		start := begin.Add(time.Duration(i*10) * time.Minute)
		end := start.Add(5 * time.Minute)
		if i == 2 {
			end = sum.EndTime
		}
		sum.Turns = append(sum.Turns, summary.Turn{
			Idx: i, UserMessage: message, AssistantText: "working", StartedAt: start, EndedAt: end,
			Model: codexModel, InputTokens: int64(100 << i), OutputTokens: 10,
		})
		sum.ToolCalls = append(sum.ToolCalls, summary.ToolCall{
			TurnIdx: i, Kind: summary.KindBash, ToolName: "shell", StartedAt: start.Add(time.Minute), DurationMs: 100,
		})
	}
	return sum
}

// A run stopped for a person's answer and started again by the reply writes
// its new record inside the reply's turn. The records name no transcript, as
// Codex's do not, so both runs reach the session by the invocation join.
func TestResumedRunCountsTheTurnItStartedIn(t *testing.T) {
	st, _ := openStore(t)
	const (
		ticket  = "loom/resumed-0001"
		session = "sess-resumed"
	)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-stopped","ticket":"`+ticket+`","runtime":"codex-cli","started_at":"2026-09-10T10:01:00Z","ended_at":"2026-09-10T10:16:00Z","outcome":"stopped","reporting_cutoff":"2026-09-10T10:16:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-stopped","run_id":"run-stopped","execution_kind":"root","started_at":"2026-09-10T10:01:00Z","ended_at":"2026-09-10T10:16:00Z","outcome":"stopped"}`,
		`{"v":1,"kind":"run","run_id":"run-resumed","ticket":"`+ticket+`","runtime":"codex-cli","started_at":"2026-09-10T10:21:00Z","ended_at":"2026-09-10T10:38:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T10:38:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-resumed","run_id":"run-resumed","execution_kind":"root","started_at":"2026-09-10T10:21:00Z","ended_at":"2026-09-10T10:38:00Z","outcome":"completed"}`,
	)
	writeSession(t, st, resumedSession(session, ticket, time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)))

	for _, w := range []struct {
		runID                string
		turns, calls, humans int
		tokens               int64
		span, bound          string
	}{
		{"run-stopped", 2, 2, 1, 320, SpanInvocation, RootSpanInvocationCutoff},
		{"run-resumed", 1, 1, 1, 410, SpanStartedAt, RootSpanStartedAtCutoff},
	} {
		rep := build(t, st, w.runID)
		parent := rep.Metrics.Parent
		if parent.Turns != w.turns || parent.ToolCalls != w.calls || parent.HumanInteractions != w.humans || parent.TotalTokens != w.tokens {
			t.Errorf("%s parent = %d turns %d calls %d human interactions %d tokens, want %d/%d/%d/%d", w.runID,
				parent.Turns, parent.ToolCalls, parent.HumanInteractions, parent.TotalTokens, w.turns, w.calls, w.humans, w.tokens)
		}
		if rep.Telemetry.State != StateComplete || rep.Telemetry.RootSpan != w.span || rep.Time.RootSpan != w.bound {
			t.Errorf("%s telemetry = %+v time.root_span %q, want complete over %q/%q",
				w.runID, rep.Telemetry, rep.Time.RootSpan, w.span, w.bound)
		}
	}
}

// No turn counts in two of the runs sharing an invocation, whatever left them
// overlapping, and none goes uncounted. The session is resumedSession's: turns
// of 100, 200 and 400 input tokens at 10:00-10:05, 10:10-10:15 and
// 10:20-10:40, each with 10 output tokens.
func TestRunsSharingAnInvocationNeverShareATurn(t *testing.T) {
	type run struct {
		id, started, cutoff string
		turns               int
		tokens              int64
		span, bound         string
	}
	const (
		stoppedID = "a-run"
		resumedID = "b-run"
		thirdID   = "c-run"
	)
	for _, tc := range []struct {
		name string
		runs []run
	}{
		{"next run starts in the invocation turn the first ended in", []run{
			{stoppedID, "10:01:00", "10:02:00", 1, 110, SpanInvocation, RootSpanInvocationCutoff},
			{resumedID, "10:03:00", "10:40:00", 2, 620, SpanStartedAt, RootSpanStartedAtCutoff},
		}},
		{"next run starts in the later turn the first ended in", []run{
			{stoppedID, "10:01:00", "10:12:00", 2, 320, SpanInvocation, RootSpanInvocationCutoff},
			{resumedID, "10:13:00", "10:40:00", 1, 410, SpanStartedAt, RootSpanStartedAtCutoff},
		}},
		{"three runs in one turn", []run{
			{stoppedID, "10:01:00", "10:16:00", 2, 320, SpanInvocation, RootSpanInvocationCutoff},
			{resumedID, "10:21:00", "10:25:00", 1, 410, SpanStartedAt, RootSpanStartedAtCutoff},
			{thirdID, "10:26:00", "10:40:00", 0, 0, SpanStartedAt, RootSpanStartedAtCutoff},
		}},
		{"last run has no cutoff and no turn left", []run{
			{stoppedID, "10:01:00", "10:16:00", 2, 320, SpanInvocation, RootSpanInvocationCutoff},
			{resumedID, "10:21:00", "10:25:00", 1, 410, SpanStartedAt, RootSpanStartedAtCutoff},
			{thirdID, "10:26:00", "", 0, 0, SpanStartedAt, RootSpanStartedAtSessionEnd},
		}},
		{"first run has no cutoff", []run{
			{stoppedID, "10:01:00", "", 2, 320, SpanInvocation, RootSpanInvocationNextRun},
			{resumedID, "10:18:00", "10:40:00", 1, 410, SpanStartedAt, RootSpanStartedAtCutoff},
		}},
		{"middle run has no cutoff and the next starts in its turn", []run{
			{stoppedID, "10:01:00", "10:06:00", 1, 110, SpanInvocation, RootSpanInvocationCutoff},
			{resumedID, "10:11:00", "", 1, 210, SpanStartedAt, RootSpanStartedAtNextRun},
			{thirdID, "10:12:00", "", 1, 410, SpanStartedAt, RootSpanStartedAtSessionEnd},
		}},
		{"first run's cutoff is after the next run's start", []run{
			{stoppedID, "10:01:00", "10:40:00", 2, 320, SpanInvocation, RootSpanInvocationNextRun},
			{resumedID, "10:18:00", "10:40:00", 1, 410, SpanStartedAt, RootSpanStartedAtCutoff},
		}},
		{"cutoff, turn and next run at one instant", []run{
			{stoppedID, "10:01:00", "10:20:00", 2, 320, SpanInvocation, RootSpanInvocationNextRun},
			{resumedID, "10:20:00", "10:40:00", 1, 410, SpanStartedAt, RootSpanStartedAtCutoff},
		}},
		{"two runs with one start", []run{
			{stoppedID, "10:01:00", "10:40:00", 1, 110, SpanInvocation, RootSpanInvocationNextRun},
			{resumedID, "10:01:00", "10:40:00", 2, 620, SpanStartedAt, RootSpanStartedAtCutoff},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := openStore(t)
			const (
				ticket  = "loom/shared-turn"
				session = "sess-shared-turn"
			)
			stamp := func(clock string) string {
				if clock == "" {
					return ""
				}
				return "2026-09-10T" + clock + "Z"
			}
			var lines []string
			for _, r := range tc.runs {
				lines = append(lines,
					`{"v":1,"kind":"run","run_id":"`+r.id+`","ticket":"`+ticket+`","runtime":"codex-cli","agent":"codex-cli","session_id":"`+session+`","started_at":"`+stamp(r.started)+`","ended_at":"2026-09-10T10:40:00Z","outcome":"stopped","reporting_cutoff":"`+stamp(r.cutoff)+`"}`,
					`{"v":1,"kind":"execution","execution_id":"root-`+r.id+`","run_id":"`+r.id+`","execution_kind":"root","agent":"codex-cli","session_id":"`+session+`","started_at":"`+stamp(r.started)+`","ended_at":"2026-09-10T10:40:00Z","outcome":"stopped"}`)
			}
			importLines(t, st, lines...)
			writeSession(t, st, resumedSession(session, ticket, time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)))

			turns, calls, tokens := 0, 0, int64(0)
			for _, r := range tc.runs {
				rep := build(t, st, r.id)
				parent := rep.Metrics.Parent
				if parent.Turns != r.turns || parent.TotalTokens != r.tokens {
					t.Errorf("%s = %d turns %d tokens, want %d/%d", r.id, parent.Turns, parent.TotalTokens, r.turns, r.tokens)
				}
				if rep.Telemetry.RootSpan != r.span || rep.Time.RootSpan != r.bound {
					t.Errorf("%s root span = %q/%q, want %q/%q", r.id, rep.Telemetry.RootSpan, rep.Time.RootSpan, r.span, r.bound)
				}
				wantState := StateComplete
				if r.turns == 0 {
					wantState = StatePartial
				}
				if rep.Telemetry.State != wantState {
					t.Errorf("%s telemetry = %+v, want %s", r.id, rep.Telemetry, wantState)
				}
				if parent.TokenUsageUnavailable != (r.turns == 0) {
					t.Errorf("%s token usage unavailable = %v with %d turns", r.id, parent.TokenUsageUnavailable, r.turns)
				}
				turns += parent.Turns
				calls += parent.ToolCalls
				tokens += parent.TotalTokens
			}
			if turns != 3 || calls != 3 || tokens != 730 {
				t.Errorf("runs add up to %d turns %d calls %d tokens, want the session's 3/3/730", turns, calls, tokens)
			}
		})
	}
}

// A dispatch the root's transcript is the only evidence of counts in one of the
// runs sharing the invocation, and the others list it with the reason. The
// session is resumedSession's: turns at 10:00-10:05, 10:10-10:15 and
// 10:20-10:40.
func TestRunsSharingAnInvocationNeverShareADispatch(t *testing.T) {
	type run struct{ id, started, cutoff string }
	type dispatch struct {
		name, started string
		turn          int
		// owner counts the dispatch, unless afterCutoff; "" is no run.
		owner       string
		afterCutoff bool
		// recorded is a run whose own records declare the dispatch.
		recorded string
	}
	const (
		stoppedID = "a-run"
		resumedID = "b-run"
	)
	stopped, resumed := run{stoppedID, "10:01:00", "10:12:00"}, run{resumedID, "10:21:00", "10:38:00"}
	for _, tc := range []struct {
		name       string
		agent      summary.Agent
		runs       []run
		dispatches []dispatch
	}{
		{"claude: each run dispatches in its own turn", summary.AgentClaude, []run{stopped, resumed}, []dispatch{
			{name: "first", started: "10:02:00", turn: 0, owner: stoppedID},
			{name: "second", started: "10:25:00", turn: 2, owner: resumedID},
		}},
		{"claude: each run's summarizer", summary.AgentClaude, []run{stopped, resumed}, []dispatch{
			{name: "first", started: "10:13:00", turn: 1, owner: stoppedID, afterCutoff: true},
			{name: "second", started: "10:39:00", turn: 2, owner: resumedID, afterCutoff: true},
		}},
		{"claude: both runs in one turn", summary.AgentClaude, []run{{stoppedID, "10:20:10", "10:24:00"}, {resumedID, "10:26:00", "10:38:00"}}, []dispatch{
			{name: "first", started: "10:22:00", turn: 2, owner: stoppedID},
			{name: "between", started: "10:25:00", turn: 2, owner: stoppedID, afterCutoff: true},
			{name: "second", started: "10:30:00", turn: 2, owner: resumedID},
		}},
		{"claude: first run has no cutoff", summary.AgentClaude, []run{{stoppedID, "10:01:00", ""}, resumed}, []dispatch{
			{name: "first", started: "10:11:00", turn: 1, owner: stoppedID},
			{name: "opening", started: "10:20:30", turn: 2, owner: stoppedID},
			{name: "second", started: "10:25:00", turn: 2, owner: resumedID},
		}},
		{"claude: before the resumed run's record in its opening turn", summary.AgentClaude, []run{stopped, resumed}, []dispatch{
			{name: "opening", started: "10:20:30", turn: 2, owner: resumedID},
		}},
		{"claude: before the first run's record", summary.AgentClaude, []run{stopped, resumed}, []dispatch{
			{name: "early", started: "10:00:30", turn: 0, owner: stoppedID},
		}},
		{"claude: no start time", summary.AgentClaude, []run{stopped, resumed}, []dispatch{
			{name: "first", turn: 1, owner: stoppedID},
			{name: "second", turn: 2, owner: resumedID},
		}},
		{"claude: a run with no start", summary.AgentClaude, []run{{stoppedID, "", ""}, resumed}, []dispatch{
			{name: "first", started: "10:02:00", turn: 0, owner: resumedID},
		}},
		{"claude: no run has a start", summary.AgentClaude, []run{{stoppedID, "", ""}, {resumedID, "", ""}}, []dispatch{
			{name: "first", started: "10:02:00", turn: 0},
		}},
		{"claude: recorded by the other run", summary.AgentClaude, []run{stopped, resumed}, []dispatch{
			{name: "first", started: "10:02:00", turn: 0, owner: resumedID, recorded: resumedID},
			{name: "second", started: "10:25:00", turn: 2, owner: stoppedID, recorded: stoppedID},
		}},
		{"codex: each run dispatches in its own turn", summary.AgentCodex, []run{stopped, resumed}, []dispatch{
			{name: "first", started: "10:02:00", owner: stoppedID},
			{name: "late", started: "10:14:00", owner: stoppedID},
			{name: "opening", started: "10:20:30", owner: resumedID},
			{name: "second", started: "10:25:00", owner: resumedID},
		}},
		{"codex: recorded by the other run", summary.AgentCodex, []run{stopped, resumed}, []dispatch{
			{name: "first", started: "10:02:00", owner: resumedID, recorded: resumedID},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := openStore(t)
			const (
				ticket  = "loom/shared-dispatch"
				session = "sess-shared-dispatch"
			)
			stamp := func(clock string) string {
				if clock == "" {
					return ""
				}
				return "2026-09-10T" + clock + "Z"
			}
			agent := string(tc.agent)
			var lines []string
			for _, r := range tc.runs {
				lines = append(lines,
					`{"v":1,"kind":"run","run_id":"`+r.id+`","ticket":"`+ticket+`","runtime":"`+agent+`","agent":"`+agent+`","session_id":"`+session+`","started_at":"`+stamp(r.started)+`","ended_at":"2026-09-10T10:40:00Z","outcome":"stopped","reporting_cutoff":"`+stamp(r.cutoff)+`"}`,
					`{"v":1,"kind":"execution","execution_id":"root-`+r.id+`","run_id":"`+r.id+`","execution_kind":"root","agent":"`+agent+`","session_id":"`+session+`","started_at":"`+stamp(r.started)+`","ended_at":"2026-09-10T10:40:00Z","outcome":"stopped"}`)
			}
			model := codexModel
			if tc.agent == summary.AgentClaude {
				model = claudeModel
			}
			parent := resumedSession(session, ticket, time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC))
			parent.Agent = tc.agent
			for i := range parent.Turns {
				parent.Turns[i].Model = model
			}
			input := func(i int) int64 { return int64(1000 << i) }
			for i, d := range tc.dispatches {
				sub := summary.Subagent{ParentTurnIdx: d.turn, AgentType: "coder", ToolUseID: "toolu_" + d.name,
					Usage: &summary.SubagentUsage{Model: model, InputTokens: input(i)}}
				if d.started != "" {
					start := parseTime(stamp(d.started))
					sub.SessionID, sub.StartedAt, sub.EndedAt = "agent-"+d.name, start, start.Add(time.Minute)
					child := oneTurn(tc.agent, sub.SessionID, model, sub.StartedAt, sub.EndedAt, input(i), 0, 0, summary.KindEdit, 100)
					child.ParentSessionID, child.ParentToolCallID = session, sub.ToolUseID
					writeSession(t, st, child)
				}
				if tc.agent == summary.AgentClaude {
					parent.Subagents = append(parent.Subagents, sub)
				}
				if d.recorded != "" {
					lines = append(lines, `{"v":1,"kind":"execution","execution_id":"recorded-`+d.name+`","run_id":"`+d.recorded+`","parent_execution_id":"root-`+d.recorded+`","execution_kind":"subagent","agent":"`+agent+`","session_id":"`+sub.SessionID+`","dispatch_id":"`+sub.ToolUseID+`","started_at":"`+stamp(d.started)+`","ended_at":"2026-09-10T10:40:00Z","outcome":"completed"}`)
				}
			}
			importLines(t, st, lines...)
			writeSession(t, st, parent)

			for _, r := range tc.runs {
				rep := build(t, st, r.id)
				gaps := strings.Join(rep.Telemetry.Gaps, "\n")
				var want int64
				for i, d := range tc.dispatches {
					counted, listed := 0, 0
					for _, em := range rep.Executions {
						if em.DispatchID != "toolu_"+d.name {
							continue
						}
						listed++
						if em.Counted {
							counted++
						}
						excluded := ""
						switch {
						case d.owner != "" && d.owner != r.id:
							excluded = ExcludedAttributedToSharingRun
						case d.afterCutoff:
							excluded = ExcludedAfterReportingCutoff
						}
						if em.Excluded != excluded || em.Metrics.TotalTokens != input(i) {
							t.Errorf("%s lists %s excluded %q with %d tokens, want %q with its own %d", r.id, d.name, em.Excluded, em.Metrics.TotalTokens, excluded, input(i))
						}
						if named := strings.Contains(gaps, em.ExecutionID); excluded != "" && named || d.owner == "" && !named {
							t.Errorf("%s gaps = %q with %s owned by %q", r.id, gaps, d.name, d.owner)
						}
					}
					wantCounted := 0
					if d.owner == r.id && !d.afterCutoff {
						wantCounted = 1
						want += input(i)
					}
					if listed == 0 || counted != wantCounted {
						t.Errorf("%s lists %s %d times and counts it %d, want listed and counted %d", r.id, d.name, listed, counted, wantCounted)
					}
				}
				m := rep.Metrics
				if m.Descendants.TotalTokens != want || m.Total.TotalTokens != m.Parent.TotalTokens+want {
					t.Errorf("%s tokens = parent %d descendants %d total %d, want descendants %d and their sum", r.id,
						m.Parent.TotalTokens, m.Descendants.TotalTokens, m.Total.TotalTokens, want)
				}
			}
		})
	}
}

// What a dispatch dispatched counts where the dispatch does, though it started
// after the next run did.
func TestNestedDispatchFollowsItsTopLevelDispatch(t *testing.T) {
	st, _ := openStore(t)
	const (
		ticket  = "loom/nested-dispatch"
		session = "sess-nested-dispatch"
	)
	var lines []string
	for _, r := range []struct{ id, started, cutoff string }{
		{"a-run", "2026-09-10T10:01:00Z", "2026-09-10T10:12:00Z"},
		{"b-run", "2026-09-10T10:21:00Z", "2026-09-10T10:38:00Z"},
	} {
		lines = append(lines,
			`{"v":1,"kind":"run","run_id":"`+r.id+`","ticket":"`+ticket+`","runtime":"cursor-cli","agent":"cursor-cli","session_id":"`+session+`","started_at":"`+r.started+`","ended_at":"`+r.cutoff+`","outcome":"stopped","reporting_cutoff":"`+r.cutoff+`"}`,
			`{"v":1,"kind":"execution","execution_id":"root-`+r.id+`","run_id":"`+r.id+`","execution_kind":"root","agent":"cursor-cli","session_id":"`+session+`","started_at":"`+r.started+`","ended_at":"`+r.cutoff+`","outcome":"stopped"}`)
	}
	importLines(t, st, lines...)
	begin := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
	parent := resumedSession(session, ticket, begin)
	parent.Agent = summary.AgentCursor
	parent.ToolCalls[1].CallID, parent.ToolCalls[1].ChildSessionID = "call-child", "child"
	child := oneTurn(summary.AgentCursor, "child", codexModel, begin.Add(11*time.Minute), begin.Add(30*time.Minute), 1, 0, 1, summary.KindTask, 100)
	child.ParentSessionID, child.ParentToolCallID = session, "call-child"
	child.ToolCalls[0].CallID, child.ToolCalls[0].ChildSessionID = "call-grandchild", "grandchild"
	grandchild := oneTurn(summary.AgentCursor, "grandchild", codexModel, begin.Add(25*time.Minute), begin.Add(26*time.Minute), 1, 0, 1, summary.KindEdit, 100)
	grandchild.ParentSessionID, grandchild.ParentToolCallID = "child", "call-grandchild"
	for _, s := range []*summary.SessionSummary{parent, child, grandchild} {
		writeSession(t, st, s)
	}

	for _, w := range []struct {
		runID, excluded string
		descendants     int
	}{{"a-run", "", 2}, {"b-run", ExcludedAttributedToSharingRun, 0}} {
		rep := build(t, st, w.runID)
		for _, name := range []string{"child", "grandchild"} {
			em := execution(t, rep, "transcript:cursor-cli:"+name)
			if em.Counted != (w.excluded == "") || em.Excluded != w.excluded {
				t.Errorf("%s %s: counted %v excluded %q, want excluded %q", w.runID, name, em.Counted, em.Excluded, w.excluded)
			}
		}
		if got := rep.Metrics.Descendants.Executions; got != w.descendants {
			t.Errorf("%s descendants = %d, want %d", w.runID, got, w.descendants)
		}
	}
}

// A run's figures do not depend on which runs are listed beside it.
func TestSharedTurnAttributionIgnoresTheListedRange(t *testing.T) {
	st, _ := openStore(t)
	const (
		ticket  = "loom/ranged-0001"
		session = "sess-ranged"
	)
	var lines []string
	for _, r := range []struct{ id, started, cutoff string }{
		{"run-first", "2026-09-10T10:01:00Z", "2026-09-10T10:12:00Z"},
		{"run-second", "2026-09-10T10:13:00Z", "2026-09-10T10:40:00Z"},
	} {
		lines = append(lines,
			`{"v":1,"kind":"run","run_id":"`+r.id+`","ticket":"`+ticket+`","runtime":"codex-cli","agent":"codex-cli","session_id":"`+session+`","started_at":"`+r.started+`","ended_at":"`+r.cutoff+`","outcome":"stopped","reporting_cutoff":"`+r.cutoff+`"}`,
			`{"v":1,"kind":"execution","execution_id":"root-`+r.id+`","run_id":"`+r.id+`","execution_kind":"root","agent":"codex-cli","session_id":"`+session+`","started_at":"`+r.started+`","ended_at":"`+r.cutoff+`","outcome":"stopped"}`)
	}
	importLines(t, st, lines...)
	writeSession(t, st, resumedSession(session, ticket, time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)))

	table, err := pricing.Default()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := Summaries(st.DB(), table, time.Date(2026, 9, 10, 10, 13, 0, 0, time.UTC), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].RunID != "run-second" || rows[0].TotalTokens != 410 {
		t.Errorf("rows = %+v, want run-second alone without the turn run-first counts", rows)
	}
}

// Of runs sharing an invocation, one whose record carries no start cannot be
// placed, so its turns are a gap and the others' figures stand.
func TestSharingRunWithNoStartIsAGap(t *testing.T) {
	st, _ := openStore(t)
	const (
		ticket  = "loom/unstarted-0001"
		session = "sess-unstarted"
	)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-unstarted","ticket":"`+ticket+`","runtime":"codex-cli","agent":"codex-cli","session_id":"`+session+`","outcome":"stopped"}`,
		`{"v":1,"kind":"execution","execution_id":"root-unstarted","run_id":"run-unstarted","execution_kind":"root","agent":"codex-cli","session_id":"`+session+`","outcome":"stopped"}`,
		`{"v":1,"kind":"run","run_id":"run-started","ticket":"`+ticket+`","runtime":"codex-cli","agent":"codex-cli","session_id":"`+session+`","started_at":"2026-09-10T10:01:00Z","outcome":"stopped","reporting_cutoff":"2026-09-10T10:40:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-started","run_id":"run-started","execution_kind":"root","agent":"codex-cli","session_id":"`+session+`","started_at":"2026-09-10T10:01:00Z","outcome":"stopped"}`,
	)
	writeSession(t, st, resumedSession(session, ticket, time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)))

	unstarted, started := build(t, st, "run-unstarted"), build(t, st, "run-started")
	if unstarted.Metrics.Parent.Turns != 0 || unstarted.Telemetry.RootSpan != SpanUnresolved || unstarted.Telemetry.State != StatePartial {
		t.Errorf("unstarted = %d turns, telemetry %+v, want none and an unresolved span", unstarted.Metrics.Parent.Turns, unstarted.Telemetry)
	}
	if started.Metrics.Parent.Turns != 3 {
		t.Errorf("started = %d turns, want all 3", started.Metrics.Parent.Turns)
	}
}

func TestDeclaredRunStartingBeforeInvocationKeepsInvocationStart(t *testing.T) {
	st, _ := openStore(t)
	const (
		runID   = "run-before-invocation"
		ticket  = "loom/before-invocation"
		session = "sess-before-invocation"
	)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"`+runID+`","ticket":"`+ticket+`","runtime":"claude-code","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T09:59:00Z","ended_at":"2026-09-10T10:20:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T10:20:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-before-invocation","run_id":"`+runID+`","execution_kind":"root","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T09:59:00Z","ended_at":"2026-09-10T10:20:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
	sum := oneTurn(summary.AgentClaude, session, claudeModel, begin, begin.Add(time.Minute), 100, 0, 10, summary.KindRead, 100)
	sum.Turns[0].UserMessage = workInvocation(ticket)
	writeSession(t, st, sum)

	rep := build(t, st, runID)
	if rep.Metrics.Parent.Turns != 1 || rep.Telemetry.RootSpan != SpanInvocation || rep.Time.RootSpan != RootSpanInvocationCutoff {
		t.Errorf("report = parent %+v telemetry %q time %q, want invocation-anchored turn",
			rep.Metrics.Parent, rep.Telemetry.RootSpan, rep.Time.RootSpan)
	}
}

func TestReportingCutoffNamesUntimedParentTurnAsGap(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-untimed-cutoff","ticket":"loom/untimed-0001","runtime":"claude-code","agent":"claude-code","session_id":"sess-untimed-cutoff","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T12:10:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-untimed-cutoff","run_id":"run-untimed-cutoff","execution_kind":"root","agent":"claude-code","session_id":"sess-untimed-cutoff","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	sum := oneTurn(summary.AgentClaude, "sess-untimed-cutoff", claudeModel, begin, begin.Add(20*time.Minute), 100, 0, 10, summary.KindRead, 100)
	sum.Turns[0].UserMessage = workInvocation("loom/untimed-0001")
	sum.Turns = append(sum.Turns, summary.Turn{
		Idx: 1, UserMessage: "untimed parent turn", AssistantText: "unknown placement",
		Model: claudeModel, InputTokens: 200, OutputTokens: 20,
	})
	writeSession(t, st, sum)

	rep := build(t, st, "run-untimed-cutoff")
	if rep.Telemetry.State != StatePartial {
		t.Errorf("telemetry = %+v, want partial for unresolved cutoff attribution", rep.Telemetry)
	}
	gaps := strings.Join(rep.Telemetry.Gaps, "\n")
	if !strings.Contains(gaps, "session claude-code/sess-untimed-cutoff turn 1 has no start time; reporting cutoff attribution unresolved") {
		t.Errorf("gaps = %v, want the untimed parent turn named", rep.Telemetry.Gaps)
	}
}

// AC1: the mixed-runtime fixture yields parent, descendant and total scopes
// and every breakdown, through Load as the command reads it.
func TestReportCoversTheMixedRuntimeFixture(t *testing.T) {
	st, path := fixture(t)
	st.Close()
	rep, err := Load(path, fixtureRun)
	if err != nil {
		t.Fatal(err)
	}

	if rep.Run.RunID != fixtureRun || rep.Run.Ticket != fixtureTicket || rep.Run.Runtime != "claude-code" || rep.Run.Origin != runs.OriginRecord {
		t.Errorf("run = %+v", rep.Run)
	}
	want := []string{"root-195f819e", "agent-a0e0c89b977fd6273", "codex-01a0029b", "lens-security-r1-a1",
		"stage-work-1-1", "stage-work-1-2", "cmd-go-test-1", "stage-review-1-1", "human-1"}
	if got := ids(rep.Executions); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("executions = %v, want depth-first %v", got, want)
	}
	for _, e := range rep.Executions {
		if e.Placement != PlacementTree || !e.Counted {
			t.Errorf("%s: placement %q counted %v, want tree and counted", e.ExecutionID, e.Placement, e.Counted)
		}
	}

	parent, desc, total := rep.Metrics.Parent, rep.Metrics.Descendants, rep.Metrics.Total
	if parent.Executions != 2 || parent.Transcripts != 1 || parent.Turns != 3 {
		t.Errorf("parent = %d executions %d transcripts %d turns, want 2/1/3 (the root and its human interaction; the invocation's span, not the whole session)", parent.Executions, parent.Transcripts, parent.Turns)
	}
	if desc.Executions != 7 || desc.Transcripts != 5 || desc.Turns != 5 {
		t.Errorf("descendants = %d executions %d transcripts %d turns, want 7/5/5", desc.Executions, desc.Transcripts, desc.Turns)
	}
	if total.Executions != 9 || total.Transcripts != 6 || total.Turns != 8 {
		t.Errorf("total = %d executions %d transcripts %d turns, want 9/6/8", total.Executions, total.Transcripts, total.Turns)
	}
	if parent.ToolCalls != 3 || parent.ToolCallsByKind["read"] != 1 || parent.ToolCallsByKind["task"] != 1 || parent.ToolCallsByKind["bash"] != 1 {
		t.Errorf("parent tool calls = %d %v, want 3 read/task/bash", parent.ToolCalls, parent.ToolCallsByKind)
	}
	if parent.ToolTimeMs != 201500 || parent.ToolCallsErrored != 1 {
		t.Errorf("parent tool time = %d errored = %d, want 201500 and 1", parent.ToolTimeMs, parent.ToolCallsErrored)
	}
	// 100·5 + 50·25 + 900·0.5 + 200·6.25 + 100·10, then 200·5 + 80·25 + 1200·0.5,
	// then 50·5 + 10·25, per million.
	if parent.CostUSD == nil || *parent.CostUSD != 0.00855 || !parent.Pricing.Available || parent.Pricing.Currency != "USD" {
		t.Errorf("parent cost = %v pricing = %+v, want 0.00855 USD available", deref(parent.CostUSD), parent.Pricing)
	}

	// Per-execution: a node's own span, and the transcript-less command
	// contributing only its recorded duration.
	sub := execution(t, rep, "agent-a0e0c89b977fd6273")
	if sub.Metrics.Turns != 1 || tokens(t, sub.Metrics, "claude-code").Input != 1000 || sub.DurationMs == nil || *sub.DurationMs != 202000 {
		t.Errorf("subagent = %+v", sub.Metrics)
	}
	// The Codex child and lens price at gpt-5.6-sol's 2026-08-21 rate with
	// the cache read taken out of the input: (1000−600)·4 + 600·0.4 + 100·20,
	// then (500−100)·4 + 100·0.4 + 50·20, per million.
	codex := execution(t, rep, "codex-01a0029b").Metrics
	if codex.CostUSD == nil || *codex.CostUSD != 0.00384 || !codex.Pricing.Available || len(codex.PricingWarnings) != 0 {
		t.Errorf("codex child cost = %v pricing = %+v warnings = %v, want 0.00384 available", deref(codex.CostUSD), codex.Pricing, codex.PricingWarnings)
	}
	if lensExec := execution(t, rep, "lens-security-r1-a1").Metrics; lensExec.CostUSD == nil || *lensExec.CostUSD != 0.00264 {
		t.Errorf("lens cost = %v, want 0.00264", deref(lensExec.CostUSD))
	}
	cmd := execution(t, rep, "cmd-go-test-1")
	if cmd.Transcript != nil || cmd.Metrics.Turns != 0 || cmd.Metrics.Transcripts != 0 || cmd.DurationMs == nil || *cmd.DurationMs != 17000 {
		t.Errorf("command = %+v", cmd)
	}
	if len(cmd.Metrics.TokensByRuntime) != 0 || cmd.Metrics.Models == nil || len(cmd.Metrics.Models) != 0 {
		t.Errorf("command metrics carry %v tokens and models %v, want none", cmd.Metrics.TokensByRuntime, cmd.Metrics.Models)
	}

	// Stage breakdown: the work stage retried once, the review did not.
	if len(rep.Stages) != 2 {
		t.Fatalf("stages = %+v, want work/1 and review/1", rep.Stages)
	}
	work := rep.Stages[0]
	if work.Stage != "work" || work.Occurrence != 1 || work.Retries != 1 || len(work.Attempts) != 2 {
		t.Errorf("work stage = %+v", work)
	}
	if work.Attempts[0].Outcome != "failed" || work.Attempts[1].Outcome != "completed" || work.Attempts[1].Metrics.Turns != 1 {
		t.Errorf("work attempts = %+v", work.Attempts)
	}
	if rep.Stages[1].Stage != "review" || rep.Stages[1].Retries != 0 || rep.Stages[1].Attempts[0].Outcome != "stopped" {
		t.Errorf("review stage = %+v", rep.Stages[1])
	}

	// Lens breakdown: the execution record joined with the transcript's attempt.
	if len(rep.Lenses) != 1 || rep.Lenses[0].Lens != "security" || rep.Lenses[0].Round != 1 || len(rep.Lenses[0].Attempts) != 1 {
		t.Fatalf("lenses = %+v", rep.Lenses)
	}
	la := rep.Lenses[0].Attempts[0]
	if la.ExecutionID != "lens-security-r1-a1" || !la.Recorded || la.Status != "parsed" || la.Verdict != "satisfied" || la.Metrics == nil || la.Metrics.Turns != 1 {
		t.Errorf("lens attempt = %+v", la)
	}
	if len(rep.Attempts) != 4 {
		t.Errorf("attempts = %+v, want 3 stage and 1 lens", rep.Attempts)
	}

	// The tree, unresolved list and diagnostics render with [] for empty lists.
	if rep.Tree == nil || rep.Tree.ExecutionID != "root-195f819e" || len(rep.Tree.Children) != 6 {
		t.Fatalf("tree = %+v", rep.Tree)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"children":null`) || strings.Contains(string(raw), `"unresolved":null`) || strings.Contains(string(raw), `"diagnostics":null`) || strings.Contains(string(raw), `:null,"models"`) {
		t.Errorf("report renders a null list:\n%s", raw)
	}
}

// TestLoadEscapesURIDelimiters pins that a path carrying '#' or '?' is read
// as the file it names: no query is lost and no database appears at the
// prefix a file: URI would otherwise cut the path down to.
func TestLoadEscapesURIDelimiters(t *testing.T) {
	dir := t.TempDir()
	st, path := fixtureAt(t, filepath.Join(dir, "summaries#a?b.db"))
	st.Close()
	rep, err := Load(path, fixtureRun)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if rep.Run.RunID != fixtureRun || len(rep.Executions) != 9 {
		t.Fatalf("Load = run %q with %d executions, want %s with 9", rep.Run.RunID, len(rep.Executions), fixtureRun)
	}
	truncated := filepath.Join(dir, "summaries")
	if _, err := os.Stat(truncated); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s = %v, want not exist", truncated, err)
	}
}

// AC2: every transcript is counted once, totals reconcile with parent plus
// descendants, and the review stage's missing session is a named gap rather
// than a zero.
func TestTotalsReconcileAndGapsAreExplicit(t *testing.T) {
	st, _ := fixture(t)
	rep := build(t, st, fixtureRun)
	parent, desc, total := rep.Metrics.Parent, rep.Metrics.Descendants, rep.Metrics.Total

	claude := tokens(t, parent, "claude-code")
	if claude != (Tokens{Input: 350, Output: 140, CacheRead: 2100, CacheWrite: 300, CacheWrite1h: 100, CacheSemantics: CacheSeparate, Total: 2890}) {
		t.Errorf("parent claude tokens = %+v", claude)
	}
	if _, ok := parent.TokensByRuntime["codex-cli"]; ok {
		t.Errorf("parent counts codex tokens: %+v", parent.TokensByRuntime)
	}
	codex := tokens(t, desc, "codex-cli")
	if codex != (Tokens{Input: 1500, Output: 150, CacheRead: 700, CacheSemantics: CacheReadInsideInput, Total: 1650}) {
		t.Errorf("descendant codex tokens = %+v, want cache read inside input and not re-added", codex)
	}
	if got := tokens(t, desc, "claude-code"); got.Input != 1700 || got.Output != 270 || got.Total != 1970 {
		t.Errorf("descendant claude tokens = %+v", got)
	}
	if desc.TotalTokens != 3620 || parent.TotalTokens != 2890 || total.TotalTokens != 6510 {
		t.Errorf("total tokens = %d/%d/%d, want 2890/3620/6510", parent.TotalTokens, desc.TotalTokens, total.TotalTokens)
	}

	for _, c := range []struct {
		name          string
		p, d, sum     int64
		bothNonEmpty  bool
		allowZeroBoth bool
	}{
		{"executions", int64(parent.Executions), int64(desc.Executions), int64(total.Executions), true, false},
		{"transcripts", int64(parent.Transcripts), int64(desc.Transcripts), int64(total.Transcripts), true, false},
		{"turns", int64(parent.Turns), int64(desc.Turns), int64(total.Turns), true, false},
		{"tool_calls", int64(parent.ToolCalls), int64(desc.ToolCalls), int64(total.ToolCalls), true, false},
		{"tool_time_ms", parent.ToolTimeMs, desc.ToolTimeMs, total.ToolTimeMs, true, false},
		{"total_tokens", parent.TotalTokens, desc.TotalTokens, total.TotalTokens, true, false},
		{"failures.tool", int64(parent.Failures.Tool), int64(desc.Failures.Tool), int64(total.Failures.Tool), true, false},
		{"failures.api", int64(parent.Failures.API), int64(desc.Failures.API), int64(total.Failures.API), false, false},
		{"hook_signals", int64(parent.HookSignals), int64(desc.HookSignals), int64(total.HookSignals), false, false},
		{"human_interactions", int64(parent.HumanInteractions), int64(desc.HumanInteractions), int64(total.HumanInteractions), false, false},
		{"execution_time_ms", parent.ExecutionTimeMs, desc.ExecutionTimeMs, total.ExecutionTimeMs, false, false},
		{"legacy_active_ms", parent.LegacyActiveMs, desc.LegacyActiveMs, total.LegacyActiveMs, true, false},
	} {
		if c.p+c.d != c.sum {
			t.Errorf("%s: parent %d + descendants %d != total %d", c.name, c.p, c.d, c.sum)
		}
		if c.bothNonEmpty && (c.p == 0 || c.d == 0) {
			t.Errorf("%s: parent %d descendants %d, want both non-zero for the reconciliation to mean anything", c.name, c.p, c.d)
		}
	}
	if total.Failures.Tool != 2 || desc.Failures.Tool != 1 {
		t.Errorf("tool failures = total %d descendants %d, want the root's tool_error and the codex exec_error", total.Failures.Tool, desc.Failures.Tool)
	}
	if desc.HumanInteractions != 0 || total.HumanInteractions != parent.HumanInteractions {
		t.Errorf("human_interactions = parent %d descendants %d total %d, want the descendants' agent-authored prompts uncounted", parent.HumanInteractions, desc.HumanInteractions, total.HumanInteractions)
	}

	tel := rep.Telemetry
	if tel.State != StatePartial || tel.RootSpan != SpanInvocation {
		t.Errorf("telemetry = %+v, want partial over the invocation span", tel)
	}
	if tel.ExecutionsTotal != 9 || tel.ExecutionsWithTranscript != 7 || tel.TranscriptsCounted != 6 {
		t.Errorf("telemetry counts = %+v", tel)
	}
	if !reflect.DeepEqual(tel.ExecutionsWithoutTranscript, []string{"cmd-go-test-1", "human-1"}) {
		t.Errorf("without transcript = %v", tel.ExecutionsWithoutTranscript)
	}
	gaps := strings.Join(tel.Gaps, "\n")
	if !strings.Contains(gaps, "session claude-code/"+reviewSession+" not in summaries.db") {
		t.Errorf("gaps = %v, want the review stage's missing session named", tel.Gaps)
	}
	review := execution(t, rep, "stage-review-1-1")
	if !review.Counted || review.Metrics.Transcripts != 0 || review.Metrics.Turns != 0 || review.Metrics.Executions != 1 {
		t.Errorf("review stage with no session = %+v, want counted as an execution with no transcript metered", review.Metrics)
	}
}

// AC2: a session two executions name is counted once — by the first — and
// nested children and retries each count once. Also AC3: two stages running
// in parallel add to execution time and not to the wall.
func TestSharedSessionCountsOnceAndParallelChildrenAdd(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-par","ticket":"loom/par-0001","runtime":"claude-code","agent":"claude-code","session_id":"par-root","started_at":"2026-09-10T10:00:00Z","ended_at":"2026-09-10T10:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-par","run_id":"run-par","execution_kind":"root","agent":"claude-code","session_id":"par-root","started_at":"2026-09-10T10:00:00Z","ended_at":"2026-09-10T10:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"stage-a","run_id":"run-par","parent_execution_id":"root-par","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"par-a","started_at":"2026-09-10T10:00:00Z","ended_at":"2026-09-10T10:10:00Z","outcome":"failed"}`,
		`{"v":1,"kind":"execution","execution_id":"stage-a2","run_id":"run-par","parent_execution_id":"root-par","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":2,"agent":"claude-code","session_id":"par-a2","started_at":"2026-09-10T10:00:30Z","ended_at":"2026-09-10T10:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"stage-b","run_id":"run-par","parent_execution_id":"root-par","execution_kind":"stage","stage":"work","stage_occurrence":2,"attempt":1,"agent":"claude-code","session_id":"par-b","started_at":"2026-09-10T10:01:00Z","ended_at":"2026-09-10T10:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"stage-c","run_id":"run-par","parent_execution_id":"stage-b","execution_kind":"stage","stage":"review","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"par-root","started_at":"2026-09-10T10:05:00Z","ended_at":"2026-09-10T10:08:00Z","outcome":"completed"}`,
	)
	start := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
	root := oneTurn(summary.AgentClaude, "par-root", claudeModel, start, start.Add(10*time.Minute), 100, 0, 10, summary.KindBash, 100)
	root.Turns[0].UserMessage = workInvocation("loom/par-0001")
	// A later /work in the same session is another run's turn: stage-c's own
	// meter walks the whole session, but the run's last observation must not.
	root.Turns = append(root.Turns, summary.Turn{
		Idx: 1, UserMessage: workInvocation("loom/par-0002"), AssistantText: "next",
		StartedAt: start.Add(15 * time.Minute), EndedAt: start.Add(20 * time.Minute), Model: claudeModel, InputTokens: 50, OutputTokens: 5,
	})
	root.EndTime = start.Add(20 * time.Minute)
	writeSession(t, st, root)
	writeSession(t, st, oneTurn(summary.AgentClaude, "par-a", claudeModel, start, start.Add(10*time.Minute), 200, 0, 20, summary.KindEdit, 100))
	writeSession(t, st, oneTurn(summary.AgentClaude, "par-a2", claudeModel, start, start.Add(10*time.Minute), 300, 0, 30, summary.KindEdit, 100))
	writeSession(t, st, oneTurn(summary.AgentClaude, "par-b", claudeModel, start, start.Add(10*time.Minute), 400, 0, 40, summary.KindEdit, 100))

	rep := build(t, st, "run-par")
	c := execution(t, rep, "stage-c")
	if c.Counted || c.CountedBy != "root-par" {
		t.Errorf("stage-c sharing the root's session: counted %v by %q, want not counted, by root-par", c.Counted, c.CountedBy)
	}
	if c.Metrics.Turns != 2 {
		t.Errorf("stage-c's own metrics = %+v, want its session still metered", c.Metrics)
	}
	if rep.Run.LastObservedAt != "2026-09-10T10:10:00Z" {
		t.Errorf("last_observed_at = %q, want the run's end, not the next run's turn seen through stage-c", rep.Run.LastObservedAt)
	}
	total := rep.Metrics.Total
	if total.Executions != 5 || total.Transcripts != 4 || total.Turns != 4 || total.TotalTokens != 1100 {
		t.Errorf("total = %d executions %d transcripts %d turns %d tokens, want 5/4/4/1100", total.Executions, total.Transcripts, total.Turns, total.TotalTokens)
	}
	if rep.Metrics.Parent.TotalTokens+rep.Metrics.Descendants.TotalTokens != total.TotalTokens || rep.Metrics.Descendants.Transcripts != 3 {
		t.Errorf("scopes = parent %+v descendants %+v", rep.Metrics.Parent, rep.Metrics.Descendants)
	}
	if len(rep.Stages) != 3 || rep.Stages[0].Retries != 1 || len(rep.Stages[0].Attempts) != 2 || len(rep.Attempts) != 4 {
		t.Errorf("stages = %+v attempts = %+v", rep.Stages, rep.Attempts)
	}
	if rep.Telemetry.State != StateComplete || len(rep.Telemetry.Gaps) != 0 {
		t.Errorf("telemetry = %+v, want complete", rep.Telemetry)
	}

	// Wall is one 10-minute span; execution time sums four overlapping spans.
	wall := int64(10 * 60 * 1000)
	if rep.Time.WallMs == nil || *rep.Time.WallMs != wall || rep.Time.WallBasis != WallEnded {
		t.Fatalf("wall = %v %q, want %d %q", rep.Time.WallMs, rep.Time.WallBasis, wall, WallEnded)
	}
	wantExec := wall + wall + (wall - 30000) + (wall - 60000) + 180000
	if rep.Time.ExecutionTimeMs != wantExec || rep.Time.ExecutionTimeMs <= *rep.Time.WallMs {
		t.Errorf("execution_time_ms = %d, want %d and more than the wall", rep.Time.ExecutionTimeMs, wantExec)
	}
	if total.ExecutionTimeCoverage != (Coverage{Timed: 5}) {
		t.Errorf("execution time coverage = %+v", total.ExecutionTimeCoverage)
	}

	// Still running, the wall runs to the last observation, which the next
	// run's turn in the shared session must not extend.
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-live","ticket":"loom/live-0001","runtime":"claude-code","agent":"claude-code","session_id":"live-root","started_at":"2026-09-10T10:00:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-live","run_id":"run-live","execution_kind":"root","agent":"claude-code","session_id":"live-root","started_at":"2026-09-10T10:00:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"stage-live","run_id":"run-live","parent_execution_id":"root-live","execution_kind":"stage","stage":"review","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"live-root","started_at":"2026-09-10T10:05:00Z","ended_at":"2026-09-10T10:08:00Z","outcome":"completed"}`,
	)
	root.SessionID = "live-root"
	root.Turns[0].UserMessage = workInvocation("loom/live-0001")
	root.Turns[1].UserMessage = workInvocation("loom/live-0002")
	writeSession(t, st, root)
	live := build(t, st, "run-live")
	if live.Run.Outcome != OutcomeRunning || live.Run.LastObservedAt != "2026-09-10T10:10:00Z" {
		t.Errorf("running run: outcome %q last_observed_at %q, want running at the root turn's end", live.Run.Outcome, live.Run.LastObservedAt)
	}
	if live.Time.WallMs == nil || *live.Time.WallMs != wall || live.Time.WallBasis != WallLastObserved {
		t.Errorf("running wall = %v %q, want %d to the last observation", live.Time.WallMs, live.Time.WallBasis, wall)
	}
}

// AC3: the legacy active_ms is carried with its semantics beside it and
// beside the distinct wall, execution and tool times.
func TestLegacyActiveMsIsLabelled(t *testing.T) {
	st, _ := fixture(t)
	rep := build(t, st, fixtureRun)

	// Root span: turn wall clocks 60000+120000+60000, tools 500+200000+1000.
	if rep.Metrics.Parent.LegacyActiveMs != 441500 || rep.Metrics.Parent.LegacyActiveMsSemantics != LegacyActiveMsSemantics {
		t.Errorf("parent legacy_active_ms = %d %q", rep.Metrics.Parent.LegacyActiveMs, rep.Metrics.Parent.LegacyActiveMsSemantics)
	}
	tm := rep.Time
	if tm.WallMs == nil || *tm.WallMs != 2269000 || tm.WallBasis != WallEnded {
		t.Errorf("wall = %v %q, want 2269000 started_at→ended_at", tm.WallMs, tm.WallBasis)
	}
	// Every timed execution but the root, which never got a terminal record.
	if tm.ExecutionTimeMs != 202000+150000+200000+250000+520000+120000+17000+155000 {
		t.Errorf("execution_time_ms = %d", tm.ExecutionTimeMs)
	}
	if rep.Metrics.Total.ExecutionTimeCoverage != (Coverage{Timed: 8, Untimed: 1}) {
		t.Errorf("execution time coverage = %+v", rep.Metrics.Total.ExecutionTimeCoverage)
	}
	// The top-level figure is the parent span's, comparable to cost-report's
	// active_ms; the sum over descendants stays under metrics.total.
	if tm.ToolTimeMs != 201500+3000+2000+1500+700+800 || tm.LegacyActiveMs != rep.Metrics.Parent.LegacyActiveMs || tm.LegacyActiveMsSemantics != LegacyActiveMsSemantics {
		t.Errorf("time = %+v", tm)
	}
	if rep.Metrics.Total.LegacyActiveMs <= rep.Metrics.Parent.LegacyActiveMs {
		t.Errorf("total legacy_active_ms %d does not exceed parent %d; descendants carry terms", rep.Metrics.Total.LegacyActiveMs, rep.Metrics.Parent.LegacyActiveMs)
	}
	if tm.LegacyActiveMs == tm.ExecutionTimeMs || tm.LegacyActiveMs == *tm.WallMs {
		t.Errorf("legacy_active_ms %d coincides with another measure; it is its own thing", tm.LegacyActiveMs)
	}
}

// AC4: failures are classed by source apart from hook signals, and the
// conditions in force are reported with how many turns carried them.
func TestFailuresConditionsAndHumanCoverage(t *testing.T) {
	st, _ := fixture(t)
	rep := build(t, st, fixtureRun)
	p := rep.Metrics.Parent

	if p.Failures.Tool != 1 || p.Failures.API != 1 || p.Failures.Process != 1 || p.Failures.Other != 0 || len(p.Failures.OtherBySource) != 0 {
		t.Errorf("parent failures = %+v", p.Failures)
	}
	if p.HookSignals != 1 {
		t.Errorf("hook_signals = %d, want the stop_hook counted apart", p.HookSignals)
	}
	if rep.Metrics.Total.Failures.Tool != 2 || rep.Metrics.Total.Failures.API != 1 || rep.Metrics.Total.HookSignals != 1 {
		t.Errorf("total failures = %+v hooks %d", rep.Metrics.Total.Failures, rep.Metrics.Total.HookSignals)
	}
	if p.HumanInteractions != 2 {
		t.Errorf("human_interactions = %d, want 2: the typed turn and the declared human-1, not the invocation or the notification", p.HumanInteractions)
	}
	if !reflect.DeepEqual(p.Models, []string{claudeModel}) || !reflect.DeepEqual(p.Efforts, []string{"high"}) || !reflect.DeepEqual(p.CLIVersions, []string{"2.1.0"}) {
		t.Errorf("conditions = %v %v %v", p.Models, p.Efforts, p.CLIVersions)
	}
	if p.ConditionsCoverage != (ConditionsCoverage{TurnsWithModel: 3, TurnsWithEffort: 2, TurnsWithCLIVersion: 2, Turns: 3}) {
		t.Errorf("conditions coverage = %+v", p.ConditionsCoverage)
	}
	total := rep.Metrics.Total
	if !reflect.DeepEqual(total.Models, []string{claudeModel, codexModel}) {
		t.Errorf("total models = %v, want both runtimes' in first-seen order", total.Models)
	}
	if total.ConditionsCoverage.TurnsWithEffort != 2 || total.ConditionsCoverage.Turns != 8 {
		t.Errorf("total conditions coverage = %+v", total.ConditionsCoverage)
	}
	// A scope that recorded nothing reads as [] with a coverage of 0 of n.
	lensExec := execution(t, rep, "lens-security-r1-a1")
	if len(lensExec.Metrics.Efforts) != 0 || lensExec.Metrics.Efforts == nil || lensExec.Metrics.ConditionsCoverage != (ConditionsCoverage{TurnsWithModel: 1, Turns: 1}) {
		t.Errorf("lens efforts = %v coverage %+v", lensExec.Metrics.Efforts, lensExec.Metrics.ConditionsCoverage)
	}
}

// AC5: the outcome is the record's; telemetry completeness stands apart. A
// start-only record reads running with the wall to the last observation,
// and the terminal record arriving later flips it without changing usage.
func TestOutcomeStandsApartFromTelemetryAndLateRecords(t *testing.T) {
	st, _ := fixture(t)
	rep := build(t, st, fixtureRun)
	if rep.Run.Outcome != "completed" || rep.Telemetry.State != StatePartial {
		t.Errorf("fixture run: outcome %q telemetry %q, want completed and partial (root never closed, review session missing)", rep.Run.Outcome, rep.Telemetry.State)
	}
	if !reflect.DeepEqual(rep.Telemetry.ExecutionsPending, []string{"root-195f819e"}) {
		t.Errorf("pending = %v", rep.Telemetry.ExecutionsPending)
	}
	if rep.Run.LastObservedAt != "2026-09-10T17:40:00Z" {
		t.Errorf("last_observed_at = %q, want the run's end", rep.Run.LastObservedAt)
	}

	for _, outcome := range []string{"failed", "stopped"} {
		importLines(t, st,
			`{"v":1,"kind":"run","run_id":"run-`+outcome+`","ticket":"loom/o-0001","runtime":"claude-code","agent":"claude-code","session_id":"sess-`+outcome+`","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:01:00Z","outcome":"`+outcome+`"}`,
			`{"v":1,"kind":"execution","execution_id":"root-`+outcome+`","run_id":"run-`+outcome+`","execution_kind":"root","agent":"claude-code","session_id":"sess-`+outcome+`","started_at":"2026-09-10T12:00:00Z"}`,
		)
		r := build(t, st, "run-"+outcome)
		if r.Run.Outcome != outcome || r.Telemetry.State != StatePartial {
			t.Errorf("%s run: outcome %q telemetry %q, want the record's outcome beside partial telemetry", outcome, r.Run.Outcome, r.Telemetry.State)
		}
	}

	// Late records.
	late, _ := openStore(t)
	start, err := os.ReadFile(filepath.Join("..", "runs", "testdata", "late_start.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "executions.jsonl")
	if err := os.WriteFile(path, start, 0o644); err != nil {
		t.Fatal(err)
	}
	importFile(t, late, path)
	begin := time.Date(2026, 9, 10, 14, 0, 0, 0, time.UTC)
	sess := oneTurn(summary.AgentClaude, "sess-late", claudeModel, begin, begin.Add(15*time.Minute), 700, 100, 70, summary.KindBash, 400)
	sess.Turns[0].UserMessage = workInvocation("loom/late-3333")
	writeSession(t, late, sess)

	running := build(t, late, "run-late")
	if running.Run.Outcome != OutcomeRunning || running.Run.EndedAt != "" {
		t.Errorf("start-only run: outcome %q ended %q, want running", running.Run.Outcome, running.Run.EndedAt)
	}
	if running.Run.LastObservedAt != "2026-09-10T14:15:00Z" {
		t.Errorf("last_observed_at = %q, want the turn's end", running.Run.LastObservedAt)
	}
	if running.Time.WallMs == nil || *running.Time.WallMs != 15*60*1000 || running.Time.WallBasis != WallLastObserved {
		t.Errorf("running wall = %v %q, want 900000 to the last observation", running.Time.WallMs, running.Time.WallBasis)
	}
	if running.Telemetry.State != StatePartial || !reflect.DeepEqual(running.Telemetry.ExecutionsPending, []string{"root-late"}) {
		t.Errorf("running telemetry = %+v", running.Telemetry)
	}
	if running.Metrics.Total.Turns != 1 || running.Metrics.Total.TotalTokens != 870 {
		t.Errorf("running usage = %d turns %d tokens", running.Metrics.Total.Turns, running.Metrics.Total.TotalTokens)
	}

	terminal, err := os.ReadFile(filepath.Join("..", "runs", "testdata", "late_terminal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(start, terminal...), 0o644); err != nil {
		t.Fatal(err)
	}
	importFile(t, late, path)
	done := build(t, late, "run-late")
	if done.Run.Outcome != "completed" || done.Run.EndedAt != "2026-09-10T14:30:00Z" {
		t.Errorf("reconciled run: outcome %q ended %q", done.Run.Outcome, done.Run.EndedAt)
	}
	if done.Time.WallMs == nil || *done.Time.WallMs != 30*60*1000 || done.Time.WallBasis != WallEnded {
		t.Errorf("reconciled wall = %v %q", done.Time.WallMs, done.Time.WallBasis)
	}
	if done.Telemetry.State != StatePartial || !reflect.DeepEqual(done.Telemetry.Gaps, []string{"execution stage-late-work-1-1 has no transcript", "execution stage-late-work-1-2 has no transcript"}) {
		t.Errorf("reconciled telemetry = %+v, want missing stage transcripts named", done.Telemetry)
	}
	before, after := running.Metrics.Parent, done.Metrics.Parent
	if before.Turns != after.Turns || before.ToolCalls != after.ToolCalls || before.LegacyActiveMs != after.LegacyActiveMs ||
		!reflect.DeepEqual(before.TokensByRuntime, after.TokensByRuntime) || deref(before.CostUSD) != deref(after.CostUSD) {
		t.Errorf("terminal record changed parent usage:\n%+v\n%+v", before, after)
	}
	// What did change is what the record said: the root now has an end.
	if before.ExecutionTimeCoverage != (Coverage{Untimed: 1}) || after.ExecutionTimeMs != 30*60*1000 {
		t.Errorf("execution time before %+v after %d", before.ExecutionTimeCoverage, after.ExecutionTimeMs)
	}
	if done.Metrics.Total.Turns != 1 || done.Metrics.Total.TotalTokens != 870 || done.Metrics.Total.Executions != 3 {
		t.Errorf("reconciled usage = %+v", done.Metrics.Total)
	}
	// Completed stage attempts without transcripts remain measurement gaps.
	if !reflect.DeepEqual(done.Telemetry.ExecutionsWithoutTranscript, []string{"stage-late-work-1-1", "stage-late-work-1-2"}) {
		t.Errorf("without transcript = %v", done.Telemetry.ExecutionsWithoutTranscript)
	}
}

// AC2/AC5: a run nobody instrumented reports unknown outcome and meters its
// subagent rows once each, naming the dispatch with no usage as a gap.
func TestHistoricalRunMetersSubagentRows(t *testing.T) {
	st, _ := openStore(t)
	start := time.Date(2026, 9, 10, 9, 0, 0, 0, time.UTC)
	measured := int64(30000)
	sum := &summary.SessionSummary{
		SessionID: "hist",
		Agent:     summary.AgentClaude,
		StartTime: start,
		EndTime:   start.Add(time.Hour),
		Turns: []summary.Turn{
			{Idx: 0, UserMessage: workInvocation("loom/hist-0001"), AssistantText: "on it", StartedAt: start, EndedAt: start.Add(time.Minute), Model: claudeModel, InputTokens: 100, OutputTokens: 10},
		},
		Subagents: []summary.Subagent{
			{ParentTurnIdx: 0, AgentType: "coder", DurationMs: &measured, Usage: &summary.SubagentUsage{Model: claudeModel, InputTokens: 2000, OutputTokens: 300, CacheReadTokens: 500}},
			{ParentTurnIdx: 0, AgentType: "reviewer"},
		},
	}
	writeSession(t, st, sum)
	writeSession(t, st, &summary.SessionSummary{
		SessionID: "hist-codex", Agent: summary.AgentCodex, ParentSessionID: "hist", SpawnDepth: 1,
		StartTime: start.Add(5 * time.Minute), EndTime: start.Add(8 * time.Minute),
		Turns: []summary.Turn{{Idx: 0, UserMessage: "review", AssistantText: "fine", StartedAt: start.Add(5 * time.Minute), EndedAt: start.Add(8 * time.Minute), Model: codexModel, InputTokens: 800, CacheReadTokens: 300, OutputTokens: 80}},
	})

	rep := build(t, st, "transcript:claude-code:hist:0")
	if rep.Run.Origin != runs.OriginTranscript || rep.Run.Outcome != OutcomeUnknown || rep.Run.Source != nil {
		t.Errorf("historical run = %+v", rep.Run)
	}
	if rep.Telemetry.RootSpan != SpanInvocation || rep.Time.RootSpan != RootSpanInvocationSessionEnd || rep.Time.WallMs == nil || *rep.Time.WallMs != 60*60*1000 {
		t.Errorf("telemetry = %+v time = %+v", rep.Telemetry, rep.Time)
	}
	coder := execution(t, rep, "transcript:claude-code:hist:0:subagent:0")
	if coder.AgentType != "coder" || coder.DurationMs == nil || *coder.DurationMs != 30000 || coder.Metrics.Transcripts != 0 {
		t.Errorf("coder dispatch = %+v", coder)
	}
	if got := tokens(t, coder.Metrics, "claude-code"); got.Input != 2000 || got.CacheRead != 500 || got.Total != 2800 {
		t.Errorf("coder tokens = %+v", got)
	}
	if coder.Metrics.CostUSD == nil || *coder.Metrics.CostUSD != 0.01775 {
		t.Errorf("coder cost = %v, want 0.01775", coder.Metrics.CostUSD)
	}
	reviewer := execution(t, rep, "transcript:claude-code:hist:0:subagent:1")
	if !reviewer.Metrics.TokenUsageUnavailable || !rep.Metrics.Total.TokenUsageUnavailable {
		t.Error("missing historical subagent usage reported as measured tokens")
	}
	if reviewer.DurationMs != nil || len(reviewer.Metrics.TokensByRuntime) != 0 || reviewer.Metrics.CostUSD != nil {
		t.Errorf("reviewer dispatch with no transcript = %+v, want nothing metered and no price", reviewer.Metrics)
	}
	gaps := strings.Join(rep.Telemetry.Gaps, "\n")
	if rep.Telemetry.State != StatePartial || !strings.Contains(gaps, "transcript:claude-code:hist:0:subagent:1 has no transcript usage") {
		t.Errorf("telemetry = %+v, want the usage-less dispatch named", rep.Telemetry)
	}
	// A dispatch row with no duration_ms was not measured; it is not pending.
	if !strings.Contains(gaps, "transcript:claude-code:hist:0:subagent:1 duration unmeasured") || strings.Contains(gaps, "still pending") {
		t.Errorf("gaps = %v, want the unmeasured duration named and nothing pending", rep.Telemetry.Gaps)
	}
	if len(rep.Telemetry.ExecutionsPending) != 0 {
		t.Errorf("pending = %v, want none for a historical run", rep.Telemetry.ExecutionsPending)
	}
	total := rep.Metrics.Total
	if total.Executions != 4 || total.Transcripts != 2 || total.TotalTokens != 110+2800+880 {
		t.Errorf("total = %d executions %d transcripts %d tokens", total.Executions, total.Transcripts, total.TotalTokens)
	}
	if total.CostUSD != nil || !strings.Contains(strings.Join(total.PricingWarnings, "\n"), "no transcript") {
		t.Errorf("total cost = %v warnings = %v, want null with the cause", total.CostUSD, total.PricingWarnings)
	}
}

// AC6: a model the rate table does not carry leaves cost null with the
// cause named, and every other metric standing.
func TestMissingRateLeavesMetricsReadable(t *testing.T) {
	st, _ := fixture(t)
	// The Codex child re-folded under the literal Codex's auto-review feature
	// records as its model, which no vendor page prices.
	unpriced := oneTurn(summary.AgentCodex, codexSession, "codex-auto-review", at("17:06:00"), at("17:08:00"), 1000, 600, 100, summary.KindBash, 2000)
	unpriced.Errors = []summary.ErrorEvent{{TurnIdx: 0, Source: "exec_error", Time: at("17:07:00")}}
	writeSession(t, st, unpriced)
	rep := build(t, st, fixtureRun)

	codex := execution(t, rep, "codex-01a0029b").Metrics
	if codex.CostUSD != nil || codex.Pricing.Available {
		t.Errorf("codex cost = %v pricing = %+v, want unavailable", codex.CostUSD, codex.Pricing)
	}
	if !reflect.DeepEqual(codex.PricingWarnings, []string{`unpriced model "codex-auto-review" at 2026-09-10`}) {
		t.Errorf("codex warnings = %v", codex.PricingWarnings)
	}
	if codex.Turns != 1 || codex.ToolCalls != 1 || codex.TotalTokens != 1100 || codex.Failures.Tool != 1 {
		t.Errorf("codex metrics beside the missing rate = %+v", codex)
	}
	total := rep.Metrics.Total
	if total.CostUSD != nil || total.Pricing.Available || total.Pricing.Source == "" || total.Pricing.Checked == "" {
		t.Errorf("total cost = %v pricing = %+v", total.CostUSD, total.Pricing)
	}
	if total.Turns != 8 || total.TotalTokens != 6510 {
		t.Errorf("total metrics beside the missing rate = %d turns %d tokens", total.Turns, total.TotalTokens)
	}
	if rep.Metrics.Parent.CostUSD == nil {
		t.Error("parent cost is null though every parent turn priced")
	}

	// A Claude model absent from rates.json, on its own.
	other, _ := openStore(t)
	importLines(t, other,
		`{"v":1,"kind":"run","run_id":"run-unpriced","ticket":"loom/u-0001","runtime":"claude-code","agent":"claude-code","session_id":"sess-u","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-u","run_id":"run-unpriced","execution_kind":"root","agent":"claude-code","session_id":"sess-u","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	sess := oneTurn(summary.AgentClaude, "sess-u", "claude-unknown-9", begin, begin.Add(time.Minute), 100, 50, 10, summary.KindRead, 200)
	sess.Turns[0].UserMessage = workInvocation("loom/u-0001")
	writeSession(t, other, sess)
	r := build(t, other, "run-unpriced")
	m := r.Metrics.Total
	if m.CostUSD != nil || !reflect.DeepEqual(m.PricingWarnings, []string{`unpriced model "claude-unknown-9" at 2026-09-10`}) || m.Pricing.Available {
		t.Errorf("unpriced run: cost %v warnings %v pricing %+v", m.CostUSD, m.PricingWarnings, m.Pricing)
	}
	if m.Turns != 1 || m.ToolCalls != 1 || m.TotalTokens != 160 || !reflect.DeepEqual(m.Models, []string{"claude-unknown-9"}) {
		t.Errorf("unpriced run metrics = %+v", m)
	}
	if r.Telemetry.State != StateComplete {
		t.Errorf("a missing rate is not a telemetry gap: %+v", r.Telemetry)
	}
}

// AC6: a child whose named session has not arrived leaves its own cost and
// every scope it counts toward null with the cause, while the parent stays
// priced; the session arriving prices it.
func TestCompletedChildWithoutTranscriptIsTelemetryGap(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-no-child-transcript","ticket":"loom/m-0001","runtime":"claude-code","agent":"claude-code","session_id":"measured-root","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-measured","run_id":"run-no-child-transcript","execution_kind":"root","agent":"claude-code","session_id":"measured-root","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"child-no-transcript","run_id":"run-no-child-transcript","parent_execution_id":"root-measured","execution_kind":"subagent","started_at":"2026-09-10T12:01:00Z","ended_at":"2026-09-10T12:05:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	root := oneTurn(summary.AgentClaude, "measured-root", claudeModel, begin, begin.Add(time.Minute), 100, 0, 10, summary.KindRead, 200)
	root.Turns[0].UserMessage = workInvocation("loom/m-0001")
	writeSession(t, st, root)
	rep := build(t, st, "run-no-child-transcript")
	if rep.Telemetry.State != StatePartial || !reflect.DeepEqual(rep.Telemetry.Gaps, []string{"execution child-no-transcript has no transcript"}) {
		t.Errorf("completed child telemetry = %+v", rep.Telemetry)
	}
	if rep.Metrics.Parent.TokenUsageUnavailable || !rep.Metrics.Total.TokenUsageUnavailable || !rep.Metrics.Total.ToolTimeUnavailable || rep.Metrics.Total.CostUSD != nil {
		t.Errorf("missing child measurement availability = %+v", rep.Metrics)
	}
}

func TestMissingSessionLeavesCostUnknown(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-missing","ticket":"loom/m-0001","runtime":"claude-code","agent":"claude-code","session_id":"sess-m-root","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-m","run_id":"run-missing","execution_kind":"root","agent":"claude-code","session_id":"sess-m-root","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"stage-m-work-1-1","run_id":"run-missing","parent_execution_id":"root-m","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"sess-m-child","started_at":"2026-09-10T12:01:00Z","ended_at":"2026-09-10T12:05:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	root := oneTurn(summary.AgentClaude, "sess-m-root", claudeModel, begin, begin.Add(time.Minute), 100, 0, 10, summary.KindRead, 200)
	root.Turns[0].UserMessage = workInvocation("loom/m-0001")
	writeSession(t, st, root)

	rep := build(t, st, "run-missing")
	child := execution(t, rep, "stage-m-work-1-1").Metrics
	warn := "stage-m-work-1-1: session not in summaries.db"
	if child.CostUSD != nil || child.Pricing.Available || !reflect.DeepEqual(child.PricingWarnings, []string{warn}) {
		t.Errorf("child with missing session: cost %v pricing %+v warnings %v", child.CostUSD, child.Pricing, child.PricingWarnings)
	}
	for name, m := range map[string]Metrics{"descendants": rep.Metrics.Descendants, "total": rep.Metrics.Total} {
		wire, _ := json.Marshal(m)
		if !m.TokenUsageUnavailable || !strings.Contains(string(wire), `"total_tokens":null`) {
			t.Errorf("%s missing transcript tokens encoded as measured: %s", name, wire)
		}
		if m.CostUSD != nil || m.Pricing.Available || !strings.Contains(strings.Join(m.PricingWarnings, "\n"), warn) {
			t.Errorf("%s: cost %v pricing %+v warnings %v, want null with the cause", name, m.CostUSD, m.Pricing, m.PricingWarnings)
		}
	}
	// 100·5 + 10·25 per million.
	parent := rep.Metrics.Parent
	if parent.TokenUsageUnavailable || tokens(t, rep.Metrics.Total, "claude-code").Total != parent.TotalTokens {
		t.Error("missing child erased measured parent usage")
	}
	if parent.CostUSD == nil || *parent.CostUSD != 0.00075 || !parent.Pricing.Available || len(parent.PricingWarnings) != 0 {
		t.Errorf("parent beside the missing session: cost %v pricing %+v warnings %v", deref(parent.CostUSD), parent.Pricing, parent.PricingWarnings)
	}
	if !strings.Contains(strings.Join(rep.Telemetry.Gaps, "\n"), "session claude-code/sess-m-child not in summaries.db") {
		t.Errorf("gaps = %v", rep.Telemetry.Gaps)
	}

	writeSession(t, st, oneTurn(summary.AgentClaude, "sess-m-child", claudeModel, begin.Add(time.Minute), begin.Add(5*time.Minute), 200, 0, 20, summary.KindEdit, 300))
	rep = build(t, st, "run-missing")
	child = execution(t, rep, "stage-m-work-1-1").Metrics
	if child.CostUSD == nil || *child.CostUSD != 0.0015 || !child.Pricing.Available || len(child.PricingWarnings) != 0 {
		t.Errorf("child after its session arrived: cost %v pricing %+v warnings %v", deref(child.CostUSD), child.Pricing, child.PricingWarnings)
	}
	total := rep.Metrics.Total
	if total.TokenUsageUnavailable || child.TokenUsageUnavailable {
		t.Error("arriving transcript did not resolve token availability")
	}
	if total.CostUSD == nil || *total.CostUSD != 0.00225 || !total.Pricing.Available || len(total.PricingWarnings) != 0 {
		t.Errorf("total after the session arrived: cost %v pricing %+v warnings %v", deref(total.CostUSD), total.Pricing, total.PricingWarnings)
	}
	if rep.Telemetry.State != StateComplete {
		t.Errorf("telemetry after the session arrived = %+v, want complete", rep.Telemetry)
	}
}

// A recorded run naming no transcript — the Codex render's form — reports
// its root as a gap rather than complete; once a codex-cli session holding
// the /work invocation for its ticket spans its start, the run is joined to
// it and the parent scope meters that session's turn under the invocation.
func TestRecordWithoutSessionIsAGapUntilJoined(t *testing.T) {
	st, _ := openStore(t)
	const ticket = "loom/cx-0001"
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-cx","ticket":"`+ticket+`","runtime":"codex-cli","started_at":"2026-09-10T12:02:00Z","ended_at":"2026-09-10T12:20:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-run-cx","run_id":"run-cx","execution_kind":"root","started_at":"2026-09-10T12:02:00Z","ended_at":"2026-09-10T12:20:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"lens-cx-security-r1-a1","run_id":"run-cx","parent_execution_id":"root-run-cx","execution_kind":"lens","lens":"security","round":1,"attempt":1,"agent":"codex-cli","session_id":"sess-cx-lens","started_at":"2026-09-10T12:10:00Z","ended_at":"2026-09-10T12:15:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	writeSession(t, st, oneTurn(summary.AgentCodex, "sess-cx-lens", codexModel, begin.Add(10*time.Minute), begin.Add(15*time.Minute), 500, 100, 50, summary.KindBash, 1500))

	rep := build(t, st, "run-cx")
	if rep.Run.TranscriptBasis != "" || rep.Run.Transcript != nil {
		t.Errorf("unjoined run: transcript %+v basis %q, want none", rep.Run.Transcript, rep.Run.TranscriptBasis)
	}
	if rep.Telemetry.State != StatePartial || rep.Telemetry.RootSpan != "" {
		t.Errorf("unjoined telemetry = %+v, want partial with no root span", rep.Telemetry)
	}
	if !strings.Contains(strings.Join(rep.Telemetry.Gaps, "\n"), "root execution root-run-cx has no transcript; parent not metered") {
		t.Errorf("gaps = %v, want the root's missing transcript named", rep.Telemetry.Gaps)
	}
	if rep.Metrics.Parent.Turns != 0 || rep.Metrics.Descendants.Turns != 1 {
		t.Errorf("unjoined scopes = parent %d turns descendants %d turns, want 0 and the lens's 1", rep.Metrics.Parent.Turns, rep.Metrics.Descendants.Turns)
	}
	if !rep.Metrics.Parent.TokenUsageUnavailable || !rep.Metrics.Total.TokenUsageUnavailable || rep.Metrics.Descendants.TokenUsageUnavailable {
		t.Error("unnamed parent transcript availability was lost or erased measured descendants")
	}

	// The parent session, opened by the typed Codex invocation.
	parent := oneTurn(summary.AgentCodex, "sess-cx-parent", codexModel, begin, begin.Add(30*time.Minute), 2000, 800, 300, summary.KindBash, 4000)
	parent.Turns[0].UserMessage = "$work " + ticket
	writeSession(t, st, parent)

	rep = build(t, st, "run-cx")
	if rep.Run.TranscriptBasis != runs.BasisInvocation || rep.Run.Transcript == nil || rep.Run.Transcript.SessionID != "sess-cx-parent" {
		t.Fatalf("joined run: transcript %+v basis %q, want sess-cx-parent by invocation", rep.Run.Transcript, rep.Run.TranscriptBasis)
	}
	if rep.Telemetry.State != StateComplete || len(rep.Telemetry.Gaps) != 0 || rep.Telemetry.RootSpan != SpanInvocation {
		t.Errorf("joined telemetry = %+v, want complete over the invocation span", rep.Telemetry)
	}
	if rep.Executions[0].ExecutionID != "root-run-cx" || rep.Executions[0].Transcript == nil || rep.Executions[0].Transcript.SessionID != "sess-cx-parent" {
		t.Errorf("root execution = %+v, want the joined transcript", rep.Executions[0])
	}
	p := rep.Metrics.Parent
	if p.Turns != 1 || p.ToolCalls != 1 || p.ToolCallsByKind["bash"] != 1 || p.ToolTimeMs != 4000 {
		t.Errorf("parent = %d turns %d tool calls %v %dms", p.Turns, p.ToolCalls, p.ToolCallsByKind, p.ToolTimeMs)
	}
	if got := tokens(t, p, "codex-cli"); got != (Tokens{Input: 2000, Output: 300, CacheRead: 800, CacheSemantics: CacheReadInsideInput, Total: 2300}) {
		t.Errorf("parent codex tokens = %+v", got)
	}
	if rep.Metrics.Descendants.Turns != 1 || rep.Metrics.Total.Turns != 2 || rep.Metrics.Total.TotalTokens != 2300+550 {
		t.Errorf("scopes = descendants %d turns total %d turns %d tokens", rep.Metrics.Descendants.Turns, rep.Metrics.Total.Turns, rep.Metrics.Total.TotalTokens)
	}
	// Each scope priced under OpenAI's accounting at gpt-5.6-sol's rate:
	// parent (2000−800)·4 + 800·0.4 + 300·20 = 11120; lens (500−100)·4 +
	// 100·0.4 + 50·20 = 2640; per million, and the total is their sum.
	d, tot := rep.Metrics.Descendants, rep.Metrics.Total
	if p.CostUSD == nil || *p.CostUSD != 0.01112 || d.CostUSD == nil || *d.CostUSD != 0.00264 || tot.CostUSD == nil || *tot.CostUSD != 0.01376 {
		t.Errorf("costs = parent %v descendants %v total %v, want 0.01112, 0.00264 and 0.01376", deref(p.CostUSD), deref(d.CostUSD), deref(tot.CostUSD))
	}
	if len(tot.PricingWarnings) != 0 || !tot.Pricing.Available {
		t.Errorf("total pricing = %+v warnings = %v, want available and none", tot.Pricing, tot.PricingWarnings)
	}
}

// weftRun is a Weft run's records: a synthetic root with no transcript and
// two stage attempts, each its own Claude session. The run record carries
// root_transcript when declared is set, on its start and end records as weft
// writes them.
func weftRun(runID string, declared bool, extra ...string) []string {
	decl := ""
	if declared {
		decl = `,"root_transcript":"none"`
	}
	root := "root-" + runID
	return append([]string{
		`{"v":1,"kind":"run","run_id":"` + runID + `","ticket":"weft-e2e/add-div-op-49c3","runtime":"weft","producer":"weft@0.9.0","started_at":"2026-09-10T12:00:00Z"` + decl + `}`,
		`{"v":1,"kind":"execution","run_id":"` + runID + `","execution_id":"` + root + `","execution_kind":"root","started_at":"2026-09-10T12:00:00Z","ended_at":"2026-09-10T12:30:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","run_id":"` + runID + `","execution_id":"stage-work-` + runID + `","parent_execution_id":"` + root + `","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"sess-work-` + runID + `","started_at":"2026-09-10T12:01:00Z","ended_at":"2026-09-10T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","run_id":"` + runID + `","execution_id":"stage-review-` + runID + `","parent_execution_id":"` + root + `","execution_kind":"stage","stage":"review","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"sess-review-` + runID + `","started_at":"2026-09-10T12:11:00Z","ended_at":"2026-09-10T12:20:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"run","run_id":"` + runID + `","ended_at":"2026-09-10T12:30:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T12:30:00Z"` + decl + `}`,
	}, extra...)
}

func writeWeftStages(t *testing.T, st *summaries.Store, runID string) {
	t.Helper()
	begin := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	writeSession(t, st, oneTurn(summary.AgentClaude, "sess-work-"+runID, claudeModel, begin.Add(time.Minute), begin.Add(10*time.Minute), 1000, 4000, 200, summary.KindEdit, 500))
	writeSession(t, st, oneTurn(summary.AgentClaude, "sess-review-"+runID, claudeModel, begin.Add(11*time.Minute), begin.Add(20*time.Minute), 600, 2000, 100, summary.KindBash, 700))
}

// A run declaring root_transcript "none" meters its synthetic root as zero:
// the total is the descendants' tokens and cost, and with nothing else
// missing the telemetry is complete.
func TestDeclaredTranscriptlessRootTotals(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st, weftRun("run-weft", true)...)
	writeWeftStages(t, st, "run-weft")

	rep := build(t, st, "run-weft")
	if rep.Run.TranscriptBasis != runs.BasisNone || rep.Run.Transcript != nil {
		t.Errorf("run transcript %+v basis %q, want none declared", rep.Run.Transcript, rep.Run.TranscriptBasis)
	}
	if rep.Telemetry.State != StateComplete || len(rep.Telemetry.Gaps) != 0 {
		t.Errorf("telemetry = %+v, want complete with no gaps", rep.Telemetry)
	}
	p, d, tot := rep.Metrics.Parent, rep.Metrics.Descendants, rep.Metrics.Total
	if p.TokenUsageUnavailable || d.TokenUsageUnavailable || tot.TokenUsageUnavailable {
		t.Fatalf("token availability: parent %v descendants %v total %v, want all measured", p.TokenUsageUnavailable, d.TokenUsageUnavailable, tot.TokenUsageUnavailable)
	}
	if p.TotalTokens != 0 || d.TotalTokens == 0 || tot.TotalTokens != d.TotalTokens {
		t.Errorf("total_tokens = parent %d descendants %d total %d, want 0, measured, and the descendants'", p.TotalTokens, d.TotalTokens, tot.TotalTokens)
	}
	if p.CostUSD == nil || *p.CostUSD != 0 || d.CostUSD == nil || *d.CostUSD == 0 || tot.CostUSD == nil || *tot.CostUSD != *d.CostUSD {
		t.Errorf("cost = parent %v descendants %v total %v, want 0, priced, and the descendants'", deref(p.CostUSD), deref(d.CostUSD), deref(tot.CostUSD))
	}
	if !tot.Pricing.Available || len(tot.PricingWarnings) != 0 {
		t.Errorf("total pricing = %+v warnings %v, want available and none", tot.Pricing, tot.PricingWarnings)
	}
	body, err := json.Marshal(tot)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		TotalTokens *int64 `json:"total_tokens"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.TotalTokens == nil || *wire.TotalTokens != d.TotalTokens {
		t.Errorf("wire total_tokens = %v, want %d", wire.TotalTokens, d.TotalTokens)
	}
}

// Without the declaration a root with no transcript and no joinable session
// is still the gap it always was: the parent is unmetered and the total null.
func TestUndeclaredTranscriptlessRootStillGap(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st, weftRun("run-undeclared", false)...)
	writeWeftStages(t, st, "run-undeclared")

	rep := build(t, st, "run-undeclared")
	if rep.Run.TranscriptBasis != "" || rep.Run.Transcript != nil {
		t.Errorf("run transcript %+v basis %q, want none", rep.Run.Transcript, rep.Run.TranscriptBasis)
	}
	if rep.Telemetry.State != StatePartial {
		t.Errorf("telemetry = %+v, want partial", rep.Telemetry)
	}
	if want := []string{"root execution root-run-undeclared has no transcript; parent not metered"}; !reflect.DeepEqual(rep.Telemetry.Gaps, want) {
		t.Errorf("gaps = %v, want %v", rep.Telemetry.Gaps, want)
	}
	tot := rep.Metrics.Total
	if !rep.Metrics.Parent.TokenUsageUnavailable || !tot.TokenUsageUnavailable || tot.CostUSD != nil {
		t.Errorf("total: unavailable %v cost %v, want unavailable and unpriced", tot.TokenUsageUnavailable, deref(tot.CostUSD))
	}
	body, err := json.Marshal(tot)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"total_tokens":null`)) {
		t.Errorf("wire total = %s, want total_tokens null", body)
	}
}

// The declaration removes the root's gap and nothing else: a pending
// execution and an unfolded session still leave the run partial.
func TestDeclaredRootOtherGapStaysPartial(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st, weftRun("run-weft-gap", true,
		`{"v":1,"kind":"execution","run_id":"run-weft-gap","execution_id":"stage-work-2","parent_execution_id":"root-run-weft-gap","execution_kind":"stage","stage":"work","stage_occurrence":2,"attempt":1,"agent":"claude-code","session_id":"sess-unfolded","started_at":"2026-09-10T12:21:00Z"}`,
	)...)
	writeWeftStages(t, st, "run-weft-gap")

	rep := build(t, st, "run-weft-gap")
	if rep.Run.TranscriptBasis != runs.BasisNone {
		t.Errorf("basis = %q, want none", rep.Run.TranscriptBasis)
	}
	if rep.Telemetry.State != StatePartial {
		t.Errorf("telemetry = %+v, want partial", rep.Telemetry)
	}
	gaps := strings.Join(rep.Telemetry.Gaps, "\n")
	if !strings.Contains(gaps, "execution stage-work-2 still pending") || !strings.Contains(gaps, "session claude-code/sess-unfolded not in summaries.db") {
		t.Errorf("gaps = %v, want the pending execution and the unfolded session named", rep.Telemetry.Gaps)
	}
	if strings.Contains(gaps, "root execution") {
		t.Errorf("gaps = %v, want no root gap under the declaration", rep.Telemetry.Gaps)
	}
	if !rep.Metrics.Total.TokenUsageUnavailable || rep.Metrics.Parent.TokenUsageUnavailable {
		t.Errorf("availability: parent %v total %v, want the parent measured as zero and the total unavailable for the unfolded session", rep.Metrics.Parent.TokenUsageUnavailable, rep.Metrics.Total.TokenUsageUnavailable)
	}
}

// humanRecord is the execution a producer writes for one human interaction
// with the run, parented on parentID.
func humanRecord(runID, executionID, parentID string) string {
	return `{"v":1,"kind":"execution","run_id":"` + runID + `","execution_id":"` + executionID + `","parent_execution_id":"` + parentID + `","execution_kind":"human","producer":"weft@0.9.0","started_at":"2026-09-10T12:10:30Z","ended_at":"2026-09-10T12:10:50Z","outcome":"completed"}`
}

// A hosted answer reaches the run through no transcript, so the producer
// declares it. The declared run reports exactly one more human interaction,
// in the parent and total scopes, and nothing else moves: no turn, token,
// cost or gap.
func TestDeclaredHumanInteractionCountsOnce(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st, weftRun("run-quiet", true)...)
	writeWeftStages(t, st, "run-quiet")
	importLines(t, st, weftRun("run-asked", true, humanRecord("run-asked", "human-asked", "root-run-asked"))...)
	writeWeftStages(t, st, "run-asked")

	quiet, asked := build(t, st, "run-quiet"), build(t, st, "run-asked")
	for _, c := range []struct {
		scope         string
		without, with Metrics
		more          int
	}{
		{"parent", quiet.Metrics.Parent, asked.Metrics.Parent, 1},
		{"descendants", quiet.Metrics.Descendants, asked.Metrics.Descendants, 0},
		{"total", quiet.Metrics.Total, asked.Metrics.Total, 1},
	} {
		if c.with.HumanInteractions != c.without.HumanInteractions+c.more {
			t.Errorf("%s human_interactions = %d with the record, %d without, want %d more", c.scope, c.with.HumanInteractions, c.without.HumanInteractions, c.more)
		}
		if c.with.Turns != c.without.Turns || c.with.TotalTokens != c.without.TotalTokens || c.with.Transcripts != c.without.Transcripts || c.with.ToolCalls != c.without.ToolCalls {
			t.Errorf("%s with the record = %d turns %d tokens %d transcripts %d calls, without = %d/%d/%d/%d", c.scope,
				c.with.Turns, c.with.TotalTokens, c.with.Transcripts, c.with.ToolCalls,
				c.without.Turns, c.without.TotalTokens, c.without.Transcripts, c.without.ToolCalls)
		}
		if c.with.CostUSD == nil || c.without.CostUSD == nil || *c.with.CostUSD != *c.without.CostUSD || c.with.TokenUsageUnavailable {
			t.Errorf("%s cost = %v with the record, %v without, want equal and priced", c.scope, deref(c.with.CostUSD), deref(c.without.CostUSD))
		}
	}
	if quiet.Metrics.Total.HumanInteractions != 0 {
		t.Errorf("run without the record reports %d human interactions, want 0: a transcriptless root has no turns", quiet.Metrics.Total.HumanInteractions)
	}
	if asked.Telemetry.State != StateComplete || len(asked.Telemetry.Gaps) != 0 {
		t.Errorf("telemetry = %+v, want complete: a human execution has no transcript by construction", asked.Telemetry)
	}
	human := execution(t, asked, "human-asked")
	if human.Placement != PlacementTree || !human.Counted || human.Transcript != nil {
		t.Errorf("human = placement %q counted %v transcript %+v, want counted in the tree with none", human.Placement, human.Counted, human.Transcript)
	}
	if m := human.Metrics; m.HumanInteractions != 1 || m.Turns != 0 || m.Transcripts != 0 || len(m.TokensByRuntime) != 0 || m.CostUSD == nil || *m.CostUSD != 0 {
		t.Errorf("human metrics = %+v, want one interaction and nothing metered", m)
	}
}

// A human record that breaks its shape is rejected with a validation code
// and not counted: one carrying a transcript is skipped at import, one hung
// off a stage instead of the root is unresolved with invalid_parent and named
// as a gap.
func TestMalformedHumanInteractionIsNotCounted(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st, weftRun("run-transcript", true,
		`{"v":1,"kind":"execution","run_id":"run-transcript","execution_id":"human-transcript","parent_execution_id":"root-run-transcript","execution_kind":"human","agent":"claude-code","session_id":"sess-work-run-transcript","started_at":"2026-09-10T12:10:30Z","ended_at":"2026-09-10T12:10:50Z","outcome":"completed"}`,
	)...)
	writeWeftStages(t, st, "run-transcript")
	importLines(t, st, weftRun("run-misparented", true, humanRecord("run-misparented", "human-misparented", "stage-work-run-misparented"))...)
	writeWeftStages(t, st, "run-misparented")

	transcript := build(t, st, "run-transcript")
	if transcript.Metrics.Total.HumanInteractions != 0 || len(transcript.Executions) != 3 {
		t.Errorf("transcript-carrying human: %d interactions over %v, want 0 and the record not stored", transcript.Metrics.Total.HumanInteractions, ids(transcript.Executions))
	}
	if len(transcript.Diagnostics) != 1 || transcript.Diagnostics[0].Code != summaries.DiagInvalidValue ||
		transcript.Diagnostics[0].ExecutionID != "human-transcript" || transcript.Diagnostics[0].Detail != "kind=execution field=agent" {
		t.Errorf("diagnostics = %+v, want %s on agent", transcript.Diagnostics, summaries.DiagInvalidValue)
	}

	misparented := build(t, st, "run-misparented")
	for scope, m := range map[string]Metrics{"parent": misparented.Metrics.Parent, "descendants": misparented.Metrics.Descendants, "total": misparented.Metrics.Total} {
		if m.HumanInteractions != 0 {
			t.Errorf("%s human_interactions = %d, want 0 for a human hung off a stage", scope, m.HumanInteractions)
		}
	}
	human := execution(t, misparented, "human-misparented")
	if human.Placement != PlacementUnresolved || human.Counted {
		t.Errorf("misparented human = placement %q counted %v, want unresolved and not counted", human.Placement, human.Counted)
	}
	if len(misparented.Diagnostics) != 1 || misparented.Diagnostics[0].Code != runs.DiagInvalidParent || misparented.Diagnostics[0].ExecutionID != "human-misparented" {
		t.Errorf("diagnostics = %+v, want %s", misparented.Diagnostics, runs.DiagInvalidParent)
	}
	if want := []string{"execution human-misparented is unresolved; not counted"}; !reflect.DeepEqual(misparented.Telemetry.Gaps, want) {
		t.Errorf("gaps = %v, want %v", misparented.Telemetry.Gaps, want)
	}
}

// A Claude root with a Codex child: each scope is priced under its own
// runtime's cache accounting and at its own model's rate, and the total is
// the sum of the two.
func TestMixedRuntimeScopesPriceSeparatelyAndSum(t *testing.T) {
	st, _ := openStore(t)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-mixed","ticket":"loom/mx-0001","runtime":"claude-code","agent":"claude-code","session_id":"sess-mx-root","started_at":"2026-09-15T12:00:00Z","ended_at":"2026-09-15T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-mx","run_id":"run-mixed","execution_kind":"root","agent":"claude-code","session_id":"sess-mx-root","started_at":"2026-09-15T12:00:00Z","ended_at":"2026-09-15T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"lens-mx-security-r1-a1","run_id":"run-mixed","parent_execution_id":"root-mx","execution_kind":"lens","lens":"security","round":1,"attempt":1,"agent":"codex-cli","session_id":"sess-mx-lens","started_at":"2026-09-15T12:01:00Z","ended_at":"2026-09-15T12:05:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	root := oneTurn(summary.AgentClaude, "sess-mx-root", claudeModel, begin, begin.Add(time.Minute), 100, 0, 10, summary.KindRead, 200)
	root.Turns[0].UserMessage = workInvocation("loom/mx-0001")
	writeSession(t, st, root)
	writeSession(t, st, oneTurn(summary.AgentCodex, "sess-mx-lens", "gpt-6-astra", begin.Add(time.Minute), begin.Add(5*time.Minute), 1000, 600, 100, summary.KindBash, 300))

	rep := build(t, st, "run-mixed")
	parent, desc, total := rep.Metrics.Parent, rep.Metrics.Descendants, rep.Metrics.Total
	// Parent: claude-opus-5, 100·5 + 10·25 = 750. Descendant: gpt-6-astra at
	// its 2026-09-03 rate with the cache read inside the input, (1000−600)·10
	// + 600·1 + 100·50 = 9600. Per million; the total is their sum.
	if parent.CostUSD == nil || *parent.CostUSD != 0.00075 || desc.CostUSD == nil || *desc.CostUSD != 0.0096 || total.CostUSD == nil || *total.CostUSD != 0.01035 {
		t.Errorf("costs = parent %v descendants %v total %v, want 0.00075, 0.0096 and 0.01035", deref(parent.CostUSD), deref(desc.CostUSD), deref(total.CostUSD))
	}
	if len(total.PricingWarnings) != 0 || !total.Pricing.Available {
		t.Errorf("total pricing = %+v warnings = %v, want available and none", total.Pricing, total.PricingWarnings)
	}
	if got := tokens(t, total, "codex-cli"); got != (Tokens{Input: 1000, Output: 100, CacheRead: 600, CacheSemantics: CacheReadInsideInput, Total: 1100}) {
		t.Errorf("codex tokens = %+v, want the recorded counters under cache_read_included_in_input", got)
	}
	if got := tokens(t, total, "claude-code"); got != (Tokens{Input: 100, Output: 10, CacheSemantics: CacheSeparate, Total: 110}) {
		t.Errorf("claude tokens = %+v", got)
	}

	// A Codex cache read larger than its input is a broken record: the unit
	// and every scope holding it go unpriced with the cause, the parent
	// stays priced.
	writeSession(t, st, oneTurn(summary.AgentCodex, "sess-mx-lens", "gpt-6-astra", begin.Add(time.Minute), begin.Add(5*time.Minute), 100, 200, 10, summary.KindBash, 300))
	rep = build(t, st, "run-mixed")
	want := []string{"lens-mx-security-r1-a1 turn 0" + workreport.CacheReadExceedsInput}
	if rep.Metrics.Total.CostUSD != nil || !reflect.DeepEqual(rep.Metrics.Total.PricingWarnings, want) || rep.Metrics.Parent.CostUSD == nil {
		t.Errorf("total cost = %v warnings = %v parent cost = %v, want null, %v and the parent priced", deref(rep.Metrics.Total.CostUSD), rep.Metrics.Total.PricingWarnings, deref(rep.Metrics.Parent.CostUSD), want)
	}
}

// cursorRun folds a recorded Cursor run whose root session holds one turn
// with the given counters, and returns its report.
func cursorRun(t *testing.T, model string, usageUnavailable bool, input, cacheRead, output int64) *Report {
	t.Helper()
	st, _ := openStore(t)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-cu","ticket":"loom/cu-0001","runtime":"cursor-cli","agent":"cursor-cli","session_id":"sess-cu","started_at":"2026-09-15T12:00:00Z","ended_at":"2026-09-15T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-cu","run_id":"run-cu","execution_kind":"root","agent":"cursor-cli","session_id":"sess-cu","started_at":"2026-09-15T12:00:00Z","ended_at":"2026-09-15T12:10:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	sess := oneTurn(summary.AgentCursor, "sess-cu", model, begin, begin.Add(time.Minute), input, cacheRead, output, summary.KindRead, 200)
	sess.Turns[0].UserMessage = "$work loom/cu-0001"
	sess.UsageUnavailable = usageUnavailable
	writeSession(t, st, sess)
	return build(t, st, "run-cu")
}

// A Cursor session that recorded billable counters prices at the rate the
// Cursor page states for its identity when no cache token is involved; a
// cache token has no documented accounting and leaves the cost null with
// the reason; and the occupancy-only journals Cursor writes today fold with
// usage_known = 0, so nothing is counted as a token and nothing is priced.
func TestCursorUsageIsPricedOnlyWhenBillableAndUnambiguous(t *testing.T) {
	// Composer 2.5 (Fast): 1000·3 + 100·15 = 4500 per million.
	m := cursorRun(t, "composer-2.5-fast", false, 1000, 0, 100).Metrics.Total
	if m.CostUSD == nil || *m.CostUSD != 0.0045 || len(m.PricingWarnings) != 0 || m.TokenUsageUnavailable {
		t.Errorf("known usage: cost %v warnings %v unavailable %v, want 0.0045, none and measured", deref(m.CostUSD), m.PricingWarnings, m.TokenUsageUnavailable)
	}
	if got := tokens(t, m, "cursor-cli"); got != (Tokens{Input: 1000, Output: 100, CacheSemantics: CacheUnknown, Total: 1100}) {
		t.Errorf("cursor tokens = %+v", got)
	}

	m = cursorRun(t, "composer-2.5-fast", false, 1000, 400, 100).Metrics.Total
	want := []string{"root-cu turn 0: cache accounting semantics unknown for cursor-cli"}
	if m.CostUSD != nil || !reflect.DeepEqual(m.PricingWarnings, want) || m.Pricing.Available {
		t.Errorf("cache read under unknown semantics: cost %v warnings %v, want null and %v", deref(m.CostUSD), m.PricingWarnings, want)
	}

	m = cursorRun(t, "composer-2.5-fast", true, 0, 0, 0).Metrics.Total
	want = []string{"root-cu: token usage not recorded"}
	if !m.TokenUsageUnavailable || m.CostUSD != nil || !reflect.DeepEqual(m.PricingWarnings, want) {
		t.Errorf("occupancy-only session: unavailable %v cost %v warnings %v, want unavailable, null and %v", m.TokenUsageUnavailable, deref(m.CostUSD), m.PricingWarnings, want)
	}
	tok := tokens(t, m, "cursor-cli")
	if !tok.Unavailable || tok.Input != 0 || tok.Output != 0 || tok.CacheRead != 0 || tok.CacheSemantics != CacheUnknown {
		t.Errorf("occupancy-only bucket = %+v, want unavailable with nothing counted", tok)
	}
	wire, _ := json.Marshal(m)
	if !strings.Contains(string(wire), `"total_tokens":null`) || !strings.Contains(string(wire), `"cost_usd":null`) {
		t.Errorf("occupancy-only wire = %s, want null total tokens and cost", wire)
	}
}

// A recorded Claude run whose transcript holds no commitment line — none
// survives in a transcript since Claude Code 2.1.268 — still reports each
// lens once in the round its execution record declares: the record, naming
// no dispatch, joins the router call whose window holds its start, the
// subagent dispatches in the same turn follow it into that round, and the
// routed lens is one attempt carrying both sides of the join.
func TestRecordedRoundPlacesAttemptsWithNoCommitmentLine(t *testing.T) {
	st, _ := openStore(t)
	const (
		ticket  = "loom/no-line-0001"
		session = "sess-no-line"
		router  = "~/.codex/codex-lens.sh --lens security --payload /tmp/c/context.md > /tmp/c/verdict.txt"
	)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-no-line","ticket":"`+ticket+`","runtime":"claude-code","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-12T04:00:00Z","ended_at":"2026-09-12T04:30:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-no-line","run_id":"run-no-line","execution_kind":"root","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-12T04:00:00Z","ended_at":"2026-09-12T04:30:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"lens-no-line-security-r1-a1","run_id":"run-no-line","parent_execution_id":"root-no-line","execution_kind":"lens","lens":"security","round":1,"attempt":1,"agent":"codex-cli","session_id":"sess-no-line-lens","started_at":"2026-09-12T04:03:15Z","ended_at":"2026-09-12T04:03:23Z","outcome":"completed"}`,
	)
	day := func(hhmmss string) time.Time { return at(hhmmss).AddDate(0, 0, 2) }
	verdict := func(name string) string {
		return `{"lens": "` + name + `", "verdict": "satisfied", "summary": "Fine."}`
	}
	sum := &summary.SessionSummary{
		SessionID: session,
		Agent:     summary.AgentClaude,
		StartTime: day("04:00:00"),
		EndTime:   day("04:30:00"),
		Turns: []summary.Turn{
			{Idx: 0, UserMessage: workInvocation(ticket), AssistantText: "Fanning out.", StartedAt: day("04:00:00"), EndedAt: day("04:04:00"), Model: claudeModel, InputTokens: 100, OutputTokens: 50},
			{Idx: 1, UserMessage: notification("toolu_c", verdict("contract")), AssistantText: "Contract in.", StartedAt: day("04:05:00"), EndedAt: day("04:05:10"), Model: claudeModel, InputTokens: 50, OutputTokens: 10},
			{Idx: 2, UserMessage: notification("toolu_q", verdict("quality")), AssistantText: "Quality in.", StartedAt: day("04:06:00"), EndedAt: day("04:06:10"), Model: claudeModel, InputTokens: 50, OutputTokens: 10},
		},
		ToolCalls: []summary.ToolCall{
			{TurnIdx: 0, CallID: "toolu_c", Kind: summary.KindTask, ToolName: "Agent", KeyArg: "Contract lens round 1", StartedAt: day("04:03:10"), DurationMs: 120000},
			{TurnIdx: 0, CallID: "toolu_q", Kind: summary.KindTask, ToolName: "Agent", KeyArg: "Quality lens round 1", StartedAt: day("04:03:11"), DurationMs: 120000},
			{TurnIdx: 0, CallID: "toolu_b", Kind: summary.KindBash, ToolName: "Bash", KeyArg: router, StartedAt: day("04:03:13"), DurationMs: 10367},
		},
	}
	for idx, id := range map[int]string{1: "toolu_c", 2: "toolu_q"} {
		for _, b := range lens.Extract(sum.Turns[idx].UserMessage) {
			sum.LensResponses = append(sum.LensResponses, summary.LensResponse{
				TurnIdx: idx, Origin: summary.OriginTaskNotification, DispatchID: id, SourceLine: idx + 1, At: sum.Turns[idx].StartedAt, Block: b,
			})
		}
	}
	writeSession(t, st, sum)
	writeSession(t, st, oneTurn(summary.AgentCodex, "sess-no-line-lens", codexModel, day("04:03:15"), day("04:03:23"), 500, 100, 50, summary.KindBash, 1500))

	rep := build(t, st, "run-no-line")
	var groups []string
	for _, g := range rep.Lenses {
		groups = append(groups, g.Lens+"/"+strconv.Itoa(g.Round)+"/"+strconv.Itoa(len(g.Attempts)))
	}
	if got := strings.Join(groups, " "); got != "contract/1/1 quality/1/1 security/1/1" {
		t.Fatalf("lens groups = %v, want each lens once in round 1", groups)
	}
	la := rep.Lenses[2].Attempts[0]
	if la.ExecutionID != "lens-no-line-security-r1-a1" || !la.Recorded || la.Status != "dispatched" || la.Outcome != "completed" || la.Metrics == nil || la.Metrics.Turns != 1 {
		t.Errorf("security attempt = %+v, want the record joined to the dispatched attempt", la)
	}
	if rep.Lenses[0].Attempts[0].Status != "parsed" || rep.Lenses[1].Attempts[0].Status != "parsed" {
		t.Errorf("contract = %+v quality = %+v, want both parsed", rep.Lenses[0].Attempts[0], rep.Lenses[1].Attempts[0])
	}
	if len(rep.Attempts) != 3 {
		t.Errorf("attempts = %+v, want one per lens", rep.Attempts)
	}
}

// Run d777ea83's shape: the router call's key argument was cut at 200
// chars before `--lens` — a scratchpad preamble ahead of the script — and
// its record carries no dispatch id. The cut row joins the record by time
// window and takes its lens, round and attempt: the security lens is one
// recorded attempt 1 in round 1, not a missing attempt 0 beside an
// unrecorded attempt 1.
func TestTruncatedRouterCallReportsAsOneRecordedAttempt(t *testing.T) {
	st, _ := openStore(t)
	const (
		ticket  = "loom/report-root-cross-d963"
		session = "sess-truncated-router"
		router  = "S=/private/tmp/claude-501/-Users-steve-code-loom/e377ca19-58fa-43ea-bd4c-94f2a6eb0c3d/scratchpad\nmkdir -p $S/lens-logs $S/verdicts\n/Users/steve/.claude/work-policy/d0ad82d1d69e/codex-lens.sh --runtime…"
	)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-truncated","ticket":"`+ticket+`","runtime":"claude-code","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-12T04:00:00Z","ended_at":"2026-09-12T04:30:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-truncated","run_id":"run-truncated","execution_kind":"root","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-12T04:00:00Z","ended_at":"2026-09-12T04:30:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"lens-security-r1-a1-e52f617f3d55","run_id":"run-truncated","parent_execution_id":"root-truncated","execution_kind":"lens","lens":"security","round":1,"attempt":1,"agent":"codex-cli","session_id":"sess-truncated-lens","started_at":"2026-09-12T04:03:15Z","ended_at":"2026-09-12T04:03:23Z","outcome":"completed"}`,
	)
	day := func(hhmmss string) time.Time { return at(hhmmss).AddDate(0, 0, 2) }
	verdict := func(name string) string {
		return `{"lens": "` + name + `", "verdict": "satisfied", "summary": "Fine."}`
	}
	sum := &summary.SessionSummary{
		SessionID: session,
		Agent:     summary.AgentClaude,
		StartTime: day("04:00:00"),
		EndTime:   day("04:30:00"),
		Turns: []summary.Turn{
			{Idx: 0, UserMessage: workInvocation(ticket), StartedAt: day("04:00:00"), EndedAt: day("04:04:00"), Model: claudeModel, InputTokens: 100, OutputTokens: 50,
				AssistantText: "dispatching (" + ticket + " round 1): contract, security"},
			{Idx: 1, UserMessage: notification("toolu_c", verdict("contract")), AssistantText: "Contract in.", StartedAt: day("04:05:00"), EndedAt: day("04:05:10"), Model: claudeModel, InputTokens: 50, OutputTokens: 10},
		},
		ToolCalls: []summary.ToolCall{
			{TurnIdx: 0, CallID: "toolu_c", Kind: summary.KindTask, ToolName: "Agent", KeyArg: "Contract lens round 1", StartedAt: day("04:03:10"), DurationMs: 120000},
			{TurnIdx: 0, CallID: "toolu_b", Kind: summary.KindBash, ToolName: "Bash", KeyArg: router, StartedAt: day("04:03:13"), DurationMs: 10367},
		},
	}
	for _, b := range lens.Extract(sum.Turns[1].UserMessage) {
		sum.LensResponses = append(sum.LensResponses, summary.LensResponse{
			TurnIdx: 1, Origin: summary.OriginTaskNotification, DispatchID: "toolu_c", SourceLine: 2, At: sum.Turns[1].StartedAt, Block: b,
		})
	}
	writeSession(t, st, sum)
	writeSession(t, st, oneTurn(summary.AgentCodex, "sess-truncated-lens", codexModel, day("04:03:15"), day("04:03:23"), 500, 100, 50, summary.KindBash, 1500))

	rep := build(t, st, "run-truncated")
	var groups []string
	for _, g := range rep.Lenses {
		groups = append(groups, g.Lens+"/"+strconv.Itoa(g.Round)+"/"+strconv.Itoa(len(g.Attempts)))
	}
	if got := strings.Join(groups, " "); got != "contract/1/1 security/1/1" {
		t.Fatalf("lens groups = %v, want each lens once in round 1", groups)
	}
	g := rep.Lenses[1]
	if g.Retries != 0 {
		t.Errorf("security retries = %d, want 0", g.Retries)
	}
	la := g.Attempts[0]
	if la.Attempt != 1 || !la.Recorded || la.ExecutionID != "lens-security-r1-a1-e52f617f3d55" || la.Status != "dispatched" || la.Outcome != "completed" {
		t.Errorf("security attempt = %+v, want attempt 1 recorded and joined to its record", la)
	}
	for _, g := range rep.Lenses {
		for _, a := range g.Attempts {
			if a.Status == "missing" {
				t.Errorf("%s round %d has a missing attempt: %+v", g.Lens, g.Round, a)
			}
		}
	}
}

// Run 9d4eeab9's shape, folded through the Claude parser: three rounds in
// one turn, contract and quality async subagents answering through
// hand-backs, security routed with an execution record per round. Every lens
// reports one attempt per round with no retries; the routed one is
// attributed to its record and the subagents to the transcript that paired
// their verdicts. A dispatch nothing answered and no record joined is
// attributed as unknown rather than left as empty fields.
func TestNativeSubagentLensesReportOneAttemptPerRound(t *testing.T) {
	st, _ := openStore(t)
	const (
		ticket  = "loom/handback-1"
		session = "handback-fixture"
	)
	lines := []string{
		`{"v":1,"kind":"run","run_id":"run-handback","ticket":"` + ticket + `","runtime":"claude-code","agent":"claude-code","session_id":"` + session + `","started_at":"2026-09-22T10:00:00Z","ended_at":"2026-09-22T10:40:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-handback","run_id":"run-handback","execution_kind":"root","agent":"claude-code","session_id":"` + session + `","started_at":"2026-09-22T10:00:00Z","ended_at":"2026-09-22T10:40:00Z","outcome":"completed"}`,
	}
	for r := 1; r <= 3; r++ {
		n := strconv.Itoa(r)
		lines = append(lines, `{"v":1,"kind":"execution","execution_id":"lens-security-r`+n+`","run_id":"run-handback","parent_execution_id":"root-handback","execution_kind":"lens","dispatch_id":"toolu_s`+n+`","lens":"security","round":`+n+`,"attempt":1,"started_at":"2026-09-22T10:`+n+`0:05Z","ended_at":"2026-09-22T10:`+n+`0:06Z","outcome":"completed"}`)
	}
	importLines(t, st, lines...)
	f, err := os.Open(filepath.Join("..", "parse", "claudeparse", "testdata", "lens_handback.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sum, err := claudeparse.Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	writeSession(t, st, sum)

	rep := build(t, st, "run-handback")
	var groups []string
	for _, g := range rep.Lenses {
		groups = append(groups, g.Lens+"/"+strconv.Itoa(g.Round)+"/"+strconv.Itoa(len(g.Attempts)))
	}
	if got, want := strings.Join(groups, " "), "contract/1/1 quality/1/1 security/1/1 contract/2/1 quality/2/1 security/2/1 contract/3/1 quality/3/1 security/3/1"; got != want {
		t.Fatalf("lens groups = %v, want %v", got, want)
	}
	for _, g := range rep.Lenses {
		a := g.Attempts[0]
		if g.Retries != 0 || a.Attempt != 1 || a.Superseded || a.Status != workreport.AttemptParsed || a.Verdict == "" || a.ContextState != "clean" {
			t.Errorf("%s round %d = retries %d %+v, want one standing parsed attempt", g.Lens, g.Round, g.Retries, a)
		}
		wantAttr, wantExec := AttributionTranscript, ""
		if g.Lens == lens.Security {
			wantAttr, wantExec = AttributionExecution, "lens-security-r"+strconv.Itoa(g.Round)
		}
		if a.Attribution != wantAttr || a.ExecutionID != wantExec {
			t.Errorf("%s round %d attribution = %s execution %q, want %s %q", g.Lens, g.Round, a.Attribution, a.ExecutionID, wantAttr, wantExec)
		}
	}

	// A contract dispatch nothing answered, and a quality lens committed to
	// and never sent: neither has a record or a response behind it.
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"run-unanswered","ticket":"loom/unanswered-1","runtime":"claude-code","agent":"claude-code","session_id":"sess-unanswered","started_at":"2026-09-10T17:00:00Z","ended_at":"2026-09-10T17:30:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-unanswered","run_id":"run-unanswered","execution_kind":"root","agent":"claude-code","session_id":"sess-unanswered","started_at":"2026-09-10T17:00:00Z","ended_at":"2026-09-10T17:30:00Z","outcome":"completed"}`,
	)
	writeSession(t, st, &summary.SessionSummary{
		SessionID: "sess-unanswered",
		Agent:     summary.AgentClaude,
		StartTime: at("17:00:00"),
		EndTime:   at("17:30:00"),
		Turns: []summary.Turn{{
			Idx: 0, UserMessage: workInvocation("loom/unanswered-1"), AssistantText: "dispatching (loom/unanswered-1 round 1): contract, quality",
			StartedAt: at("17:00:00"), EndedAt: at("17:05:00"), Model: claudeModel, InputTokens: 10, OutputTokens: 5,
		}},
		ToolCalls: []summary.ToolCall{
			{TurnIdx: 0, CallID: "toolu_c", Kind: summary.KindTask, ToolName: "Agent", KeyArg: "Contract lens round 1", StartedAt: at("17:01:00")},
		},
	})
	rep = build(t, st, "run-unanswered")
	if len(rep.Lenses) != 2 {
		t.Fatalf("lenses = %+v, want contract and quality in round 1", rep.Lenses)
	}
	for _, g := range rep.Lenses {
		if a := g.Attempts[0]; a.Attribution != AttributionUnknown || a.ExecutionID != "" {
			t.Errorf("%s round %d = %+v, want attribution unknown", g.Lens, g.Round, a)
		}
	}
	if got := rep.Lenses[0].Attempts[0].Status + " " + rep.Lenses[1].Attempts[0].Status; got != "dispatched missing" {
		t.Errorf("statuses = %s, want dispatched missing", got)
	}
}

// A routed verdict may exist only in the child session codex-lens recorded.
// Both rounds survive parser ingestion, join their recorded executions, and
// remain available to the detail loader as complete response bodies.
func TestRoutedLensResponsesLoadFromRecordedChildSessions(t *testing.T) {
	st, path := openStore(t)
	const (
		runID    = "run-routed-children"
		ticket   = "loom/attach-routed-lens-501a"
		parent   = "sess-routed-parent"
		child1   = "sess-routed-security-r1"
		child2   = "sess-routed-security-r2"
		router   = "~/.cursor/codex-lens.sh --runtime cursor --lens security --payload /tmp/c/payload.md > /tmp/c/security.md"
		summary1 = "Round one complete response."
		summary2 = "Round two complete response."
	)
	start := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"`+runID+`","ticket":"`+ticket+`","runtime":"cursor-cli","agent":"cursor-cli","session_id":"`+parent+`","started_at":"2026-09-15T12:00:00Z","ended_at":"2026-09-15T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"root-routed","run_id":"`+runID+`","execution_kind":"root","agent":"cursor-cli","session_id":"`+parent+`","started_at":"2026-09-15T12:00:00Z","ended_at":"2026-09-15T12:10:00Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"lens-routed-r1","run_id":"`+runID+`","parent_execution_id":"root-routed","execution_kind":"lens","lens":"security","round":1,"attempt":1,"agent":"codex-cli","session_id":"`+child1+`","started_at":"2026-09-15T12:01:02Z","ended_at":"2026-09-15T12:01:06Z","outcome":"completed"}`,
		`{"v":1,"kind":"execution","execution_id":"lens-routed-r2","run_id":"`+runID+`","parent_execution_id":"root-routed","execution_kind":"lens","lens":"security","round":2,"attempt":1,"agent":"codex-cli","session_id":"`+child2+`","started_at":"2026-09-15T12:05:02Z","ended_at":"2026-09-15T12:05:06Z","outcome":"completed"}`,
	)
	writeSession(t, st, &summary.SessionSummary{
		SessionID: parent,
		Agent:     summary.AgentCursor,
		StartTime: start,
		EndTime:   start.Add(10 * time.Minute),
		Turns: []summary.Turn{
			{Idx: 0, UserMessage: "$work " + ticket, AssistantText: "dispatching (" + ticket + " round 1): security", StartedAt: start, EndedAt: start.Add(2 * time.Minute)},
			{Idx: 1, UserMessage: "continue", AssistantText: "dispatching (" + ticket + " round 2): security", StartedAt: start.Add(5 * time.Minute), EndedAt: start.Add(7 * time.Minute)},
		},
		ToolCalls: []summary.ToolCall{
			{TurnIdx: 0, CallID: "call-r1", Kind: summary.KindBash, ToolName: "Shell", KeyArg: router, StartedAt: start.Add(time.Minute), DurationMs: 10_000},
			{TurnIdx: 1, CallID: "call-r2", Kind: summary.KindBash, ToolName: "Shell", KeyArg: router, StartedAt: start.Add(5 * time.Minute), DurationMs: 10_000},
		},
	})
	writeSession(t, st, codexLensSession(t, child1, lens.Security, summary1, start.Add(time.Minute)))
	writeSession(t, st, codexLensSession(t, child2, lens.Security, summary2, start.Add(5*time.Minute)))

	rep := build(t, st, runID)
	if len(rep.Lenses) != 2 {
		t.Fatalf("lenses = %+v, want two security rounds", rep.Lenses)
	}
	for i, group := range rep.Lenses {
		if group.Lens != lens.Security || group.Round != i+1 || len(group.Attempts) != 1 {
			t.Fatalf("lens group %d = %+v", i, group)
		}
		a := group.Attempts[0]
		if !a.Recorded || a.Status != workreport.AttemptParsed || a.Verdict != "satisfied" || a.ExecutionID != "lens-routed-r"+strconv.Itoa(i+1) {
			t.Errorf("round %d attempt = %+v", i+1, a)
		}
	}

	detail, err := LoadDetail(path, runID)
	if err != nil {
		t.Fatal(err)
	}
	for round, want := range map[int]string{1: summary1, 2: summary2} {
		raw, ok := detail.LensResponses[LensKey(lens.Security, round, 1)]
		if !ok || !strings.Contains(raw, want) || !strings.Contains(raw, `"verdict":"satisfied"`) {
			t.Errorf("round %d response = %q, %v", round, raw, ok)
		}
	}
}

func TestLoadRefusesAnUnknownRun(t *testing.T) {
	st, path := fixture(t)
	st.Close()
	_, err := Load(path, "nope")
	if err == nil || err.Error() != "run not found: nope" {
		t.Fatalf("err = %v, want run not found: nope", err)
	}
}

// A recorded Claude run meters each native subagent from its own session:
// its turns and tool calls, the subagents row's copy of the same usage added
// nowhere. The summarizer, dispatched after the run's reporting cutoff, is
// listed with its own usage and added to no scope, the reason named rather
// than a gap. A dispatch with no transcript falls back to its row, and one
// with no start cannot be placed against the cutoff, so it stays counted and
// that is the gap.
func TestRecordedRunMetersSubagentSessionsUpToReportingCutoff(t *testing.T) {
	st, _ := openStore(t)
	const (
		runID   = "run-native-subagents"
		ticket  = "loom/native-subagents-0001"
		session = "sess-native-subagents"
	)
	importLines(t, st,
		`{"v":1,"kind":"run","run_id":"`+runID+`","ticket":"`+ticket+`","runtime":"claude-code","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:00:00Z","ended_at":"2026-09-10T10:20:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T10:20:00Z"}`,
		`{"v":1,"kind":"execution","execution_id":"root-native","run_id":"`+runID+`","execution_kind":"root","agent":"claude-code","session_id":"`+session+`","started_at":"2026-09-10T10:00:00Z","ended_at":"2026-09-10T10:20:00Z","outcome":"completed"}`,
	)
	begin := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
	coderMs, summarizerMs := int64(8*60*1000), int64(60*1000)
	sum := oneTurn(summary.AgentClaude, session, claudeModel, begin, begin.Add(25*time.Minute), 100, 0, 10, summary.KindTask, 100)
	sum.Turns[0].UserMessage = workInvocation(ticket)
	sum.Subagents = []summary.Subagent{
		{ParentTurnIdx: 0, AgentType: "coder", ToolUseID: "toolu_coder", SessionID: "agent-coder", StartedAt: begin.Add(time.Minute), EndedAt: begin.Add(9 * time.Minute), DurationMs: &coderMs,
			Usage: &summary.SubagentUsage{Model: claudeModel, InputTokens: 1000, OutputTokens: 200, CacheReadTokens: 5000}},
		{ParentTurnIdx: 0, AgentType: "summarizer", ToolUseID: "toolu_summarizer", SessionID: "agent-summarizer", StartedAt: begin.Add(21 * time.Minute), EndedAt: begin.Add(22 * time.Minute), DurationMs: &summarizerMs,
			Usage: &summary.SubagentUsage{Model: claudeModel, InputTokens: 300, OutputTokens: 30}},
		{ParentTurnIdx: 0, AgentType: "quality-reviewer", ToolUseID: "toolu_quality"},
	}
	writeSession(t, st, sum)
	for _, c := range []struct {
		id                   string
		start, end           time.Time
		input, cache, output int64
	}{
		{"agent-coder", begin.Add(time.Minute), begin.Add(9 * time.Minute), 1000, 5000, 200},
		{"agent-summarizer", begin.Add(21 * time.Minute), begin.Add(22 * time.Minute), 300, 0, 30},
	} {
		child := oneTurn(summary.AgentClaude, c.id, claudeModel, c.start, c.end, c.input, c.cache, c.output, summary.KindEdit, 2000)
		child.ParentSessionID, child.SpawnDepth = session, 1
		writeSession(t, st, child)
	}

	rep := build(t, st, runID)
	if got := strings.Join(ids(rep.Executions), ","); got != "root-native,"+runID+":subagent:0,"+runID+":subagent:1,"+runID+":subagent:2" {
		t.Fatalf("executions = %s", got)
	}
	coder := execution(t, rep, runID+":subagent:0")
	if coder.Kind != runs.KindSubagent || coder.AgentType != "coder" || coder.DispatchID != "toolu_coder" || !coder.Counted || coder.Excluded != "" ||
		coder.Transcript == nil || coder.Transcript.SessionID != "agent-coder" || coder.Metrics.Transcripts != 1 || coder.Metrics.ToolCalls != 1 {
		t.Errorf("coder = %+v, want metered from its own session", coder)
	}
	if got := tokens(t, coder.Metrics, "claude-code"); got.Input != 1000 || got.Output != 200 || got.CacheRead != 5000 {
		t.Errorf("coder tokens = %+v", got)
	}
	summarizer := execution(t, rep, runID+":subagent:1")
	if summarizer.Counted || summarizer.Excluded != ExcludedAfterReportingCutoff || summarizer.DispatchID != "toolu_summarizer" || summarizer.Transcript == nil {
		t.Errorf("summarizer = %+v, want listed with its transcript, not counted, excluded after the cutoff", summarizer)
	}
	if got := tokens(t, summarizer.Metrics, "claude-code"); got.Input != 300 || got.Output != 30 || summarizer.Metrics.CostUSD == nil {
		t.Errorf("summarizer own metrics = %+v cost %v, want its usage priced", got, summarizer.Metrics.CostUSD)
	}
	// Each token once: the coder's session, never again from its row.
	if got := tokens(t, rep.Metrics.Descendants, "claude-code"); got.Input != 1000 || got.Output != 200 || got.CacheRead != 5000 {
		t.Errorf("descendant tokens = %+v, want the coder's alone, once", got)
	}
	if got := tokens(t, rep.Metrics.Total, "claude-code"); got.Input != 1100 || got.Output != 210 {
		t.Errorf("total tokens = %+v, want root and coder without the summarizer", got)
	}
	if rep.Metrics.Descendants.Executions != 2 || rep.Metrics.Total.Executions != 3 || rep.Metrics.Total.Transcripts != 2 {
		t.Errorf("executions descendants %d total %d transcripts %d, want 2/3/2: the summarizer is in no scope",
			rep.Metrics.Descendants.Executions, rep.Metrics.Total.Executions, rep.Metrics.Total.Transcripts)
	}
	gaps := strings.Join(rep.Telemetry.Gaps, "\n")
	if strings.Contains(gaps, runID+":subagent:0") || strings.Contains(gaps, runID+":subagent:1") {
		t.Errorf("gaps = %v, want nothing naming the coder or the excluded summarizer", rep.Telemetry.Gaps)
	}
	if !strings.Contains(gaps, "execution "+runID+":subagent:2 has no start time; reporting cutoff attribution unresolved") ||
		!strings.Contains(gaps, "execution "+runID+":subagent:2 has no transcript usage") {
		t.Errorf("gaps = %v, want the unplaced, unmeasured dispatch named", rep.Telemetry.Gaps)
	}
	if got := strings.Join(rep.Telemetry.ExecutionsWithoutTranscript, ","); got != runID+":subagent:2" {
		t.Errorf("without transcript = %s, want the unshipped dispatch alone", got)
	}
	quality := execution(t, rep, runID+":subagent:2")
	if !quality.Counted || quality.Excluded != "" || quality.AgentType != "quality-reviewer" {
		t.Errorf("quality = %+v, want counted: its placement is unknown, not excluded", quality)
	}
}
