package shipper

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/config"
	"loom/transport/internal/source"
)

// A spool that cannot be read hides the hosted agents' sessions, which the
// report has to say, but not the operator's own backlog. The spool root is a
// file, so listing it fails with something other than not-exist.
func TestPrintHealthUnreadableSpoolCountsOperatorSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", t.TempDir())
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	const project = "-Users-steve-code-loom"
	const session = "55555555-5555-4555-8555-555555555555"
	dir := filepath.Join(home, ".claude", "projects", project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"user","cwd":"/Users/steve/code/loom","sessionId":"` + session + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	spool := config.ClaudeSpoolDir()
	if err := os.MkdirAll(filepath.Dir(spool), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spool, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	var health bytes.Buffer
	if err := PrintHealth(&health); err != nil {
		t.Fatal(err)
	}
	if want := source.ClaudeAgent + " / " + project + ": 1 session,"; !strings.Contains(health.String(), want) {
		t.Errorf("health is missing %q:\n%s", want, health.String())
	}
	if want := "fail stage=status agent=" + source.ClaudeAgent; !strings.Contains(logs.String(), want) {
		t.Errorf("logs are missing %q:\n%s", want, logs.String())
	}
}

// onceFailureActive runs one tick and returns the outstanding failure that
// `loom status --json` reports after it.
func onceFailureActive(t *testing.T) bool {
	t.Helper()
	Once()
	h, err := ReadSyncHealth()
	if err != nil {
		t.Fatal(err)
	}
	return *h.FailureActive
}

// stubOsascript turns notifications on for the fixture and stands in for
// osascript: every call is recorded and exits with the status last set. PATH
// holds nothing else, so the real one is never reached.
func stubOsascript(t *testing.T, fx *idleFixture) (exit func(status int), calls func() int) {
	t.Helper()
	bin := t.TempDir()
	record := filepath.Join(bin, "calls")
	exit = func(status int) {
		script := fmt.Sprintf("#!/bin/sh\necho call >> '%s'\nexit %d\n", record, status)
		if err := os.WriteFile(filepath.Join(bin, "osascript"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	calls = func() int {
		data, err := os.ReadFile(record)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return bytes.Count(data, []byte("\n"))
	}
	exit(0)
	t.Setenv("PATH", bin)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, config.Path(), fmt.Sprintf(`{"server_url":%q,"notify_on_failure":true}`, cfg.ServerURL))
	return exit, calls
}

func TestFailureActiveWithoutNotification(t *testing.T) {
	fx := newIdleFixture(t)
	fx.recv.down = true
	if !onceFailureActive(t) {
		t.Errorf("failure_active is false after a tick that could not reach the receiver:\n%s", fx.logs)
	}
	fx.recv.down = false
	if onceFailureActive(t) {
		t.Errorf("failure_active is still true after a healthy tick:\n%s", fx.logs)
	}
}

// A tick that cannot load its config captures and ships nothing, so it counts
// as failed. It keeps the last sync on record: only the outcome changed.
func TestFailureActiveWhenConfigUnloadable(t *testing.T) {
	fx := newIdleFixture(t)
	healthy, err := os.ReadFile(config.Path())
	if err != nil {
		t.Fatal(err)
	}
	if onceFailureActive(t) {
		t.Fatalf("failure_active is true after a healthy tick:\n%s", fx.logs)
	}
	synced, _ := LastSync()
	writeFile(t, config.Path(), `{"server_url":`)
	if !onceFailureActive(t) {
		t.Errorf("failure_active is false after a tick that could not load its config:\n%s", fx.logs)
	}
	if last, ok := LastSync(); !ok || !last.Equal(synced) {
		t.Errorf("last sync = %v, %v after a tick that could not load its config, want %v", last, ok, synced)
	}
	writeFile(t, config.Path(), string(healthy))
	if onceFailureActive(t) {
		t.Errorf("failure_active is still true after the config was repaired:\n%s", fx.logs)
	}
}

// A daemon that cannot load its config exits before its first tick, so the
// failure is recorded on the way out, unless another shipper holds the lock:
// the state is then that shipper's to write.
func TestFailureActiveWhenDaemonConfigUnloadable(t *testing.T) {
	fx := newIdleFixture(t)
	healthy, err := os.ReadFile(config.Path())
	if err != nil {
		t.Fatal(err)
	}
	if onceFailureActive(t) {
		t.Fatalf("failure_active is true after a healthy tick:\n%s", fx.logs)
	}
	synced, _ := LastSync()
	writeFile(t, config.Path(), `{"server_url":`)
	_, want := LoadConfig()
	if want == nil {
		t.Fatal("the broken config loaded")
	}

	// Already cancelled, so a daemon that did start returns after one tick.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	daemonFailureActive := func() bool {
		t.Helper()
		if err := Daemon(ctx); err == nil || err.Error() != want.Error() {
			t.Fatalf("Daemon returned %v, want %v", err, want)
		}
		h, err := ReadSyncHealth()
		if err != nil {
			t.Fatal(err)
		}
		return *h.FailureActive
	}

	unlock, err := acquireLock()
	if err != nil {
		t.Fatal(err)
	}
	active := daemonFailureActive()
	unlock()
	if active {
		t.Errorf("the daemon wrote the notify state while another shipper held the lock:\n%s", fx.logs)
	}
	if !daemonFailureActive() {
		t.Errorf("failure_active is false after the daemon could not load its config:\n%s", fx.logs)
	}
	if last, ok := LastSync(); !ok || !last.Equal(synced) {
		t.Errorf("last sync = %v, %v after the daemon could not load its config, want %v", last, ok, synced)
	}
	writeFile(t, config.Path(), string(healthy))
	if onceFailureActive(t) {
		t.Errorf("failure_active is still true after the config was repaired:\n%s", fx.logs)
	}
}

// A failure notice that was never delivered leaves the failure on record, and
// is not followed by a recovery notice for something the user was never told.
func TestFailureActiveWhenNotifyFails(t *testing.T) {
	fx := newIdleFixture(t)
	exit, calls := stubOsascript(t, fx)
	exit(1)
	fx.recv.down = true
	active := onceFailureActive(t)
	if calls() != 1 {
		t.Fatalf("osascript ran %d times, want 1:\n%s", calls(), fx.logs)
	}
	if !active {
		t.Errorf("failure_active is false after a failed tick whose notification failed:\n%s", fx.logs)
	}
	exit(0)
	fx.recv.down = false
	if onceFailureActive(t) || calls() != 1 {
		t.Errorf("after a healthy tick osascript ran %d times, want 1, with failure_active cleared:\n%s", calls(), fx.logs)
	}
}

// The recovery notice is owed once a failure notice was delivered: a healthy
// tick that cannot deliver it clears the failure, and the next one retries.
func TestRecoveryNoticeIsRetried(t *testing.T) {
	fx := newIdleFixture(t)
	exit, calls := stubOsascript(t, fx)
	fx.recv.down = true
	if !onceFailureActive(t) || calls() != 1 {
		t.Fatalf("failed tick: osascript ran %d times, want 1, with failure_active set:\n%s", calls(), fx.logs)
	}
	fx.recv.down = false
	exit(1)
	if onceFailureActive(t) || calls() != 2 {
		t.Errorf("undelivered recovery: osascript ran %d times, want 2, with failure_active cleared:\n%s", calls(), fx.logs)
	}
	exit(0)
	for range 2 {
		if onceFailureActive(t) || calls() != 3 {
			t.Errorf("retried recovery: osascript ran %d times, want 3, with failure_active cleared:\n%s", calls(), fx.logs)
		}
	}
}
