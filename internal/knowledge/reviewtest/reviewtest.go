// Package reviewtest seeds the throwaway knowledge store the review tests act
// on, for internal/knowledge/review and for the TUI and the commands built on
// it. Every store points LOOM_KNOWLEDGE_ROOT and LOOM_HOME into the test's own
// directories, so no test reaches the machine's store.
package reviewtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/knowledge"
)

const CandidateFixture = `---
id: loom-notify-state-default-path
title: Shipper notification state persists at $LOOM_HOME/transport/notify.state
scope: loom
type: truth
status: candidate
evidence:
  - path: transport/internal/notify/notify.go
    line: 42
    note: statePath() returns filepath.Join(config.TransportDir(), "notify.state")
sources:
  - session: n/a
    project: loom
related: []
verified_at: 2026-04-26
status: candidate
extracted_at: 2026-04-26T10:08:56
extracted_by: claude:sonnet
---

## Claim

The shipper persists notification state at $LOOM_HOME/transport/notify.state.
`

// LogFixture mirrors the log.md the store bootstraps at init — the file reject
// records into, and which no tool creates.
const LogFixture = `# Ingest Log

Append-only chronological record of extraction events and store changes. Format: one ` + "`## [YYYY-MM-DD]`" + ` entry per event with a one-line summary.
`

// SeedCandidate seeds the fixture into a fresh knowledge root and points the
// store at it. LOOM_HOME is redirected too, so a gesture that can't commit
// writes knowledge-git.log into the test's own state root rather than the
// developer's ~/.loom.
func SeedCandidate(t *testing.T) (string, knowledge.Artifact) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", root)
	t.Setenv("LOOM_HOME", t.TempDir())
	// Isolate every git these tests run — the code under test included — from
	// the developer's config: init.templateDir would seed repos we did not ask
	// for, and a global identity would mask a fixture that configures none.
	// Repo-local config is then the only identity source.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	dir := filepath.Join(root, "_candidates", "truths", "loom")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "loom-notify-state-default-path--20260426-100856.md")
	if err := os.WriteFile(path, []byte(CandidateFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "log.md"), []byte(LogFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	arts, err := knowledge.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(arts) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(arts))
	}
	return root, arts[0]
}

// Git runs a git command against a test store. gpgsign is pinned off so a
// signing key in the host's global config can't stall the seed commit.
func Git(t *testing.T, root string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", root, "-c", "commit.gpgsign=false"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// RequireRefFormatFiles skips on a git that predates --ref-format (2.45), whose
// Git would otherwise die inside the fixture and read as a failure of the
// code under test.
func RequireRefFormatFiles(t *testing.T) {
	t.Helper()
	if err := exec.Command("git", "-C", t.TempDir(), "init", "--ref-format=files").Run(); err != nil {
		t.Skip("git does not support --ref-format")
	}
}

// SeedGitCandidate seeds the fixture into a knowledge root that is a git repo
// with the candidate committed, so a gesture has a HEAD to build on. Identity
// is configured repo-locally; the host's global git config is never written.
func SeedGitCandidate(t *testing.T, initArgs ...string) (root string, art knowledge.Artifact) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root, art = SeedCandidate(t)
	Git(t, root, append([]string{"init"}, initArgs...)...)
	Git(t, root, "config", "user.email", "test@example.com")
	Git(t, root, "config", "user.name", "loom test")
	Git(t, root, "add", "-A")
	Git(t, root, "commit", "-m", "seed store")
	return root, art
}

// LockCandidateDir makes the seeded candidate unremovable: removing a file needs
// write permission on its directory, not on the file.
func LockCandidateDir(t *testing.T, art knowledge.Artifact) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Dir(art.Path)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	// Restored before the temp directory's own cleanup, which runs after this.
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
}

// TicketTitle is the title of the candidate SeedTicketCandidate writes.
const TicketTitle = "Notifier repeats an alert it already sent"

// SeedTicketCandidate writes a bug candidate for the loom scope into the store
// at root, under the filename name, and commits it.
func SeedTicketCandidate(t *testing.T, root, name string) string {
	t.Helper()
	body := `---
id: loom-notifier-repeats-alert
title: ` + TicketTitle + `
scope: loom
type: ticket
ticket_type: bug
status: candidate
evidence:
  - path: transport/internal/notify/notify.go
    note: "state is written after the send"
sources:
  - session: 91d979db-8c94-4f38-999b-90b028c5b543
    project: loom
    date: 2026-03-25
---

## Problem

A crash between the send and the state write repeats the alert.
`
	path := filepath.Join(root, "_candidates", "tickets", "loom", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	Git(t, root, "add", "--", path)
	Git(t, root, "commit", "-m", "seed ticket candidate")
	return path
}
