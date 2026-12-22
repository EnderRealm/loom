// Package agyparse folds an Antigravity CLI (agy) transcript into the
// agent-agnostic summary shape. The input is
// brain/<conversation_id>/.system_generated/logs/transcript_full.jsonl as
// agy 1.5.25 writes it: one JSON object per step. See
// docs/antigravity-session-records.md for the mapping and what agy does not
// report.
package agyparse

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"loom/internal/parse/drift"
	"loom/internal/parse/summary"
)

// Step types agy writes.
const (
	stepUserInput       = "USER_INPUT"
	stepPlannerResponse = "PLANNER_RESPONSE"
	stepGeneric         = "GENERIC"
)

const (
	keyArgLimit = 200
	resultLimit = 800
)

type step struct {
	StepIndex       int        `json:"step_index"`
	Type            string     `json:"type"`
	Status          string     `json:"status"`
	CreatedAt       string     `json:"created_at"`
	Content         string     `json:"content"`
	Error           string     `json:"error"`
	Model           string     `json:"model"`
	InputTokens     *int64     `json:"input_tokens"`
	CacheReadTokens *int64     `json:"cache_read_tokens"`
	OutputTokens    *int64     `json:"output_tokens"`
	Thinking        string     `json:"thinking"`
	ToolCalls       []toolCall `json:"tool_calls"`
}

type toolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type state struct {
	s *summary.SessionSummary
	// pending holds the indexes into s.ToolCalls still waiting for the
	// GENERIC step that carries their result, in call order.
	pending []int
	unknown map[string]*summary.UnknownRecord
}

// Parse consumes an agy transcript_full.jsonl stream. The transcript carries
// no session id or working directory: the summarizer takes the id from the
// file name and the cwd from the shipper's identity sidecar. Malformed lines
// and unrecognized step types land in Unknown rather than failing the parse.
func Parse(r io.Reader) (*summary.SessionSummary, error) {
	st := &state{
		s:       &summary.SessionSummary{Agent: summary.AgentAntigravity},
		unknown: map[string]*summary.UnknownRecord{},
	}
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := strings.TrimSpace(string(line)); trimmed != "" {
			st.feed([]byte(trimmed))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	st.finish()
	return st.s, nil
}

func (st *state) feed(line []byte) {
	var sp step
	if err := json.Unmarshal(line, &sp); err != nil {
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &probe) != nil {
			st.bumpUnknown(drift.MalformedLineMarker, "", time.Time{})
			return
		}
		st.bumpUnknown(probe.Type, drift.UnmodeledSubtype(err), time.Time{})
		return
	}
	ts := parseTime(sp.CreatedAt)
	if !ts.IsZero() {
		if st.s.StartTime.IsZero() || ts.Before(st.s.StartTime) {
			st.s.StartTime = ts
		}
		if ts.After(st.s.EndTime) {
			st.s.EndTime = ts
		}
	}
	switch sp.Type {
	case stepUserInput:
		st.s.Turns = append(st.s.Turns, summary.Turn{
			Idx:         len(st.s.Turns),
			UserMessage: userRequest(sp.Content),
			StartedAt:   ts,
			EndedAt:     ts,
		})
	case stepPlannerResponse:
		st.planner(sp, ts)
	case stepGeneric:
		st.generic(sp, ts)
	default:
		st.bumpUnknown(sp.Type, "", ts)
	}
}

// turn returns the turn a model step belongs to, opening one with no user
// message when the transcript has none yet.
func (st *state) turn(ts time.Time) *summary.Turn {
	if len(st.s.Turns) == 0 {
		st.bumpUnknown(stepPlannerResponse, "before_user_input", ts)
		st.s.Turns = append(st.s.Turns, summary.Turn{StartedAt: ts})
	}
	t := &st.s.Turns[len(st.s.Turns)-1]
	if ts.After(t.EndedAt) {
		t.EndedAt = ts
	}
	return t
}

func (st *state) planner(sp step, ts time.Time) {
	t := st.turn(ts)
	if sp.Model != "" {
		if st.s.Model == "" {
			st.s.Model = sp.Model
		}
		if t.Model == "" {
			t.Model = sp.Model
		} else if t.Model != sp.Model {
			t.Mixed = true
		}
	}
	if sp.InputTokens == nil || sp.OutputTokens == nil || sp.CacheReadTokens == nil {
		st.bumpUnknown(stepPlannerResponse, "usage_unavailable", ts)
		// Session-wide: a sum that leaves a call out is not a measured total.
		st.s.UsageUnavailable = true
	}
	in, out, cache := deref(sp.InputTokens), deref(sp.OutputTokens), deref(sp.CacheReadTokens)
	t.InputTokens += in
	t.OutputTokens += out
	t.CacheReadTokens += cache
	st.s.InputTokens += in
	st.s.OutputTokens += out
	st.s.CacheReadTokens += cache
	if sp.Content != "" {
		if t.AssistantText != "" {
			t.AssistantText += "\n"
		}
		t.AssistantText += sp.Content
	}
	if sp.Thinking != "" {
		t.ReasoningPresent = true
		t.ReasoningChars += len([]rune(sp.Thinking))
	}
	for i, c := range sp.ToolCalls {
		key, path := keyArg(c.Args)
		call := summary.ToolCall{
			TurnIdx:             t.Idx,
			CallID:              fmt.Sprintf("%d.%d", sp.StepIndex, i),
			Kind:                classify(c.Name),
			ToolName:            c.Name,
			KeyArg:              key,
			StartedAt:           ts,
			DurationUnavailable: true,
		}
		switch call.Kind {
		case summary.KindRead, summary.KindEdit, summary.KindWrite:
			st.touchFile(path, string(call.Kind))
		}
		st.pending = append(st.pending, len(st.s.ToolCalls))
		st.s.ToolCalls = append(st.s.ToolCalls, call)
	}
}

// generic pairs a GENERIC step with the oldest tool call still waiting for
// its result. agy writes one GENERIC step per call, after the
// PLANNER_RESPONSE that made it.
func (st *state) generic(sp step, ts time.Time) {
	t := st.turn(ts)
	if len(st.pending) == 0 {
		st.bumpUnknown(stepGeneric, "no_pending_tool_call", ts)
		return
	}
	call := &st.s.ToolCalls[st.pending[0]]
	st.pending = st.pending[1:]
	call.Output = sp.Content
	call.ResultSummary = truncate(sp.Content, resultLimit)
	if sp.Status == "ERROR" || sp.Error != "" {
		call.IsError = true
		msg := sp.Error
		if msg == "" {
			msg = sp.Content
		}
		st.s.Errors = append(st.s.Errors, summary.ErrorEvent{
			TurnIdx: t.Idx,
			Source:  "tool_error",
			Message: truncate(msg, resultLimit),
			Time:    ts,
		})
	}
}

// userRequest returns the prompt agy wrapped in <USER_REQUEST>, without the
// metadata and settings blocks it appends; the whole content when the
// wrapper is absent.
func userRequest(content string) string {
	const open, close = "<USER_REQUEST>", "</USER_REQUEST>"
	i := strings.Index(content, open)
	if i < 0 {
		return content
	}
	rest := content[i+len(open):]
	if j := strings.Index(rest, close); j >= 0 {
		rest = rest[:j]
	}
	return strings.TrimSpace(rest)
}

// classify maps the agy tool names observed in agy 1.5.25's tool list (the
// print stream's init.tools, plus read_file and write_file, which steps
// report under names that list lacks) onto loom's kinds.
func classify(name string) summary.ToolKind {
	switch name {
	case "run_command":
		return summary.KindBash
	case "read_file", "view_file", "list_dir":
		return summary.KindRead
	case "write_file", "write_to_file":
		return summary.KindWrite
	case "replace_file_content", "multi_replace_file_content":
		return summary.KindEdit
	case "grep_search":
		return summary.KindGrep
	case "find_by_name":
		return summary.KindGlob
	case "read_url_content":
		return summary.KindWebFetch
	case "search_web":
		return summary.KindWebSearch
	case "call_mcp_tool":
		return summary.KindMCP
	default:
		return summary.KindOther
	}
}

// keyArg picks the representative argument of a call, and reports the path
// when it came from the Path argument. Only CommandLine and Path are
// observed argument names; anything else is the raw arguments, cut.
func keyArg(raw json.RawMessage) (key, path string) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) == nil {
		for _, k := range []string{"CommandLine", "Path"} {
			var s string
			if v, ok := m[k]; ok && json.Unmarshal(v, &s) == nil {
				if k == "Path" {
					path = s
				}
				return truncate(s, keyArgLimit), path
			}
		}
	}
	if len(raw) == 0 || string(raw) == "null" {
		return "", ""
	}
	return truncate(string(raw), keyArgLimit), ""
}

func (st *state) touchFile(path, op string) {
	if path == "" {
		return
	}
	for i := range st.s.FilesTouched {
		if st.s.FilesTouched[i].Path == path && st.s.FilesTouched[i].Op == op {
			st.s.FilesTouched[i].Count++
			return
		}
	}
	st.s.FilesTouched = append(st.s.FilesTouched, summary.FileTouch{Path: path, Op: op, Count: 1})
}

func (st *state) bumpUnknown(typ, sub string, ts time.Time) {
	key := typ + "::" + sub
	u := st.unknown[key]
	if u == nil {
		u = &summary.UnknownRecord{Agent: summary.AgentAntigravity, Type: typ, Subtype: sub}
		if !ts.IsZero() {
			u.FirstSeen = ts.UTC()
		}
		st.unknown[key] = u
	}
	u.Count++
}

// finish records calls whose result never arrived and materializes Unknown in
// stable order so two parses of one file are equal.
func (st *state) finish() {
	for range st.pending {
		st.bumpUnknown(stepGeneric, "result_unavailable", st.s.EndTime)
	}
	keys := make([]string, 0, len(st.unknown))
	for k := range st.unknown {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		st.s.Unknown = append(st.s.Unknown, *st.unknown[k])
	}
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
