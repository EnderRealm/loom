package tui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"loom/internal/config"
	"loom/internal/knowledge/reviewtest"
	"loom/internal/knowledge/store"
)

// draftOf is a's draft as an editor left it, holding body.
func draftOf(t *testing.T, a Artifact, body string) string {
	t.Helper()
	draft, err := writeDraft(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(draft, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return draft
}

// wantDraft checks that body is still in the draft an edit reported, and that
// the reported line names the file.
func wantDraft(t *testing.T, msg knowledgeEditedMsg, draft, body string) {
	t.Helper()
	if msg.draft != draft || !strings.Contains(msg.status, "draft kept at "+shortenPath(draft)) {
		t.Errorf("edit reported draft %q, status %q; want it to name %s", msg.draft, msg.status, draft)
	}
	if kept, err := os.ReadFile(draft); err != nil || string(kept) != body {
		t.Errorf("draft = %q, %v; want the text that was typed", kept, err)
	}
}

func wantNoDrafts(t *testing.T) {
	t.Helper()
	if left, _ := os.ReadDir(draftsDir()); len(left) != 0 {
		t.Errorf("drafts left behind: %v", left)
	}
}

// TestEditCommits: the edit is not a third gesture with commit code of its own.
// What $EDITOR left in the draft is written through the store, which records it
// like any other unit of work. It may change the status, which the review
// command's edit refuses.
func TestEditCommits(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	body := strings.ReplaceAll(reviewtest.CandidateFixture, "status: candidate", "status: deprecated") + "\nEdited by hand.\n"

	msg := finishEdit(art, draftOf(t, art, body), nil)
	if msg.status != "" || msg.warn.NotCommitted != "" || len(msg.artifacts) != 1 {
		t.Fatalf("edit in a git store = %+v, want it committed and reloaded", msg)
	}

	if subject := reviewtest.Git(t, root, "log", "-1", "--format=%s"); subject != "edit truth loom/"+art.ID {
		t.Errorf("commit subject = %q, want the edited artifact's type, scope and id", subject)
	}
	names := reviewtest.Git(t, root, "show", "--name-status", "--format=", "HEAD")
	if !strings.Contains(names, "M\t_candidates/truths/loom/loom-notify-state-default-path--20260426-100856.md") {
		t.Errorf("commit does not record the edited file:\n%s", names)
	}
	if got, _ := os.ReadFile(art.Path); string(got) != body {
		t.Errorf("the store holds:\n%s", got)
	}
	if st := reviewtest.Git(t, root, "status", "--porcelain", "--", art.Path); st != "" {
		t.Errorf("edited path still dirty after the edit:\n%s", st)
	}
	wantNoDrafts(t)
}

// TestEditWithoutChangesLeavesNoCommit: quitting $EDITOR without saving is
// likely the most common use of the gesture. It must read as nothing to record
// rather than as a failed one — no status-line reason, no record in
// knowledge-git.log, no draft — even when the artifact changed meanwhile.
func TestEditWithoutChangesLeavesNoCommit(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	for _, changed := range []bool{false, true} {
		draft := draftOf(t, art, art.Body)
		if changed {
			if err := os.WriteFile(art.Path, []byte(art.Body+"\nTheirs.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			reviewtest.Git(t, root, "commit", "-qam", "another reviewer")
		}
		head := reviewtest.Git(t, root, "rev-parse", "HEAD")
		if msg := finishEdit(art, draft, nil); msg.status != "" || msg.draft != "" || msg.warn != (store.Warn{}) {
			t.Fatalf("an edit that changed nothing reported %+v", msg)
		}
		if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
			t.Errorf("HEAD moved for an edit that changed nothing: %s -> %s", head, now)
		}
		if _, err := os.Stat(filepath.Join(config.Home(), "knowledge-git.log")); !os.IsNotExist(err) {
			t.Errorf("an edit that changed nothing wrote a failure record: %v", err)
		}
		wantNoDrafts(t)
	}
}

// TestFailedEditorKeepsWhatItSaved: an editor that exits non-zero has not asked
// for its text to be stored, and has not asked for it to be lost.
func TestFailedEditorKeepsWhatItSaved(t *testing.T) {
	_, art := reviewtest.SeedGitCandidate(t)
	if msg := finishEdit(art, draftOf(t, art, art.Body), errors.New("exit status 1")); msg.draft != "" || msg.status != "editor exited: exit status 1" {
		t.Errorf("a failed editor that saved nothing = %+v", msg)
	}
	wantNoDrafts(t)
	draft := draftOf(t, art, "typed\n")
	wantDraft(t, finishEdit(art, draft, errors.New("exit status 1")), draft, "typed\n")
	if got, _ := os.ReadFile(art.Path); string(got) != art.Body {
		t.Errorf("the store took the failed editor's text:\n%s", got)
	}
}

// TestKeptDraftWithdrawsAHeldQuit: the line naming the draft is the only place
// it is named, so a quit waiting on the edit does not leave without showing it.
func TestKeptDraftWithdrawsAHeldQuit(t *testing.T) {
	a := App{quitting: true}
	a.knowledge.pendingCommits = 1
	m, _ := a.Update(knowledgeEditedMsg{draft: "/x/edit-1.md", status: "edit not saved, draft kept at /x/edit-1.md: gone"})
	if app := m.(App); app.quitting || app.knowledge.pendingCommits != 0 || !strings.Contains(app.status, "/x/edit-1.md") {
		t.Errorf("quitting = %v, pending = %d, status = %q; want the draft shown", app.quitting, app.knowledge.pendingCommits, app.status)
	}
}

// TestPromoteLeftoverAndFailedCommitBothReachTheStatusLine drives the gesture
// through the App: a candidate left behind and a commit that failed are two
// outcomes, and the status line says each — the leftover on the gesture's own
// line, the commit's reason composed onto it — rather than one standing in for
// the other. The commit is failed by a stale lock on the branch ref, as in
// TestRejectCommitFailureKeepsArchive.
func TestPromoteLeftoverAndFailedCommitBothReachTheStatusLine(t *testing.T) {
	reviewtest.RequireRefFormatFiles(t)
	root, art := reviewtest.SeedGitCandidate(t, "--ref-format=files")
	branch := reviewtest.Git(t, root, "symbolic-ref", "--short", "HEAD")
	if err := os.WriteFile(filepath.Join(root, ".git", "refs", "heads", branch+".lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	reviewtest.LockCandidateDir(t, art)

	a := App{overlay: overlayKnowledge}
	a.knowledge.setArtifacts([]Artifact{art})
	var cmd tea.Cmd
	a.knowledge, cmd = a.knowledge.promote()
	var commitWarn store.Warn
	for _, msg := range drainCmd(cmd) {
		switch msg := msg.(type) {
		case statusMsg:
		case knowledgeCommittedMsg:
			commitWarn = msg.warn
		default:
			continue
		}
		m, _ := a.Update(msg)
		a = m.(App)
	}

	if commitWarn.NotCommitted == "" {
		t.Fatal("the stale ref lock did not fail the commit")
	}
	if !strings.Contains(a.status, "promoted → ") {
		t.Errorf("status = %q, does not report the promotion", a.status)
	}
	if !strings.Contains(a.status, "candidate not removed") {
		t.Errorf("status = %q, does not report the candidate left behind", a.status)
	}
	if !strings.Contains(a.status, "not committed: "+commitWarn.NotCommitted) {
		t.Errorf("status = %q, dropped the commit's own reason %q", a.status, commitWarn.NotCommitted)
	}
}

// TestReviewListKeysPromoteAndReject drives the review list as a reviewer does:
// the candidate is listed, p leaves it listed as validated, x takes it off the
// list, and either way the store commit lands clean.
func TestReviewListKeysPromoteAndReject(t *testing.T) {
	for _, tc := range []struct{ key, status, listed string }{
		{"p", "promoted → ", "validated"},
		{"x", "rejected — archived to _rejected/", ""},
	} {
		t.Run(tc.key, func(t *testing.T) {
			root, art := reviewtest.SeedGitCandidate(t)
			a := App{overlay: overlayKnowledge}
			a.knowledge.setSize(120, 30)
			// Every message the update loop would deliver, but for the timer that
			// clears the status line.
			deliver := func(cmd tea.Cmd) {
				t.Helper()
				for _, msg := range drainCmd(cmd) {
					switch msg.(type) {
					case knowledgeLoadedMsg, statusMsg, knowledgeCommittedMsg:
						m, _ := a.Update(msg)
						a = m.(App)
					}
				}
			}
			deliver(loadKnowledgeCmd())
			if out := a.knowledge.view(); !strings.Contains(out, art.ID) || !strings.Contains(out, "candidate") {
				t.Fatalf("list does not show the candidate:\n%s", out)
			}

			m, cmd := a.Update(keyPress(tc.key))
			a = m.(App)
			deliver(cmd)

			if !strings.Contains(a.status, tc.status) || strings.Contains(a.status, "not committed") || strings.Contains(a.status, "not saved") {
				t.Errorf("status = %q, want a clean %q", a.status, tc.status)
			}
			listed := ""
			if arts := a.knowledge.artifacts; len(arts) == 1 {
				listed = arts[0].Status
			}
			if listed != tc.listed {
				t.Errorf("listed status = %q, want %q", listed, tc.listed)
			}
			if dirt := reviewtest.Git(t, root, "status", "--porcelain"); dirt != "" {
				t.Errorf("the gesture left the store dirty:\n%s", dirt)
			}
		})
	}
}

// TestEditOutsideTheStoreDegrades: the store can refuse the path itself, and an
// edit that recorded nothing must reach the status line rather than read as a
// clean one.
func TestEditOutsideTheStoreDegrades(t *testing.T) {
	_, art := reviewtest.SeedGitCandidate(t)
	draft := draftOf(t, art, "typed\n")
	art.Path = filepath.Join(t.TempDir(), "elsewhere.md")

	wantDraft(t, finishEdit(art, draft, nil), draft, "typed\n")
	if _, err := os.Stat(art.Path); !os.IsNotExist(err) {
		t.Errorf("an edit the store refused was written: %v", err)
	}
}
