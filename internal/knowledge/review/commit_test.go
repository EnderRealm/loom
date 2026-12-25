package review

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/knowledge"
	"loom/internal/knowledge/reviewtest"
)

const requestEnv = "LOOM_TEST_REVIEW_REQUEST"

// TestReviewInAnotherProcess is the second process of
// TestCommitsAcrossProcessesBothLand, and skips anywhere else.
func TestReviewInAnotherProcess(t *testing.T) {
	raw := os.Getenv(requestEnv)
	if raw == "" {
		t.Skip("run by TestCommitsAcrossProcessesBothLand")
	}
	var req Request
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	doc, err := Do(req)
	if err != nil || doc.Record == nil || !doc.Record.Committed || !doc.Record.Pushed {
		out, _ := json.Marshal(doc)
		t.Fatalf("review = %s, %v; want it committed and pushed", out, err)
	}
}

// TestCommitsAcrossProcessesBothLand: a TUI gesture releases the review lock
// before its commit runs, so another process's review commits beside it. A clean
// filter that sleeps keeps `git add` on index.lock long enough that the two are
// certain to overlap.
func TestCommitsAcrossProcessesBothLand(t *testing.T) {
	root, first := reviewtest.SeedGitCandidate(t)
	second := filepath.Join(filepath.Dir(first.Path), "loom-second--20260427-100856.md")
	body := strings.Replace(reviewtest.CandidateFixture, "id: loom-notify-state-default-path", "id: loom-second", 1)
	if err := os.WriteFile(second, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	remote := t.TempDir()
	reviewtest.Git(t, remote, "init", "--bare")
	reviewtest.Git(t, root, "add", "-A")
	reviewtest.Git(t, root, "commit", "-m", "seed the second candidate")
	reviewtest.Git(t, root, "remote", "add", "origin", remote)
	reviewtest.Git(t, root, "push", "-u", "origin", "HEAD")
	reviewtest.Git(t, root, "config", "filter.slow.clean", "sleep 1; cat")
	if err := os.WriteFile(filepath.Join(root, ".git", "info", "attributes"), []byte("*.md filter=slow\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, commit, err := rejectCandidate(first)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(Request{Action: ActionReject, Ref: refOf(root, second), Revision: knowledge.RevisionOf([]byte(body))})
	other := exec.Command(os.Args[0], "-test.run=^TestReviewInAnotherProcess$", "-test.v")
	other.Env = append(os.Environ(), requestEnv+"="+string(req))
	var out strings.Builder
	other.Stdout, other.Stderr = &out, &out
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	warn := commit()
	if err := other.Wait(); err != nil {
		t.Errorf("the other process: %v\n%s", err, out.String())
	}
	if warn.NotCommitted != "" || warn.NotPushed != "" {
		t.Errorf("the gesture's commit = %+v, want it committed and pushed", warn)
	}
	subjects := reviewtest.Git(t, root, "log", "-2", "--format=%s", "@{upstream}")
	for _, want := range []string{"reject truth loom/loom-notify-state-default-path", "reject truth loom/loom-second"} {
		if !strings.Contains(subjects, want) {
			t.Errorf("published history lacks %q:\n%s", want, subjects)
		}
	}
	if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
		t.Errorf("a decision was left uncommitted:\n%s", st)
	}
}
