package review

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/knowledge"
	"loom/internal/knowledge/reviewtest"
	"loom/internal/tktest"
)

// TestActionsRecheckTheirFile: an item read before the lock was taken is
// compared again by the action itself, so a write that landed in between is
// never acted over.
func TestActionsRecheckTheirFile(t *testing.T) {
	tktest.NewStore(t)
	root, candidate := reviewtest.SeedGitCandidate(t)
	reviewtest.SeedTicketCandidate(t, root, ticketFile)
	item := func(state, rel string) knowledge.Artifact {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("---\nid: loom-y\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return knowledge.Artifact{Type: "truth", Scope: "loom", State: state, Path: path}.WithBody("---\nid: loom-y\n---\n")
	}
	ticketCandidate := loadTicket(t)
	truth := item(knowledge.StateValidated, "truths/loom/y.md")
	rejected := item(knowledge.StateRejected, "_candidates/_rejected/truths/loom/loom-y--1.md")
	reviewtest.Git(t, root, "add", "-A")
	reviewtest.Git(t, root, "commit", "-m", "seed items")
	before := ticketCount(t)

	r, err := Open(0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for name, c := range map[string]struct {
		a   knowledge.Artifact
		act func(knowledge.Artifact) error
	}{
		"validate": {candidate, func(a knowledge.Artifact) error { _, _, _, err := r.Promote(a); return err }},
		"reject":   {candidate, func(a knowledge.Artifact) error { _, _, err := r.Reject(a); return err }},
		"restore":  {rejected, func(a knowledge.Artifact) error { _, _, err := r.Restore(a); return err }},
		"edit":     {candidate, func(a knowledge.Artifact) error { _, err := r.Edit(a, a.Body+"\nMine.\n"); return err }},
		"copy":     {truth, func(a knowledge.Artifact) error { _, _, err := r.PromoteUniversal(a); return err }},
		"file":     {ticketCandidate, func(a knowledge.Artifact) error { _, err := r.File(a, "", ""); return err }},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(c.a.Path, []byte(c.a.Body+"\nTheirs.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := c.act(c.a); CodeOf(err) != CodeStale {
				t.Errorf("err = %v, want the stale refusal", err)
			}
			if body, err := os.ReadFile(c.a.Path); err != nil || string(body) != c.a.Body+"\nTheirs.\n" {
				t.Errorf("the other reviewer's version is gone (%v):\n%s", err, body)
			}
			if err := os.WriteFile(c.a.Path, []byte(c.a.Body), 0o644); err != nil {
				t.Fatal(err)
			}
			if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
				t.Errorf("the refusal wrote to the store:\n%s", st)
			}
		})
	}
	if after := ticketCount(t); after != before {
		t.Errorf("tk went from %d to %d tickets", before, after)
	}
}

// TestLockAdmitsOneReviewer: the second holder is told so, and the lock is free
// again once the first lets go.
func TestLockAdmitsOneReviewer(t *testing.T) {
	reviewtest.SeedCandidate(t)
	first, err := Open(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(0); CodeOf(err) != CodeBusy {
		t.Errorf("a second reviewer: err = %v, want busy", err)
	}
	first.Close()
	second, err := Open(0)
	if err != nil {
		t.Fatalf("after the first closed: %v", err)
	}
	second.Close()
}
