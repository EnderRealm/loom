package shipper

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/config"
	"loom/internal/passcost"
	"loom/transport/cursor"
	"loom/transport/internal/source"
	"loom/transport/internal/staging"
	"loom/transport/internal/wire"
)

// The benchmark history is the size and mix of a long-lived server's staging:
// 15,000 transcripts, with the head each agent writes before the cwd the
// listing looks for.
const (
	benchTop       = 4400
	benchAgents    = 6600
	benchParents   = 900
	benchRollouts  = 4000
	benchHeadBytes = 22 << 10
	benchProject   = "-nonexistent-loom"
)

type benchTranscript struct {
	agent, parent, id, path, body string
}

func (s benchTranscript) key() string {
	if s.parent == "" {
		return s.id
	}
	return s.parent + "." + s.id
}

func benchID(n int) string { return fmt.Sprintf("%08d-0000-4000-8000-000000000000", n) }

func benchHistory(home string) []benchTranscript {
	pad := strings.Repeat("x", benchHeadBytes)
	projects := filepath.Join(home, ".claude", "projects", benchProject)
	var out []benchTranscript
	for i := range benchTop {
		id := benchID(i)
		out = append(out, benchTranscript{agent: source.ClaudeAgent, id: id, path: filepath.Join(projects, id+".jsonl"),
			body: fmt.Sprintf(`{"type":"attachment","sessionId":%q,"pad":%q}`+"\n", id, pad) + claudeLine(id, "one")})
	}
	for i := range benchAgents {
		parent, id := benchID(i%benchParents), fmt.Sprintf("agent-%017d", i)
		out = append(out, benchTranscript{agent: source.ClaudeAgent, parent: parent, id: id,
			path: filepath.Join(projects, parent, "subagents", id+".jsonl"), body: claudeLine(parent, "sub")})
	}
	for i := range benchRollouts {
		id := benchID(i)
		out = append(out, benchTranscript{agent: source.CodexAgent, id: id,
			path: filepath.Join(home, ".codex", "sessions", "2026", "12", fmt.Sprintf("%02d", i%28+1), "rollout-2026-12-01T10-00-00-"+id+".jsonl"),
			body: fmt.Sprintf(`{"timestamp":"2026-12-01T10:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":"/nonexistent/loom","base_instructions":%q}}`+"\n"+
				`{"timestamp":"2026-12-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user"}}`+"\n", id, pad)})
	}
	return out
}

func benchHomes(b *testing.B) (home string) {
	b.Helper()
	home = b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("LOOM_HOME", b.TempDir())
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(os.Stderr) })
	return home
}

// benchPasses reports an idle pass, and one in which one session has grown.
func benchPasses(b *testing.B, changing string, pass func()) {
	pass()
	b.Run("idle", func(b *testing.B) { passcost.Report(b, func() {}, pass) })
	b.Run("one-changing", func(b *testing.B) {
		passcost.Report(b, func() { appendFile(b, changing, claudeLine("x", "more")) }, pass)
	})
}

// BenchmarkCapture is the capture stage alone: listing the source trees and
// staging what is new, over a history already captured.
func BenchmarkCapture(b *testing.B) {
	history := benchHistory(benchHomes(b))
	for _, s := range history {
		writeFile(b, s.path, s.body)
		if err := cursor.Write(cursor.KindSource, s.agent, s.key(), int64(len(s.body))); err != nil {
			b.Fatal(err)
		}
		if s.parent != "" {
			writeFile(b, strings.TrimSuffix(s.path, ".jsonl")+".meta.json", `{"agentType":"reviewer","toolUseId":"toolu_A"}`)
		}
	}
	benchPasses(b, history[0].path, func() {
		var counts tickCounts
		captureAdapters(&counts, source.Adapters())
		if counts.captureFailed > 0 {
			b.Fatalf("counts = %+v", counts)
		}
	})
}

// BenchmarkShip is the rest of a tick, shipping and the pending count, over a
// staging tree already shipped. The source trees are empty, so capture is.
func BenchmarkShip(b *testing.B) {
	benchHomes(b)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req wire.IngestRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(wire.IngestResponse{AcceptedToOffset: req.ToOffset})
	}))
	defer srv.Close()
	writeFile(b, config.Path(), fmt.Sprintf(`{"server_url":%q,"notify_on_failure":false}`, srv.URL))
	history := benchHistory("")
	for _, s := range history {
		path := staging.Path(s.agent, benchProject, s.parent, s.id)
		writeFile(b, path, s.body)
		writeFile(b, strings.TrimSuffix(path, ".jsonl")+".meta.json", `{"cwd":"/nonexistent/loom","root_slug":"`+benchProject+`"}`)
		if s.parent != "" {
			writeFile(b, strings.TrimSuffix(path, ".jsonl")+".subagent.json", `{"parent_session_id":"`+s.parent+`","agent_type":"reviewer"}`)
		}
		if err := cursor.Write(cursor.KindShip, s.agent, s.key(), int64(len(s.body))); err != nil {
			b.Fatal(err)
		}
	}
	benchPasses(b, staging.Path(history[0].agent, benchProject, "", history[0].id), Once)
}
