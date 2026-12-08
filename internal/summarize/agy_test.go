package summarize

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/runreport"
)

const agyConversation = "13d0d4b4-bea8-4ac8-b6e3-b8617d9a879e"

// A received tree holding the retained agy fixture, as the receiver lands
// it, plus an execution registry naming that conversation as a run's root:
// the strict sweep folds both, and the run meters the agy session's usage.
func TestStrictSweepFoldsAgySession(t *testing.T) {
	received := t.TempDir()
	project := filepath.Join(received, "antigravity-cli", "-Users-steve-code-working")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "parse", "agyparse", "testdata", "transcript_full.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, agyConversation+".jsonl"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	meta := `{"cwd":"/Users/steve/code/working","root_slug":"-Users-steve-code-working"}`
	if err := os.WriteFile(filepath.Join(project, agyConversation+".meta.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(received, "loom-executions", "studio")
	if err := os.MkdirAll(registry, 0o755); err != nil {
		t.Fatal(err)
	}
	records := `{"v":1,"kind":"run","run_id":"agy-run","ticket":"loom/agy-0001","runtime":"antigravity-cli","agent":"antigravity-cli","session_id":"` + agyConversation + `","started_at":"2026-12-05T23:35:12Z","ended_at":"2026-12-05T23:35:18Z","outcome":"completed"}` + "\n" +
		`{"v":1,"kind":"execution","execution_id":"agy-root","run_id":"agy-run","execution_kind":"root","agent":"antigravity-cli","session_id":"` + agyConversation + `","started_at":"2026-12-05T23:35:12Z","ended_at":"2026-12-05T23:35:18Z","outcome":"completed"}` + "\n"
	if err := os.WriteFile(filepath.Join(registry, "executions.jsonl"), []byte(records), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "summaries.db")
	if err := Run(Options{ReceivedDir: received, DBPath: dbPath, Force: true, Strict: true}); err != nil {
		t.Fatalf("strict sweep: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var model, cwdRaw string
	var turns, tools int
	var in, out, cache sql.NullInt64
	err = db.QueryRow(`SELECT model, cwd_raw, turn_count, tool_call_count, input_tokens, output_tokens, cache_read_tokens
		FROM sessions WHERE agent = 'antigravity-cli' AND session_id = ?`, agyConversation).
		Scan(&model, &cwdRaw, &turns, &tools, &in, &out, &cache)
	if err != nil {
		t.Fatalf("agy session row: %v", err)
	}
	if model != "gemini-4-neon-low" || cwdRaw != "/Users/steve/code/working" || turns != 1 || tools != 1 {
		t.Errorf("row = model %q cwd_raw %q turns %d tools %d", model, cwdRaw, turns, tools)
	}
	if in.Int64 != 14288 || out.Int64 != 141 || cache.Int64 != 10022 || !in.Valid {
		t.Errorf("usage = in %v out %v cache %v", in, out, cache)
	}
	var diagnostics int
	if err := db.QueryRow(`SELECT COUNT(*) FROM execution_diagnostics`).Scan(&diagnostics); err != nil {
		t.Fatal(err)
	}
	if diagnostics != 0 {
		t.Errorf("execution diagnostics = %d, want 0", diagnostics)
	}

	report, err := runreport.Load(dbPath, "agy-run")
	if err != nil {
		t.Fatalf("run report: %v", err)
	}
	tok := report.Metrics.Total.TokensByRuntime["antigravity-cli"]
	if tok == nil || tok.Input != 14288 || tok.Output != 141 || tok.CacheRead != 10022 {
		t.Errorf("run tokens = %+v, want the agy session's usage", tok)
	}
}
