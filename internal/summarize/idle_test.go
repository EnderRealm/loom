package summarize

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/summaries"
)

// After a restart every session is current by its row, not by a fold this
// process made. The first sweep establishes that; the ones after it must
// neither open an unchanged session's files nor look its row up again, while
// a session that did change folds in the very next sweep.
func TestIdleSweepReadsNoUnchangedSession(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0 file")
	}
	received := t.TempDir()
	claude := filepath.Join(received, "claude-code", "-Users-steve-code-loom")
	busy := filepath.Join(claude, "sess-plain.jsonl")
	unchanged := []string{
		filepath.Join(claude, "sess-parent.jsonl"),
		filepath.Join(claude, "sess-parent.meta.json"),
		filepath.Join(claude, "sess-parent", "subagents", "agent-aaa.jsonl"),
		filepath.Join(received, "codex-cli", "_default", genuineSession+".jsonl"),
	}
	writeTreeFile(t, busy, plainSession)
	writeTreeFile(t, unchanged[0], parentSession)
	writeTreeFile(t, unchanged[1], `{"cwd":"/Users/steve/code/loom"}`)
	writeTreeFile(t, unchanged[2], reviewerSidechain)
	writeTreeFile(t, unchanged[3], genuineAtRoot)

	dbPath := filepath.Join(t.TempDir(), "summaries.db")
	if err := Run(Options{ReceivedDir: received, DBPath: dbPath}); err != nil {
		t.Fatal(err)
	}
	logs := captureLog(t)
	st, err := summaries.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sweepWants := func(step string, parsed, skipped int) {
		t.Helper()
		logs.Reset()
		r := sweep(context.Background(), st, received, false, false)
		if r.parsed != parsed || r.skipped != skipped || r.errored != 0 || logs.Len() > 0 {
			t.Fatalf("%s: sweep = %+v, want parsed=%d skipped=%d errored=0 and no log line, got:\n%s",
				step, r, parsed, skipped, logs)
		}
	}
	sweepWants("restart", 0, 3)

	for _, path := range unchanged {
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
	}
	// A sweep that looked these rows up would find them stale and fold.
	if _, err := st.DB().Exec(`UPDATE sessions SET source_size = -1 WHERE session_id != 'sess-plain'`); err != nil {
		t.Fatal(err)
	}
	sweepWants("idle", 0, 3)
	appendToFile(t, busy, extraRecord)
	sweepWants("one changed", 1, 2)
	if _, size := rowSource(t, st, "sess-plain"); size != int64(len(plainSession)+len(extraRecord)) {
		t.Errorf("changed session folded at size %d, want its new size", size)
	}
}

// Under --watch a session that grows is folded by the next sweep, and nothing
// else is: the watch keeps what it learned across sweeps.
func TestWatchFoldsChangeOnNextSweep(t *testing.T) {
	received := t.TempDir()
	claude := filepath.Join(received, "claude-code", "-Users-steve-code-loom")
	busy := filepath.Join(claude, "sess-plain.jsonl")
	writeTreeFile(t, busy, plainSession)
	writeTreeFile(t, filepath.Join(claude, "sess-parent.jsonl"), parentSession)
	writeTreeFile(t, filepath.Join(claude, "sess-parent", "subagents", "agent-aaa.jsonl"), reviewerSidechain)
	dbPath := filepath.Join(t.TempDir(), "summaries.db")
	logs := captureLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, Options{ReceivedDir: received, DBPath: dbPath, Watch: true, Interval: 20 * time.Millisecond})
	}()
	defer cancel()

	st, err := summaries.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	waitRow := func(size int64) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var got int64
			if st.DB().QueryRow(`SELECT source_size FROM sessions WHERE session_id = 'sess-plain'`).Scan(&got) == nil && got == size {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("sess-plain row not at size %d", size)
			}
		}
	}
	waitRow(int64(len(plainSession)))
	appendToFile(t, busy, extraRecord)
	waitRow(int64(len(plainSession) + len(extraRecord)))
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if n := strings.Count(logs.String(), "parsed=1 "); n != 1 {
		t.Errorf("watch logged %d one-fold sweeps, want exactly the one for the change:\n%s", n, logs)
	}
}
