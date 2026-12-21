package shipper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/config"
	"loom/transport/cursor"
	"loom/transport/internal/source"
	"loom/transport/internal/staging"
	"loom/transport/internal/wire"
)

const (
	idleProject = "-Users-steve-code-loom"
	idleClaude  = "66666666-6666-4666-8666-666666666666"
	idleAgent   = "agent-0c9d8e7f6a5b4c3d2"
	idleCodex   = "01a0a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b"
	busyClaude  = "77777777-7777-4777-8777-777777777777"
)

// landing is a receiver that keeps what it accepted per session, refusing any
// offset but the next one, so a record sent twice or skipped shows up.
type landing struct {
	down     bool
	sessions map[string]string
}

func (l *landing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if l.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == "/healthz" {
		return
	}
	var req wire.IngestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	next := int64(len(l.sessions[req.SessionID]))
	if req.FromOffset != next {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(wire.IngestError{Error: "out of order", ExpectedFrom: &next})
		return
	}
	l.sessions[req.SessionID] += strings.Join(req.Lines, "\n") + "\n"
	json.NewEncoder(w).Encode(wire.IngestResponse{AcceptedToOffset: req.ToOffset})
}

func writeFile(t testing.TB, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t testing.TB, path, body string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
}

func claudeLine(session, text string) string {
	return fmt.Sprintf(`{"type":"user","cwd":"/nonexistent/loom","sessionId":%q,"text":%q}`+"\n", session, text)
}

// idleFixture is an unchanged top-level session, subagent and codex rollout
// beside one session a test appends to.
type idleFixture struct {
	recv *landing
	logs *bytes.Buffer
	// busy is the source transcript of the session that changes.
	busy, agent, sidecar string
	// unchanged is every file a tick could read for the sessions that don't.
	unchanged []string
}

func newIdleFixture(t *testing.T) *idleFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", t.TempDir())
	fx := &idleFixture{recv: &landing{sessions: map[string]string{}}, logs: &bytes.Buffer{}}
	srv := httptest.NewServer(fx.recv)
	t.Cleanup(srv.Close)
	log.SetOutput(fx.logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	writeFile(t, config.Path(), fmt.Sprintf(`{"server_url":%q,"notify_on_failure":false}`, srv.URL))

	projects := filepath.Join(home, ".claude", "projects", idleProject)
	fx.busy = filepath.Join(projects, busyClaude+".jsonl")
	fx.agent = filepath.Join(projects, idleClaude, "subagents", idleAgent+".jsonl")
	fx.sidecar = strings.TrimSuffix(fx.agent, ".jsonl") + ".meta.json"
	top := filepath.Join(projects, idleClaude+".jsonl")
	rollout := filepath.Join(home, ".codex", "sessions", "2026", "12", "20", "rollout-2026-12-20T10-00-00-"+idleCodex+".jsonl")
	writeFile(t, fx.busy, claudeLine(busyClaude, "one"))
	writeFile(t, top, claudeLine(idleClaude, "one"))
	writeFile(t, fx.agent, claudeLine(idleClaude, "sub"))
	writeFile(t, fx.sidecar, `{"agentType":"reviewer","toolUseId":"toolu_A"}`)
	writeFile(t, rollout, `{"timestamp":"2026-12-20T10:00:00Z","type":"session_meta","payload":{"id":"`+idleCodex+`","cwd":"/nonexistent/loom"}}`+"\n"+
		`{"timestamp":"2026-12-20T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user"}}`+"\n")

	codexProject := "-nonexistent-loom"
	staged := staging.Path(source.ClaudeAgent, idleProject, "", idleClaude)
	stagedAgent := staging.Path(source.ClaudeAgent, idleProject, idleClaude, idleAgent)
	stagedCodex := staging.Path(source.CodexAgent, codexProject, "", idleCodex)
	fx.unchanged = []string{
		top, fx.agent, fx.sidecar, rollout,
		staged, strings.TrimSuffix(staged, ".jsonl") + ".meta.json",
		stagedAgent, strings.TrimSuffix(stagedAgent, ".jsonl") + ".meta.json",
		strings.TrimSuffix(stagedAgent, ".jsonl") + ".subagent.json",
		stagedCodex, strings.TrimSuffix(stagedCodex, ".jsonl") + ".meta.json",
	}
	for _, kind := range []cursor.Kind{cursor.KindSource, cursor.KindShip} {
		dir := filepath.Join(config.TransportDir(), "cursors", string(kind))
		fx.unchanged = append(fx.unchanged,
			filepath.Join(dir, source.ClaudeAgent, idleClaude+".cursor"),
			filepath.Join(dir, source.ClaudeAgent, idleClaude+"."+idleAgent+".cursor"),
			filepath.Join(dir, source.CodexAgent, idleCodex+".cursor"))
	}
	return fx
}

// tick runs one pass and requires its summary line to carry want and nothing
// but the health check to have failed.
func (fx *idleFixture) tick(t *testing.T, want string) {
	t.Helper()
	fx.logs.Reset()
	Once()
	logs := fx.logs.String()
	failed := strings.Contains(strings.ReplaceAll(logs, "fail stage=healthcheck", ""), "fail stage=")
	if failed || !strings.Contains(logs, want) {
		t.Fatalf("tick log, want %q and no failure:\n%s", want, logs)
	}
}

// seal makes the unchanged sessions' files unreadable without moving the size
// or mtime of any, so a tick that opens one reports it.
func (fx *idleFixture) seal(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0 file")
	}
	for _, path := range fx.unchanged {
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// A session nothing changed about costs a tick no read, in the source tree or
// in staging, while one that did change still ships in that same tick.
func TestIdleTickReadsNoUnchangedSession(t *testing.T) {
	fx := newIdleFixture(t)
	fx.tick(t, "done captured=4 capture-failed=0 shipped=4 skipped=0 failed=0 pending=0")
	fx.seal(t)

	fx.tick(t, "done captured=0 capture-failed=0 shipped=0 skipped=4 failed=0 pending=0")
	appendFile(t, fx.busy, claudeLine(busyClaude, "two"))
	fx.tick(t, "done captured=1 capture-failed=0 shipped=1 skipped=3 failed=0 pending=0")
	if got, want := fx.recv.sessions[busyClaude], claudeLine(busyClaude, "one")+claudeLine(busyClaude, "two"); got != want {
		t.Errorf("landed %q, want %q", got, want)
	}
}
