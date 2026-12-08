package agyparse

import (
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/parse/summary"
)

// The retained fixture is warp's tests/fixtures/antigravity/transcript_full.jsonl,
// one real agy 1.5.25 run: a prompt, a read_file call, its result and the
// reply. See testdata/README.md.
func TestParseFixture(t *testing.T) {
	f, err := os.Open("testdata/transcript_full.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s, err := Parse(f)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if s.Agent != summary.AgentAntigravity {
		t.Errorf("Agent = %q, want %q", s.Agent, summary.AgentAntigravity)
	}
	if s.Model != "gemini-4-neon-low" {
		t.Errorf("Model = %q, want gemini-4-neon-low", s.Model)
	}
	if s.UsageUnavailable {
		t.Error("UsageUnavailable = true, want false")
	}
	if s.InputTokens != 12079+2209 || s.CacheReadTokens != 10022 || s.OutputTokens != 115+26 {
		t.Errorf("usage = in %d cache %d out %d, want in %d cache 10022 out 141",
			s.InputTokens, s.CacheReadTokens, s.OutputTokens, 12079+2209)
	}
	wantStart := time.Date(2026, 12, 5, 23, 35, 13, 0, time.UTC)
	wantEnd := time.Date(2026, 12, 5, 23, 35, 17, 0, time.UTC)
	if !s.StartTime.Equal(wantStart) || !s.EndTime.Equal(wantEnd) {
		t.Errorf("span = %s..%s, want %s..%s", s.StartTime, s.EndTime, wantStart, wantEnd)
	}
	if len(s.Unknown) != 0 {
		t.Errorf("Unknown = %+v, want none", s.Unknown)
	}

	if len(s.Turns) != 1 {
		t.Fatalf("got %d turns, want 1", len(s.Turns))
	}
	turn := s.Turns[0]
	wantPrompt := "Read the file hello.txt in the current directory with your file viewing tool, then reply with only the word that follows 'fixture-word:'."
	if turn.UserMessage != wantPrompt {
		t.Errorf("UserMessage = %q, want %q", turn.UserMessage, wantPrompt)
	}
	if turn.AssistantText != "heron" {
		t.Errorf("AssistantText = %q, want heron", turn.AssistantText)
	}
	if turn.Model != "gemini-4-neon-low" || turn.Mixed {
		t.Errorf("turn model = %q mixed=%t, want gemini-4-neon-low unmixed", turn.Model, turn.Mixed)
	}
	if turn.InputTokens != 14288 || turn.CacheReadTokens != 10022 || turn.OutputTokens != 141 {
		t.Errorf("turn usage = in %d cache %d out %d", turn.InputTokens, turn.CacheReadTokens, turn.OutputTokens)
	}
	if !turn.StartedAt.Equal(wantStart) || !turn.EndedAt.Equal(wantEnd) {
		t.Errorf("turn span = %s..%s", turn.StartedAt, turn.EndedAt)
	}

	if len(s.ToolCalls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(s.ToolCalls))
	}
	call := s.ToolCalls[0]
	if call.ToolName != "read_file" || call.Kind != summary.KindRead {
		t.Errorf("call = %s/%s, want read_file/read", call.ToolName, call.Kind)
	}
	if call.KeyArg != "__WORKSPACE__/hello.txt" {
		t.Errorf("KeyArg = %q", call.KeyArg)
	}
	if call.IsError {
		t.Error("IsError = true, want false")
	}
	if !strings.HasSuffix(call.Output, "1: fixture-word: heron") || call.ResultSummary != call.Output {
		t.Errorf("Output = %q ResultSummary = %q", call.Output, call.ResultSummary)
	}
	if len(s.FilesTouched) != 1 || s.FilesTouched[0] != (summary.FileTouch{Path: "__WORKSPACE__/hello.txt", Op: "read", Count: 1}) {
		t.Errorf("FilesTouched = %+v", s.FilesTouched)
	}
}

// A denied call: the GENERIC step ends ERROR with an error field, as the
// hooks run recorded in warp's docs/harness-antigravity.md shows.
func TestParseToolError(t *testing.T) {
	in := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-05T23:37:23Z","content":"<USER_REQUEST>\nrun it\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-05T23:37:29Z","model":"gemini-4-neon-low","input_tokens":2360,"cache_read_tokens":10263,"output_tokens":78,"tool_calls":[{"name":"run_command","args":{"CommandLine":"echo probe-ran","WaitMsBeforeAsync":5000}}]}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"ERROR","error":"tool call denied by pre-tool hook: probe hook denied this call","created_at":"2026-12-05T23:37:33Z","content":"Encountered error in step execution"}`,
		`{"step_index":3,"source":"MODEL","type":"SOMETHING_NEW","status":"DONE","created_at":"2026-12-05T23:37:34Z"}`,
	}, "\n") + "\n"
	s, err := Parse(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.ToolCalls) != 1 {
		t.Fatalf("got %d tool calls", len(s.ToolCalls))
	}
	call := s.ToolCalls[0]
	if call.Kind != summary.KindBash || call.KeyArg != "echo probe-ran" || !call.IsError {
		t.Errorf("call = %+v", call)
	}
	if len(s.Errors) != 1 || s.Errors[0].Message != "tool call denied by pre-tool hook: probe hook denied this call" {
		t.Errorf("Errors = %+v", s.Errors)
	}
	if len(s.Unknown) != 1 || s.Unknown[0].Type != "SOMETHING_NEW" {
		t.Errorf("Unknown = %+v", s.Unknown)
	}
}
