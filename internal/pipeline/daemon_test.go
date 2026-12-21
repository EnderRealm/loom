package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/runreport"
	"loom/transport/shipper"
)

// lockedLog is a log destination the test reads while the daemon writes.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) count(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), s)
}

// startDaemon runs the shipper daemon until stop is called; stop waits for it
// to return, as a process exiting would.
func startDaemon(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- shipper.Daemon(ctx) }()
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("daemon: %v", err)
		}
	}
}

// The long-running shipper, which skips what it has already seen, still brings
// each change to the run view inside the 30-second window: a delayed record,
// records held through a receiver outage, and records written while it was
// stopped all land exactly once, byte for byte as the producers wrote them.
func TestDaemonDeliversWithinWindow(t *testing.T) {
	home := t.TempDir()
	loomHome := filepath.Join(home, "loom")
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", loomHome)
	received := filepath.Join(loomHome, "received")
	dbPath := filepath.Join(loomHome, "summaries.db")
	registry := filepath.Join(loomHome, "executions.jsonl")
	cwd := filepath.Join(home, "proj")
	slug := strings.ReplaceAll(cwd, "/", "-")
	transcript := filepath.Join(home, ".claude", "projects", slug, rootSession+".jsonl")
	t0 := time.Now().Add(-time.Minute)

	write(t, transcript, claudeLines(rootSession, cwd, t0, 100, 50, 300, 40))
	record := func(id, extra string, at time.Time) string {
		return fmt.Sprintf(`{"v":1,"kind":"execution","execution_id":%q,"run_id":%q,"agent":"claude-code","session_id":%q,"producer":%q,"started_at":%q,"recorded_at":%q%s}`+"\n",
			id, runID, rootSession, producer, rfc(at), rfc(at), extra)
	}
	write(t, registry, fmt.Sprintf(`{"v":1,"kind":"run","run_id":%q,"ticket":%q,"runtime":"claude-code","agent":"claude-code","session_id":%q,"producer":%q,"started_at":%q,"recorded_at":%q}`+"\n", runID, ticket, rootSession, producer, rfc(t0), rfc(t0))+
		record("root-1", `,"execution_kind":"root"`, t0))

	addr := freePort(t)
	stopReceiver := startReceiver(t, addr, received)
	write(t, filepath.Join(loomHome, "config.json"), fmt.Sprintf(`{"server_url":"http://%s","auth_token":"tok","interval_seconds":1,"notify_on_failure":false}`, addr))
	t.Setenv("LOOM_RECEIVER_TOKEN", "tok")
	logs := &lockedLog{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// visible waits for the view to show want executions, then requires the
	// landed registry and transcript to be the producers' bytes exactly.
	visible := func(step string, want int) {
		t.Helper()
		start := time.Now()
		for {
			sweep(t, received, dbPath)
			d, err := runreport.LoadDetail(dbPath, runID)
			if err == nil && len(d.Report.Executions) == want {
				break
			}
			if time.Since(start) >= 30*time.Second {
				t.Fatalf("%s: run view not current after %s (err %v)", step, time.Since(start), err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		for src, landed := range map[string]string{
			registry:   filepath.Join(received, "loom-executions", "*", "executions.jsonl"),
			transcript: filepath.Join(received, "claude-code", slug, rootSession+".jsonl"),
		} {
			matches, _ := filepath.Glob(landed)
			if len(matches) != 1 {
				t.Fatalf("%s: landed %v for %s", step, matches, landed)
			}
			got, err := os.ReadFile(matches[0])
			if err != nil {
				t.Fatal(err)
			}
			if wantBytes, _ := os.ReadFile(src); !bytes.Equal(got, wantBytes) {
				t.Fatalf("%s: landed %s differs from %s:\n%s\nwant\n%s", step, matches[0], src, got, wantBytes)
			}
		}
	}

	stopDaemon := startDaemon(t)
	visible("first", 1)

	appendTo(t, registry, record("sub-1", `,"execution_kind":"subagent","parent_execution_id":"root-1"`, t0.Add(time.Second)))
	visible("delayed record", 2)

	stopReceiver()
	skipped := logs.count("ship-skipped")
	appendTo(t, registry, record("sub-2", `,"execution_kind":"subagent","parent_execution_id":"root-1"`, t0.Add(2*time.Second)))
	for deadline := time.Now().Add(10 * time.Second); logs.count("ship-skipped") < skipped+2; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no tick ran with the receiver down")
		}
	}
	stopReceiver = startReceiver(t, addr, received)
	defer func() { stopReceiver() }()
	visible("after the outage", 3)

	stopDaemon()
	appendTo(t, registry, record("sub-3", `,"execution_kind":"subagent","parent_execution_id":"root-1"`, t0.Add(3*time.Second)))
	appendTo(t, transcript, claudeLines(rootSession, cwd, t0.Add(4*time.Second), 1, 1, 0, 0))
	stopDaemon = startDaemon(t)
	defer func() { stopDaemon() }()
	visible("after a restart", 4)
}
