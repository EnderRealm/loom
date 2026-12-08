package source

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	agyIndexed   = "13d0d4b4-bea8-4ac8-b6e3-b8617d9a879e"
	agyUnindexed = "0a1530b9-d0a2-49e1-aca6-3ccb41d9d707"
)

// plantAgy lays out a sessions dir holding a transcript for both
// conversations, and an index beside it giving agyIndexed a workspace.
func plantAgy(t *testing.T, brain string) {
	t.Helper()
	for _, id := range []string{agyIndexed, agyUnindexed} {
		logs := filepath.Join(brain, id, ".system_generated", "logs")
		if err := os.MkdirAll(logs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(logs, "transcript_full.jsonl"), []byte(`{"step_index":0,"type":"USER_INPUT"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(filepath.Dir(brain), antigravityIndex)}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, workspace_uris text NOT NULL)",
		`INSERT INTO conversation_summaries VALUES ('` + agyIndexed + `', '["file:///Users/steve/code/working"]')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func writeHarnesses(t *testing.T, home, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, ".warp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".warp", "harnesses.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func resetAgySkip(t *testing.T) {
	t.Helper()
	antigravitySkipLogged.reason = ""
	t.Cleanup(func() { antigravitySkipLogged.reason = "" })
}

// With no antigravity-cli entry, nothing is listed, the reason is logged
// once, and a session at agy's own default location is not read.
func TestAntigravitySkipsWithoutHarnessEntry(t *testing.T) {
	cases := []struct {
		name      string
		harnesses string // "" leaves harnesses.json absent
		reason    string
	}{
		{"no harnesses.json", "", "harnesses.json does not exist"},
		{"no entry", `{"v":1,"harnesses":{"claude-code":{"sessions":{"dir":"~/.claude/projects","format":"claude-jsonl"}}}}`,
			"no antigravity-cli entry in "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			resetAgySkip(t)
			buf := captureListLog(t)
			plantAgy(t, filepath.Join(home, ".gemini", "antigravity-cli", "brain"))
			if c.harnesses != "" {
				writeHarnesses(t, home, c.harnesses)
			}

			for range 2 {
				sessions, err := antigravityAdapter{}.List()
				if err != nil {
					t.Fatalf("List: %v", err)
				}
				if len(sessions) != 0 {
					t.Fatalf("listed %+v, want nothing without a harness entry", sessions)
				}
			}
			got := buf.String()
			if !strings.Contains(got, "skip stage=list agent=antigravity-cli") || !strings.Contains(got, c.reason) {
				t.Errorf("log = %q, want a skip naming %q", got, c.reason)
			}
			if n := strings.Count(got, "skip stage=list"); n != 1 {
				t.Errorf("logged %d skips over two ticks, want 1", n)
			}
		})
	}
}

// The entry's sessions dir is read, and the cwd comes from the index beside
// it; a conversation the index has no row for yet waits.
func TestAntigravityListsFromHarnessEntry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	resetAgySkip(t)
	plantAgy(t, filepath.Join(home, "agy", "brain"))
	writeHarnesses(t, home, `{"v":1,"harnesses":{"antigravity-cli":{"sessions":{"dir":"~/agy/brain","format":"antigravity-brain-jsonl"}}}}`)

	sessions, err := antigravityAdapter{}.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("listed %d sessions, want 1: %+v", len(sessions), sessions)
	}
	s := sessions[0]
	want := Session{
		Project:   "-Users-steve-code-working",
		SessionID: agyIndexed,
		Path:      filepath.Join(home, "agy", "brain", agyIndexed, ".system_generated", "logs", "transcript_full.jsonl"),
		Cwd:       "/Users/steve/code/working",
	}
	if s.Project != want.Project || s.SessionID != want.SessionID || s.Path != want.Path || s.Cwd != want.Cwd || s.Subagent != nil {
		t.Errorf("session = %+v, want %+v", s, want)
	}
}

func TestAdaptersIncludeAntigravity(t *testing.T) {
	for _, ad := range Adapters() {
		if ad.Agent() == AntigravityAgent {
			return
		}
	}
	t.Fatalf("Adapters() lacks %q", AntigravityAgent)
}
