package summarize

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/passcost"
	"loom/internal/summaries"
)

// The benchmark history is the size and mix of a long-lived server's received
// tree: 9,000 sessions, and 7,000 subagent transcripts beneath some of them.
const (
	benchTop      = 4700
	benchAgents   = 7000
	benchParents  = 900
	benchRollouts = 4300
	benchMetaPad  = 22 << 10
)

// BenchmarkSummarize sweeps a history a previous process folded, the state a
// restarted summarizer spends its life in.
func BenchmarkSummarize(b *testing.B) {
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(os.Stderr) })
	received := b.TempDir()
	put := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(strings.TrimSuffix(path, ".jsonl")+".meta.json", []byte(`{"cwd":"/nonexistent/loom"}`), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	claude := filepath.Join(received, "claude-code", "-nonexistent-loom")
	for i := range benchTop {
		id := fmt.Sprintf("sess-%05d", i)
		put(filepath.Join(claude, id+".jsonl"), strings.ReplaceAll(plainSession, "sess-plain", id))
	}
	for i := range benchAgents {
		put(filepath.Join(claude, fmt.Sprintf("sess-%05d", i%benchParents), "subagents", fmt.Sprintf("agent-%05d.jsonl", i)), reviewerSidechain)
	}
	rollout := strings.Replace(genuineAtRoot, `"cwd":"/"`, `"cwd":"/","base_instructions":"`+strings.Repeat("x", benchMetaPad)+`"`, 1)
	for i := range benchRollouts {
		id := fmt.Sprintf("%08d-0000-7861-af4a-736b144f469f", i)
		put(filepath.Join(received, "codex-cli", "_default", id+".jsonl"), strings.ReplaceAll(rollout, genuineSession, id))
	}

	dbPath := filepath.Join(b.TempDir(), "summaries.db")
	if err := Run(Options{ReceivedDir: received, DBPath: dbPath}); err != nil {
		b.Fatal(err)
	}
	st, err := summaries.Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	pass := func() {
		if r := sweep(context.Background(), st, received, false, false); r.errored > 0 || r.seen != benchTop+benchRollouts {
			b.Fatalf("sweep = %+v", r)
		}
	}
	pass()
	b.Run("idle", func(b *testing.B) { passcost.Report(b, func() {}, pass) })
	changing := filepath.Join(claude, fmt.Sprintf("sess-%05d.jsonl", benchTop-1))
	line := strings.ReplaceAll(extraRecord, "sess-plain", fmt.Sprintf("sess-%05d", benchTop-1))
	b.Run("one-changing", func(b *testing.B) {
		passcost.Report(b, func() {
			f, err := os.OpenFile(changing, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				b.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteString(line); err != nil {
				b.Fatal(err)
			}
		}, pass)
	})
}
