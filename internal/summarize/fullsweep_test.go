package summarize

import (
	"context"
	"path/filepath"
	"testing"

	"loom/internal/summaries"
)

// A row changed behind the summarizer's memory is refolded once that memory
// is dropped, which a watch does every fullSweepInterval.
func TestForgottenCurrencyIsCheckedAgain(t *testing.T) {
	received := t.TempDir()
	path := filepath.Join(received, "claude-code", "-Users-steve-code-loom", "sess-plain.jsonl")
	writeTreeFile(t, path, plainSession)
	dbPath := filepath.Join(t.TempDir(), "summaries.db")
	if err := Run(Options{ReceivedDir: received, DBPath: dbPath}); err != nil {
		t.Fatal(err)
	}
	st, err := summaries.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if r := sweep(ctx, st, received, false, false); r.skipped != 1 || r.parsed != 0 {
		t.Fatalf("restart sweep = %+v", r)
	}
	if _, err := st.DB().Exec(`UPDATE sessions SET source_size = -1`); err != nil {
		t.Fatal(err)
	}
	if r := sweep(ctx, st, received, false, false); r.skipped != 1 || r.parsed != 0 {
		t.Fatalf("sweep on memory = %+v", r)
	}
	st.ForgetCurrent()
	if r := sweep(ctx, st, received, false, false); r.parsed != 1 {
		t.Fatalf("sweep after forgetting = %+v, want the stale row refolded", r)
	}
	if _, size := rowSource(t, st, "sess-plain"); size != int64(len(plainSession)) {
		t.Errorf("row size %d after the refold", size)
	}
}
