package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"loom/internal/knowledge"
	"loom/internal/knowledge/review"
	"loom/internal/knowledge/reviewtest"
)

var universalKey = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")}

// seedUniversalStore extends the git-backed candidate store with what the
// universal gesture acts on and refuses: two validated loom truths, a universal
// truth sharing one of their filenames, and a validated decision. Everything is
// committed, so any write a refused gesture made shows up as dirt.
func seedUniversalStore(t *testing.T) (string, map[string]Artifact) {
	t.Helper()
	root, _ := reviewtest.SeedGitCandidate(t)
	write := func(rel, id, typ string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		scope := filepath.Base(filepath.Dir(rel))
		body := "---\nid: " + id + "\ntitle: Title of " + id + "\nscope: " + scope + "\ntype: " + typ +
			"\nstatus: validated\nevidence:\n  - path: internal/x.go\n---\n\n## Claim\n\nloom retries webhooks.\n"
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("truths/loom/retry-backoff.md", "loom-retry-backoff", "truth")
	write("truths/loom/collide.md", "loom-collide", "truth")
	write("truths/universal/collide.md", "universal-collide", "truth")
	write("decisions/loom/pick.md", "loom-pick", "decision")
	reviewtest.Git(t, root, "add", "-A")
	reviewtest.Git(t, root, "commit", "-m", "seed validated artifacts")

	arts, err := LoadKnowledge()
	if err != nil {
		t.Fatalf("LoadKnowledge: %v", err)
	}
	byID := map[string]Artifact{}
	for _, a := range arts {
		byID[a.ID] = a
	}
	return root, byID
}

// selectArtifact is a knowledge view over the whole store with the cursor on id.
func selectArtifact(t *testing.T, id string) knowledgeModel {
	t.Helper()
	arts, err := LoadKnowledge()
	if err != nil {
		t.Fatalf("LoadKnowledge: %v", err)
	}
	var m knowledgeModel
	m.setArtifacts(arts)
	for i, a := range arts {
		if a.ID == id {
			m.cursor = i
			return m
		}
	}
	t.Fatalf("no artifact %s", id)
	return m
}

// universalHarness runs the App over a knowledge view under a real bubbletea
// program, so the gesture's Batch, Sequence and ExecProcess are dispatched, and
// the copy's commit handled, the way the TUI does it. It presses key at start and
// quits once no commit is outstanding.
type universalHarness struct {
	key       tea.KeyMsg
	app       App
	committed []knowledgeCommittedMsg
	edited    *knowledgeEditedMsg
}

func (h universalHarness) Init() tea.Cmd {
	return func() tea.Msg { return h.key }
}

func (h universalHarness) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case knowledgeCommittedMsg:
		h.committed = append(h.committed, msg)
	case knowledgeEditedMsg:
		h.edited = &msg
	}
	m, cmd := h.app.Update(msg)
	h.app = m.(App)
	switch msg.(type) {
	case knowledgeCommittedMsg, knowledgeEditedMsg:
		if h.app.knowledge.pendingCommits == 0 {
			return h, tea.Quit
		}
	}
	return h, cmd
}

func (h universalHarness) View() string { return "" }

// runUniversal presses u on id in a knowledge overlay and runs the program
// until the gesture's commits have all reported.
func runUniversal(t *testing.T, id string) universalHarness {
	t.Helper()
	return runGesture(t, universalKey, id)
}

func runGesture(t *testing.T, key tea.KeyMsg, id string) universalHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	app := App{overlay: overlayKnowledge, knowledge: selectArtifact(t, id)}
	// An empty reader rather than nil input: RestoreTerminal re-arms the input
	// reader after ExecProcess without checking for a disabled one.
	p := tea.NewProgram(universalHarness{key: key, app: app},
		tea.WithContext(ctx), tea.WithInput(strings.NewReader("")), tea.WithOutput(io.Discard),
		tea.WithoutRenderer(), tea.WithoutSignalHandler())
	final, err := p.Run()
	if err != nil {
		t.Fatalf("program: %v", err)
	}
	return final.(universalHarness)
}

// TestUniversalPromoteFromTheTUI drives u on a validated loom truth: the truth
// is copied to truths/universal/ with its frontmatter rewritten to a distinct id
// that cites the project truth, the project truth stays byte-identical, that
// copy is its own store commit, and $EDITOR then opens on the universal file —
// after the copy's commit, which the editor observes — and what it wrote is the
// next commit. Both truths then load, and u on the project truth again is
// refused for the occupied destination.
func TestUniversalPromoteFromTheTUI(t *testing.T) {
	root, arts := seedUniversalStore(t)
	art := arts["loom-retry-backoff"]
	original, err := os.ReadFile(art.Path)
	if err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(t.TempDir(), "head-at-edit")
	editor := filepath.Join(t.TempDir(), "editor.sh")
	script := "#!/bin/sh\n" +
		"git -C \"$LOOM_KNOWLEDGE_ROOT\" log -1 --format=%s > \"$MARKER\"\n" +
		"printf '\\nRewritten for every project.\\n' >> \"$1\"\n"
	if err := os.WriteFile(editor, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MARKER", marker)
	t.Setenv("VISUAL", editor)

	h := runUniversal(t, art.ID)

	if h.app.knowledge.pendingCommits != 0 {
		t.Errorf("pendingCommits = %d after the gesture, want 0", h.app.knowledge.pendingCommits)
	}
	if len(h.committed) != 1 || h.committed[0].warn.NotCommitted != "" {
		t.Fatalf("the copy's commit did not report cleanly: %+v", h.committed)
	}
	if h.edited == nil || h.edited.status != "" || h.edited.warn.NotCommitted != "" {
		t.Fatalf("the edit did not commit: %+v", h.edited)
	}

	dest := filepath.Join(root, "truths", "universal", "retry-backoff.md")
	if kept, err := os.ReadFile(art.Path); err != nil || string(kept) != string(original) {
		t.Errorf("project truth changed by the promotion (%v):\n%s", err, kept)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("universal file: %v", err)
	}
	fm, _, _ := strings.Cut(strings.TrimPrefix(string(body), "---\n"), "\n---\n")
	for _, want := range []string{"id: universal-retry-backoff", "scope: universal", "promoted_from: loom",
		"related:\n  - loom/retry-backoff.md"} {
		if !strings.Contains(fm, want+"\n") && !strings.HasSuffix(fm, want) {
			t.Errorf("frontmatter missing %q:\n%s", want, fm)
		}
	}
	if n := strings.Count(fm, "\nscope:"); n != 1 {
		t.Errorf("frontmatter carries %d scope: lines, want 1:\n%s", n, fm)
	}
	if !strings.Contains(string(body), "evidence:\n  - path: internal/x.go") {
		t.Errorf("sub-fields did not survive the copy:\n%s", body)
	}

	copySubject := review.UniversalGesture + " truth loom/" + art.ID
	if got, _ := os.ReadFile(marker); strings.TrimSpace(string(got)) != copySubject {
		t.Errorf("editor opened with HEAD at %q, want the copy's commit %q", strings.TrimSpace(string(got)), copySubject)
	}
	if got := reviewtest.Git(t, root, "log", "-1", "--format=%s", "HEAD~1"); got != copySubject {
		t.Errorf("copy commit subject = %q, want %q", got, copySubject)
	}
	names := reviewtest.Git(t, root, "show", "--name-status", "--no-renames", "--format=", "HEAD~1")
	if names != "A\ttruths/universal/retry-backoff.md" {
		t.Errorf("copy commit records more than the universal file:\n%s", names)
	}
	if got := reviewtest.Git(t, root, "log", "-1", "--format=%s"); got != "edit truth universal/universal-retry-backoff" {
		t.Errorf("edit commit subject = %q, want the universal artifact's", got)
	}
	if committed := reviewtest.Git(t, root, "show", "HEAD:truths/universal/retry-backoff.md"); !strings.Contains(committed, "Rewritten for every project.") {
		t.Errorf("edit commit does not carry what the editor wrote:\n%s", committed)
	}
	if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
		t.Errorf("store dirty after the gesture:\n%s", st)
	}

	loaded, err := LoadKnowledge()
	if err != nil {
		t.Fatalf("LoadKnowledge: %v", err)
	}
	found := map[string]string{}
	for _, a := range loaded {
		found[a.ID] = a.Path
	}
	if found[art.ID] != art.Path || found["universal-retry-backoff"] != dest {
		t.Errorf("after the promotion want both truths loaded, got %s=%q universal-retry-backoff=%q",
			art.ID, found[art.ID], found["universal-retry-backoff"])
	}
	_, cmd := selectArtifact(t, art.ID).update(universalKey)
	if msgs := drainCmd(cmd); len(msgs) != 1 || !strings.Contains(string(msgs[0].(statusMsg)), "already exists") {
		t.Errorf("u again on the promoted project truth = %+v, want the already-exists refusal", msgs)
	}
}

// TestUniversalPromoteRefusals: u on anything but a project-scoped validated
// truth, onto an occupied destination, or with no editor to rewrite in, says why
// on the status line and writes nothing.
func TestUniversalPromoteRefusals(t *testing.T) {
	root, arts := seedUniversalStore(t)
	var candidate string
	for id, a := range arts {
		if a.Status == "candidate" {
			candidate = id
		}
	}
	cases := []struct {
		name, id, visual, want string
	}{
		{"candidate", candidate, "true", "not a validated truth"},
		{"decision", "loom-pick", "true", "only truths"},
		{"already universal", "universal-collide", "true", "already universal"},
		{"destination exists", "loom-collide", "true", "already exists"},
		{"no editor", "loom-retry-backoff", "", "$VISUAL/$EDITOR not set"},
		// The artifact's refusal is the one that applies, editor or not.
		{"decision with no editor", "loom-pick", "", "only truths"},
		{"already universal with no editor", "universal-collide", "", "already universal"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("VISUAL", c.visual)
			t.Setenv("EDITOR", "")
			head := reviewtest.Git(t, root, "rev-parse", "HEAD")

			m, cmd := selectArtifact(t, c.id).update(universalKey)
			msgs := drainCmd(cmd)
			if len(msgs) != 1 {
				t.Fatalf("refusal dispatched %d messages, want only the status line: %+v", len(msgs), msgs)
			}
			status, ok := msgs[0].(statusMsg)
			if !ok || !strings.Contains(string(status), c.want) {
				t.Errorf("status = %v, want it to contain %q", msgs[0], c.want)
			}
			if m.pendingCommits != 0 {
				t.Errorf("pendingCommits = %d after a refusal", m.pendingCommits)
			}
			if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
				t.Errorf("HEAD moved on a refusal: %s -> %s", head, now)
			}
			if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
				t.Errorf("refusal wrote to the store:\n%s", st)
			}
		})
	}
}

// TestUniversalPromoteRefusesSymlinkSource: a truth file committed as a symlink
// out of the store loads with the contents it points at, so promoting it from
// that load would publish a file outside the store into truths/universal/. The
// source is read through the store, which refuses the link before anything is
// written or committed.
func TestUniversalPromoteRefusesSymlinkSource(t *testing.T) {
	root, _ := seedUniversalStore(t)
	private := filepath.Join(t.TempDir(), "private.md")
	secret := "---\nid: loom-leak\ntitle: Private notes\n---\n\nprivate contents\n"
	if err := os.WriteFile(private, []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(private, filepath.Join(root, "truths", "loom", "leak.md")); err != nil {
		t.Fatal(err)
	}
	reviewtest.Git(t, root, "add", "-A")
	reviewtest.Git(t, root, "commit", "-m", "commit a symlinked truth")
	t.Setenv("VISUAL", "true")
	head := reviewtest.Git(t, root, "rev-parse", "HEAD")

	m, cmd := selectArtifact(t, "loom-leak").update(universalKey)
	msgs := drainCmd(cmd)
	if len(msgs) != 1 {
		t.Fatalf("refusal dispatched %d messages, want only the status line: %+v", len(msgs), msgs)
	}
	if status, ok := msgs[0].(statusMsg); !ok || !strings.Contains(string(status), "symlink") {
		t.Errorf("status = %v, want the symlink refusal", msgs[0])
	}
	if m.pendingCommits != 0 {
		t.Errorf("pendingCommits = %d after a refusal", m.pendingCommits)
	}
	if _, err := os.Lstat(filepath.Join(root, "truths", "universal", "leak.md")); !os.IsNotExist(err) {
		t.Errorf("destination written from a symlinked source: %v", err)
	}
	if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved on a refusal: %s -> %s", head, now)
	}
	if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
		t.Errorf("refusal wrote to the store:\n%s", st)
	}
}

// TestUniversalPromoteUncommittedCopyOpensNoEditor: when the copy lands but its
// commit does not — here truths/universal/ is ignored, which no promoted file
// may be — the reason reaches the status line and $EDITOR never opens, since
// the edit's commit would fold the promotion into the edit.
func TestUniversalPromoteUncommittedCopyOpensNoEditor(t *testing.T) {
	root, arts := seedUniversalStore(t)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("truths/universal/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reviewtest.Git(t, root, "add", "--", filepath.Join(root, ".gitignore"))
	reviewtest.Git(t, root, "commit", "-m", "ignore truths/universal/")
	opened := filepath.Join(t.TempDir(), "opened")
	editor := filepath.Join(t.TempDir(), "editor.sh")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\ntouch \"$OPENED\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENED", opened)
	t.Setenv("VISUAL", editor)

	h := runUniversal(t, arts["loom-retry-backoff"].ID)

	if len(h.committed) != 1 || h.committed[0].warn.NotCommitted == "" {
		t.Fatalf("the copy's commit was expected to fail: %+v", h.committed)
	}
	if h.edited != nil {
		t.Errorf("the edit ran over an uncommitted copy: %+v", h.edited)
	}
	if _, err := os.Stat(opened); !os.IsNotExist(err) {
		t.Errorf("$EDITOR opened over an uncommitted copy")
	}
	if h.app.knowledge.pendingCommits != 0 {
		t.Errorf("pendingCommits = %d, want 0", h.app.knowledge.pendingCommits)
	}
	if !strings.Contains(h.app.status, "not committed") || !strings.Contains(h.app.status, h.committed[0].warn.NotCommitted) {
		t.Errorf("status = %q, want the copy's not-committed reason", h.app.status)
	}
}

// TestGesturesRefuseAStaleArtifact: the view holds what it loaded, and a second
// reviewer may have edited or moved the file since. Each gesture refuses rather
// than act on what is no longer there, leaves the other reviewer's version
// alone, and reloads the list so the next look is at the store as it is.
func TestGesturesRefuseAStaleArtifact(t *testing.T) {
	const candidate, truth = "loom-notify-state-default-path", "loom-retry-backoff"
	for _, c := range []struct{ name, key, id, failed string }{
		{"promote", "p", candidate, "promote failed: "},
		{"reject", "x", candidate, "reject failed: "},
		{"edit", "e", candidate, "edit failed: "},
		{"universal", "u", truth, "promote to universal failed: "},
	} {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s gone=%v", c.name, gone), func(t *testing.T) {
				root, arts := seedUniversalStore(t)
				t.Setenv("VISUAL", "true")
				m := selectArtifact(t, c.id)
				path, want := arts[c.id].Path, "has changed since it was read"
				if gone {
					want = "is gone"
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, []byte(arts[c.id].Body+"\nEdited elsewhere.\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				reviewtest.Git(t, root, "commit", "-qam", "another reviewer")

				m, cmd := m.update(keyPress(c.key))
				if status := string(msgOf[statusMsg](t, cmd)); !strings.HasPrefix(status, c.failed) || !strings.Contains(status, want) {
					t.Errorf("status = %q, want %q and %q", status, c.failed, want)
				}
				msgOf[knowledgeLoadedMsg](t, cmd)
				if m.pendingCommits != 0 {
					t.Errorf("pendingCommits = %d after a refusal", m.pendingCommits)
				}
				if subject := reviewtest.Git(t, root, "log", "-1", "--format=%s"); subject != "another reviewer" {
					t.Errorf("HEAD = %q, want nothing committed on top", subject)
				}
				if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
					t.Errorf("refusal wrote to the store:\n%s", st)
				}
			})
		}
	}
}

// TestGestureDoesNotWaitForAReviewInFlight: a gesture runs on the update loop,
// where waiting out a filing would freeze the frame.
func TestGestureDoesNotWaitForAReviewInFlight(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	r, err := review.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	var m knowledgeModel
	m.setArtifacts([]Artifact{art})
	start := time.Now()
	_, cmd := m.promote()
	if waited := time.Since(start); waited > time.Second {
		t.Errorf("the gesture waited %s for the lock", waited)
	}
	if status := string(msgOf[statusMsg](t, cmd)); !strings.Contains(status, "another review is in progress") {
		t.Errorf("status = %q, want the lock's refusal", status)
	}
	if st := reviewtest.Git(t, root, "status", "--porcelain"); st != "" {
		t.Errorf("refusal wrote to the store:\n%s", st)
	}
	r.Close()
	if _, cmd := m.promote(); !strings.Contains(string(msgOf[statusMsg](t, cmd)), "promoted → ") {
		t.Error("the gesture is still refused once the lock is released")
	}
}

// TestReviewWhileTheEditorIsOpen: an editor holds no lock, so another review can
// land on the artifact before the person saves. The save is refused, the other
// reviewer's version stands and the draft keeps what was typed. The rewrite that
// opens after a copy to universal is the same edit.
func TestReviewWhileTheEditorIsOpen(t *testing.T) {
	for _, c := range []struct {
		name string
		key  tea.KeyMsg
		id   string
		ref  string
	}{
		{"edit", keyPress("e"), "loom-retry-backoff", "truths/loom/retry-backoff.md"},
		{"universal rewrite", universalKey, "loom-retry-backoff", "truths/universal/retry-backoff.md"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, _ := seedUniversalStore(t)
			dir := t.TempDir()
			opened, saved := filepath.Join(dir, "opened"), filepath.Join(dir, "saved")
			editor := filepath.Join(dir, "editor.sh")
			script := "#!/bin/sh\ntouch \"$OPENED\"\n" +
				"while [ ! -e \"$SAVED\" ]; do sleep 0.05; done\n" +
				"printf '\\nMine.\\n' >> \"$1\"\n"
			if err := os.WriteFile(editor, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("OPENED", opened)
			t.Setenv("SAVED", saved)
			t.Setenv("VISUAL", editor)

			path := filepath.Join(root, c.ref)
			var theirs string
			reviewed := make(chan error, 1)
			go func() {
				// The editor is let go whatever happens, or the program would wait on it.
				defer os.WriteFile(saved, nil, 0o644)
				for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
					if _, err := os.Stat(opened); err == nil {
						break
					} else if time.Now().After(deadline) {
						reviewed <- fmt.Errorf("the editor never opened: %w", err)
						return
					}
				}
				body, err := os.ReadFile(path)
				if err != nil {
					reviewed <- err
					return
				}
				theirs = string(body) + "\nTheirs.\n"
				_, err = review.Do(review.Request{Action: review.ActionEdit, Ref: c.ref,
					Revision: knowledge.RevisionOf(body), Body: theirs})
				reviewed <- err
			}()

			h := runGesture(t, c.key, c.id)
			if err := <-reviewed; err != nil {
				t.Fatalf("the review made while the editor was open: %v", err)
			}
			if h.edited == nil {
				t.Fatal("the edit never reported")
			}
			mine := strings.TrimSuffix(theirs, "\nTheirs.\n") + "\nMine.\n"
			wantDraft(t, *h.edited, h.edited.draft, mine)
			if !strings.Contains(h.app.status, "has changed since it was read") {
				t.Errorf("status = %q, want the stale refusal", h.app.status)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != theirs {
				t.Errorf("the other reviewer's version is gone (%v):\n%s", err, got)
			}
			if got := reviewtest.Git(t, root, "show", "HEAD:"+c.ref); got+"\n" != theirs {
				t.Errorf("HEAD holds:\n%s", got)
			}
			if st := reviewtest.Git(t, root, "status", "--porcelain", "-uall"); st != "" {
				t.Errorf("the refused save left the store dirty:\n%s", st)
			}
			listed := false
			for _, a := range h.app.knowledge.artifacts {
				listed = listed || a.Path == path && a.Body == theirs
			}
			if !listed {
				t.Error("the list was not reloaded with the other reviewer's version")
			}
		})
	}
}

// TestGestureFailuresStripTerminalControls: a refusal carries the item's
// filename, which nothing has checked.
func TestGestureFailuresStripTerminalControls(t *testing.T) {
	_, art := reviewtest.SeedGitCandidate(t)
	art.Path = filepath.Join(filepath.Dir(art.Path), "x\x1b]0;owned\x07.md")
	var m knowledgeModel
	m.setArtifacts([]Artifact{art})
	_, cmd := m.promote()
	if status := string(msgOf[statusMsg](t, cmd)); strings.ContainsAny(status, "\x1b\x07") || !strings.HasPrefix(status, "promote failed: ") {
		t.Errorf("status = %q", status)
	}
}
