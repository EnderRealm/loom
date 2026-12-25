package review

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/config"
	"loom/internal/knowledge"
	"loom/internal/knowledge/reviewtest"
	"loom/internal/knowledge/store"
)

// promoteCandidate and rejectCandidate take the lock for one gesture, as the TUI
// does.
func promoteCandidate(a knowledge.Artifact) (string, store.Commit, string, error) {
	r, err := Open(0)
	if err != nil {
		return "", nil, "", err
	}
	defer r.Close()
	return r.Promote(a)
}

func rejectCandidate(a knowledge.Artifact) (string, store.Commit, error) {
	r, err := Open(0)
	if err != nil {
		return "", nil, err
	}
	defer r.Close()
	return r.Reject(a)
}

// promoteNow and rejectNow run a gesture and its deferred commit together, for
// the tests that assert on the record rather than on the ordering of the two.
// promoteNow fails a promote that left its candidate behind, which none of its
// callers set up: that outcome is asserted where it is caused.
func promoteNow(a knowledge.Artifact) (string, store.Warn, error) {
	dest, commit, leftover, err := promoteCandidate(a)
	if err != nil {
		return dest, store.Warn{}, err
	}
	if leftover != "" {
		return dest, store.Warn{}, fmt.Errorf("candidate left behind: %s", leftover)
	}
	return dest, commit(), nil
}

func rejectNow(a knowledge.Artifact) (string, store.Warn, error) {
	dest, commit, err := rejectCandidate(a)
	if err != nil {
		return dest, store.Warn{}, err
	}
	return dest, commit(), nil
}

func TestPromoteCandidate(t *testing.T) {
	root, art := reviewtest.SeedCandidate(t)
	if art.Status != "candidate" {
		t.Fatalf("seed status = %q, want candidate", art.Status)
	}

	dest, _, err := promoteNow(art)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}

	// Scope prefix stripped from the validated filename; lands in truths/loom/.
	want := filepath.Join(root, "truths", "loom", "notify-state-default-path.md")
	if dest != want {
		t.Errorf("dest = %q, want %q", dest, want)
	}
	if _, err := os.Stat(art.Path); !os.IsNotExist(err) {
		t.Errorf("source still present after promote: %v", err)
	}

	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	if strings.Contains(s, "status: candidate") {
		t.Errorf("promoted file still has candidate status:\n%s", s)
	}
	if strings.Count(s, "status:") != 1 {
		t.Errorf("expected exactly one status line, got %d:\n%s", strings.Count(s, "status:"), s)
	}
	if !strings.Contains(s, "status: validated") {
		t.Errorf("promoted file missing validated status:\n%s", s)
	}
	if strings.Contains(s, "extracted_at") || strings.Contains(s, "extracted_by") {
		t.Errorf("promoted file retains candidate-only provenance:\n%s", s)
	}
	if strings.Contains(s, "scope_mismatch") {
		t.Errorf("promoted file carries a scope_mismatch key:\n%s", s)
	}
	if !strings.Contains(s, "verified_at:") {
		t.Errorf("promoted file missing verified_at:\n%s", s)
	}
	// Body and evidence sub-fields survive untouched.
	if !strings.Contains(s, "## Claim") || !strings.Contains(s, "statePath()") {
		t.Errorf("promoted file lost body/evidence content:\n%s", s)
	}

	// Reloading the store now classifies it as validated.
	arts, err := knowledge.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 1 || arts[0].Status != "validated" {
		t.Errorf("after promote, expected 1 validated artifact, got %+v", arts)
	}
}

// seedFlaggedCandidate rewrites the seeded candidate as one flagged for its
// scope: scope: set to declared, scope_mismatch: warp appended.
func seedFlaggedCandidate(t *testing.T, declared string) (string, knowledge.Artifact) {
	t.Helper()
	root, art := reviewtest.SeedCandidate(t)
	body := strings.Replace(reviewtest.CandidateFixture, "scope: loom\n", "scope: "+declared+"\n", 1)
	body = strings.Replace(body, "extracted_by: claude:sonnet\n", "extracted_by: claude:sonnet\nscope_mismatch: warp\n", 1)
	if err := os.WriteFile(art.Path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	arts, err := knowledge.Load()
	if err != nil || len(arts) != 1 {
		t.Fatalf("Load: %v, %d artifacts", err, len(arts))
	}
	return root, arts[0]
}

// TestPromoteRefusesUnresolvedScopeMismatch: a candidate the extractor flagged
// declares a scope other than the directory it sits in, and promoting it would
// move that schema violation into the validated tree, which derives scope from
// the directory alone.
func TestPromoteRefusesUnresolvedScopeMismatch(t *testing.T) {
	for _, declared := range []string{"warp", `"warp"`} {
		root, art := seedFlaggedCandidate(t, declared)

		_, _, err := promoteNow(art)
		if err == nil {
			t.Fatalf("scope %s: promote of a flagged candidate was not refused", declared)
		}
		if !strings.Contains(err.Error(), `"warp"`) || !strings.Contains(err.Error(), "loom") {
			t.Errorf("refusal %q does not name the declared scope and the directory", err)
		}
		if _, err := os.Stat(art.Path); err != nil {
			t.Errorf("candidate should remain after a refused promote: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "truths")); !os.IsNotExist(err) {
			t.Errorf("refused promote wrote into the validated tree: %v", err)
		}
	}
}

// TestPromoteRefusesFlaggedCandidateWithoutScope: with the verdict present and
// no scope: to compare, agreement with the directory cannot be shown.
func TestPromoteRefusesFlaggedCandidateWithoutScope(t *testing.T) {
	_, art := seedFlaggedCandidate(t, "loom")
	art.Body = strings.Replace(art.Body, "scope: loom\n", "", 1)

	if _, _, err := promoteNow(art); CodeOf(err) != CodeScopeMismatch {
		t.Fatalf("promote of a flagged candidate with no scope: err = %v, want the scope refusal", err)
	}
}

// TestPromoteCorrectedScopeMismatch: once the human corrects scope: to the
// directory the mismatch is resolved, the candidate promotes, and the stale
// verdict stays behind at the review gate.
func TestPromoteCorrectedScopeMismatch(t *testing.T) {
	_, art := seedFlaggedCandidate(t, "loom")

	dest, _, err := promoteNow(art)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "scope_mismatch") {
		t.Errorf("promoted file carries a scope_mismatch key:\n%s", body)
	}
	if !strings.Contains(string(body), "scope: loom\n") {
		t.Errorf("promoted file lost its scope:\n%s", body)
	}
}

func TestPromoteFrontmatterDropsScopeMismatch(t *testing.T) {
	in := "---\nid: x\nscope: loom\nstatus: candidate\nscope_mismatch: warp\n---\n\nscope_mismatch: warp stays in prose\n"
	out := promoteFrontmatter(in)
	fm, prose, _ := strings.Cut(strings.TrimPrefix(out, "---\n"), "---\n")
	if strings.Contains(fm, "scope_mismatch") {
		t.Errorf("frontmatter retains scope_mismatch:\n%s", out)
	}
	if !strings.Contains(prose, "scope_mismatch: warp stays in prose") {
		t.Errorf("body text was altered:\n%s", out)
	}
}

func TestPromoteCandidateNoOverwrite(t *testing.T) {
	root, art := reviewtest.SeedCandidate(t)
	// Pre-create the validated target.
	dir := filepath.Join(root, "truths", "loom")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(dir, "notify-state-default-path.md")
	if err := os.WriteFile(existing, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := promoteNow(art); err == nil {
		t.Fatal("expected promote to refuse overwriting an existing validated file")
	}
	if b, _ := os.ReadFile(existing); string(b) != "keep me\n" {
		t.Errorf("existing validated file was clobbered: %q", string(b))
	}
	if _, err := os.Stat(art.Path); err != nil {
		t.Errorf("candidate should remain after a refused promote: %v", err)
	}
}

// TestPromoteRefusesUnsafeIDStem: the validated filename is built from the
// extractor-written id, so an id whose stem is not one inert path segment is
// refused with nothing written. The tree walked is the test's whole temp
// directory — the knowledge root's parent — so a traversal that escaped the
// root would still be seen.
func TestPromoteRefusesUnsafeIDStem(t *testing.T) {
	cases := []struct{ name, id string }{
		{"newline", "loom-notify\nstate"},
		{"forged record", forgedID},
		{"control character", "loom-notify\x07state"},
		{"leading dash after prefix", "loom--notify"},
		{"leading dash", "-notify"},
		{"dot-dot after prefix", "loom-.."},
		{"dot-dot", ".."},
		{"slash", "loom-notify/state"},
		{"traversal", "loom-../../../escape"},
		{"backslash", `loom-notify\state`},
		{"empty stem", "loom-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, art := reviewtest.SeedCandidate(t)
			art.ID = tc.id
			before := treeFiles(t, filepath.Dir(root))

			dest, _, err := promoteNow(art)
			if err == nil {
				t.Fatalf("promote of id %q was not refused (dest %q)", tc.id, dest)
			}
			if strings.ContainsAny(err.Error(), "\n\x07/\\") {
				t.Errorf("refusal carries the forged bytes: %q", err)
			}
			if after := treeFiles(t, filepath.Dir(root)); !slices.Equal(before, after) {
				t.Errorf("refused promote changed the tree:\nbefore %q\nafter  %q", before, after)
			}
			if _, err := os.Stat(art.Path); err != nil {
				t.Errorf("candidate should remain after a refused promote: %v", err)
			}
		})
	}
}

// treeFiles lists every path under dir, in WalkDir's lexical order.
func treeFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		out = append(out, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRejectCandidate(t *testing.T) {
	root, art := reviewtest.SeedCandidate(t)

	dest, _, err := rejectNow(art)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	want := filepath.Join(root, "_candidates", "_rejected", "truths", "loom",
		"loom-notify-state-default-path--20260426-100856.md")
	if dest != want {
		t.Errorf("dest = %q, want %q", dest, want)
	}
	if _, err := os.Stat(art.Path); !os.IsNotExist(err) {
		t.Errorf("source still present after reject: %v", err)
	}
	// Rejected content is preserved verbatim.
	body, _ := os.ReadFile(dest)
	if string(body) != reviewtest.CandidateFixture {
		t.Errorf("rejected file content altered")
	}
	// _rejected/ is skipped by the loader, so the store now lists nothing.
	arts, err := knowledge.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 0 {
		t.Errorf("rejected candidate still surfaced in list: %+v", arts)
	}
}

func TestPromoteCandidateCommits(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)

	dest, warn, err := promoteNow(art)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if warn.NotCommitted != "" {
		t.Fatalf("promote in a git store did not commit: %s", warn.NotCommitted)
	}

	subject := reviewtest.Git(t, root, "log", "-1", "--format=%s")
	if !strings.Contains(subject, art.ID) || !strings.Contains(subject, art.Scope) {
		t.Errorf("commit subject %q does not name id %q and scope %q", subject, art.ID, art.Scope)
	}
	if st := reviewtest.Git(t, root, "status", "--porcelain", "--", dest, art.Path); st != "" {
		t.Errorf("touched paths still dirty after promote:\n%s", st)
	}
	// --no-renames: the gesture is a write plus a delete, and rename detection
	// would fold the pair into one R line.
	names := reviewtest.Git(t, root, "show", "--name-status", "--no-renames", "--format=", "HEAD")
	if !strings.Contains(names, "A\ttruths/loom/notify-state-default-path.md") {
		t.Errorf("commit does not add the promoted file:\n%s", names)
	}
	if !strings.Contains(names, "D\t_candidates/truths/loom/loom-notify-state-default-path--20260426-100856.md") {
		t.Errorf("commit does not delete the candidate:\n%s", names)
	}
}

// TestPromoteMovesTheFileBeforeTheCommit: the move is what takes the candidate
// out of the list, and it is ordered ahead of the record — the TUI reloads at
// the gesture and runs the commit off its update loop, so a reload that happens
// while git is still working has to already see the promotion.
func TestPromoteMovesTheFileBeforeTheCommit(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	head := reviewtest.Git(t, root, "rev-parse", "HEAD")

	dest, commit, leftover, err := promoteCandidate(art)
	if err != nil || leftover != "" {
		t.Fatalf("promote: err=%v leftover=%q", err, leftover)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("promoted file missing before the commit ran: %v", err)
	}
	if _, err := os.Stat(art.Path); !os.IsNotExist(err) {
		t.Errorf("candidate still present before the commit ran: %v", err)
	}
	arts, err := knowledge.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 1 || arts[0].Status != "validated" {
		t.Errorf("a reload before the commit does not report the promotion: %+v", arts)
	}
	if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved before the deferred commit ran: %s -> %s", head, now)
	}
	if warn := commit(); warn.NotCommitted != "" {
		t.Fatalf("the deferred commit did not record the promote: %s", warn.NotCommitted)
	}
	if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now == head {
		t.Error("HEAD did not move: the deferred commit left no record")
	}
}

// seedGitUntrackedCandidate seeds a git store whose candidate was never
// committed — the live store's shape, where the working tree is full of
// uncommitted candidates. An empty seed commit gives the gesture a HEAD without
// tracking anything.
func seedGitUntrackedCandidate(t *testing.T) (root string, art knowledge.Artifact) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root, art = reviewtest.SeedCandidate(t)
	reviewtest.Git(t, root, "init")
	reviewtest.Git(t, root, "config", "user.email", "test@example.com")
	reviewtest.Git(t, root, "config", "user.name", "loom test")
	reviewtest.Git(t, root, "commit", "--allow-empty", "-m", "seed store")
	return root, art
}

func TestPromoteUntrackedCandidateCommits(t *testing.T) {
	root, art := seedGitUntrackedCandidate(t)

	dest, warn, err := promoteNow(art)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if warn.NotCommitted != "" {
		t.Fatalf("promote of an untracked candidate did not commit: %s", warn.NotCommitted)
	}

	names := reviewtest.Git(t, root, "show", "--name-status", "--no-renames", "--format=", "HEAD")
	if !strings.Contains(names, "A\ttruths/loom/notify-state-default-path.md") {
		t.Errorf("commit does not add the promoted file:\n%s", names)
	}
	// The candidate was never tracked, so git has nothing to delete; keeping it
	// in the pathspec after its removal would be a fatal "did not match any
	// files" that sinks the whole commit.
	if strings.Contains(names, "D\t_candidates/") {
		t.Errorf("commit deletes a candidate that was never tracked:\n%s", names)
	}
	if st := reviewtest.Git(t, root, "status", "--porcelain", "--", dest); st != "" {
		t.Errorf("promoted file still dirty after promote:\n%s", st)
	}
}

// forgedID carries the shapes an extractor-written frontmatter id could smuggle
// into a commit subject or a log record: a line break, a control character, and
// the format characters that reorder a rendered record without appearing in it
// (a right-to-left override and a bidi isolate).
const forgedID = "loom-notify-state\ninjected: forged\x07\u202e\u2066"

func TestRejectCandidateCommits(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)

	dest, warn, err := rejectNow(art)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if warn.NotCommitted != "" {
		t.Fatalf("reject in a git store did not commit: %s", warn.NotCommitted)
	}
	subject := reviewtest.Git(t, root, "log", "-1", "--format=%s")
	if !strings.Contains(subject, art.ID) || !strings.Contains(subject, art.Scope) {
		t.Errorf("commit subject %q does not name id %q and scope %q", subject, art.ID, art.Scope)
	}
	// The record is the log.md entry plus the candidate's removal; the archive
	// rides along so the tuning corpus lives in history rather than as
	// untracked working-tree state.
	names := reviewtest.Git(t, root, "show", "--name-status", "--no-renames", "--format=", "HEAD")
	if !strings.Contains(names, "M\tlog.md") {
		t.Errorf("commit does not record the decision in log.md:\n%s", names)
	}
	if !strings.Contains(names, "D\t_candidates/truths/loom/loom-notify-state-default-path--20260426-100856.md") {
		t.Errorf("commit does not delete the candidate:\n%s", names)
	}
	if !strings.Contains(names, "A\t_candidates/_rejected/truths/loom/loom-notify-state-default-path--20260426-100856.md") {
		t.Errorf("commit does not add the archived file:\n%s", names)
	}
	entry := readLog(t, root)
	if !strings.Contains(entry, "reject "+art.ID+" | "+art.Scope+" | truth candidate "+filepath.Base(dest)+" archived") {
		t.Errorf("log.md entry does not name the rejected candidate:\n%s", entry)
	}
	if st := reviewtest.Git(t, root, "status", "--porcelain", "--", art.Path, dest, filepath.Join(root, "log.md")); st != "" {
		t.Errorf("recorded paths still dirty after reject:\n%s", st)
	}
}

// readLog returns the store's log.md.
func readLog(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "log.md"))
	if err != nil {
		t.Fatalf("log.md: %v", err)
	}
	return string(b)
}

// TestRejectArchivesTheFileBeforeTheCommit is promote's mirror: the archive move
// lands at the gesture, and the record follows.
func TestRejectArchivesTheFileBeforeTheCommit(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	head := reviewtest.Git(t, root, "rev-parse", "HEAD")

	dest, commit, err := rejectCandidate(art)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("archived file missing before the commit ran: %v", err)
	}
	if _, err := os.Stat(art.Path); !os.IsNotExist(err) {
		t.Errorf("candidate still present before the commit ran: %v", err)
	}
	if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved before the deferred commit ran: %s -> %s", head, now)
	}
	if warn := commit(); warn.NotCommitted != "" {
		t.Fatalf("the deferred commit did not record the reject: %s", warn.NotCommitted)
	}
	if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now == head {
		t.Error("HEAD did not move: the deferred commit left no record")
	}
}

// TestRejectCandidateIgnoredArchiveCommits holds the guarantee that lets the
// archive be in the pathspec at all: with _candidates/_rejected/ gitignored,
// `git add` over the archived file is a fatal "paths are ignored" that would
// sink the whole record, so commitKnowledge drops the ignored path and the
// log.md entry lands regardless.
func TestRejectCandidateIgnoredArchiveCommits(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("_candidates/_rejected/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reviewtest.Git(t, root, "add", "--", filepath.Join(root, ".gitignore"))
	reviewtest.Git(t, root, "commit", "-m", "ignore the archive")
	head := reviewtest.Git(t, root, "rev-parse", "HEAD")

	if _, warn, err := rejectNow(art); err != nil || warn.NotCommitted != "" {
		t.Fatalf("reject: err=%v warn=%q", err, warn.NotCommitted)
	}
	if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now == head {
		t.Error("HEAD did not move: the reject left no committed record")
	}
	names := reviewtest.Git(t, root, "show", "--name-status", "--no-renames", "--format=", "HEAD")
	if !strings.Contains(names, "M\tlog.md") {
		t.Errorf("commit does not record the decision in log.md:\n%s", names)
	}
	if strings.Contains(names, "_candidates/_rejected/") {
		t.Errorf("commit names the ignored archive:\n%s", names)
	}
	// A dropped path is otherwise invisible — the commit that lands looks like
	// any other — so knowledge-git.log names it.
	logged, err := os.ReadFile(filepath.Join(config.Home(), "knowledge-git.log"))
	if err != nil {
		t.Fatalf("knowledge-git.log: %v", err)
	}
	if !strings.Contains(string(logged), "dropping ignored path") || !strings.Contains(string(logged), "_candidates/_rejected/") {
		t.Errorf("log record does not name the dropped archive:\n%q", string(logged))
	}
}

// TestPromoteIgnoredDestinationDegrades is the other side of the drop: a
// promote declares nothing droppable, because the promoted file is the record.
// A store whose rules cover the validated tree has to fail loudly rather than
// commit the candidate's removal alone and report a clean promote, which would
// leave the promoted artifact nowhere in history.
func TestPromoteIgnoredDestinationDegrades(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("truths/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reviewtest.Git(t, root, "add", "--", filepath.Join(root, ".gitignore"))
	reviewtest.Git(t, root, "commit", "-m", "ignore the validated tree")
	head := reviewtest.Git(t, root, "rev-parse", "HEAD")

	if _, warn, err := promoteNow(art); err != nil || warn.NotCommitted == "" {
		t.Fatalf("promote of an ignored destination did not degrade: err=%v warn=%q", err, warn.NotCommitted)
	}
	if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved despite an ignored destination: %s -> %s", head, now)
	}
}

func TestRejectUntrackedCandidateCommits(t *testing.T) {
	root, art := seedGitUntrackedCandidate(t)

	if _, warn, err := rejectNow(art); err != nil || warn.NotCommitted != "" {
		t.Fatalf("reject: err=%v warn=%q", err, warn.NotCommitted)
	}
	names := reviewtest.Git(t, root, "show", "--name-status", "--no-renames", "--format=", "HEAD")
	if !strings.Contains(names, "A\tlog.md") {
		t.Errorf("commit does not record the decision in log.md:\n%s", names)
	}
	// The candidate was never tracked, so git has nothing to delete.
	if strings.Contains(names, "D\t_candidates/") {
		t.Errorf("commit deletes a candidate that was never tracked:\n%s", names)
	}
}

func TestRejectCandidateLeavesDirtUncommitted(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)

	// Pre-existing working-tree dirt of both kinds the live store carries.
	untracked := filepath.Join(root, "_candidates", "truths", "loom", "unrelated--20260101-000000.md")
	if err := os.WriteFile(untracked, []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	modified := filepath.Join(root, "README.md")
	if err := os.WriteFile(modified, []byte("seeded\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reviewtest.Git(t, root, "add", "--", modified)
	reviewtest.Git(t, root, "commit", "-m", "seed readme")
	if err := os.WriteFile(modified, []byte("seeded\nedited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// log.md is the exception: an entry whose own commit failed is still
	// pending, and a reject's file-granular pathspec folds it into its commit.
	pending := "\n## [2026-08-16] note 92118425 | loom | pending entry\n"
	if err := os.WriteFile(filepath.Join(root, "log.md"), []byte(reviewtest.LogFixture+pending), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, warn, err := rejectNow(art); err != nil || warn.NotCommitted != "" {
		t.Fatalf("reject: err=%v warn=%q", err, warn.NotCommitted)
	}

	names := reviewtest.Git(t, root, "show", "--name-status", "--no-renames", "--format=", "HEAD")
	if strings.Contains(names, "README.md") || strings.Contains(names, "unrelated--") {
		t.Errorf("commit absorbed pre-existing dirt:\n%s", names)
	}
	st := reviewtest.Git(t, root, "status", "--porcelain", "-uall")
	if !strings.Contains(st, "README.md") || !strings.Contains(st, "unrelated--") {
		t.Errorf("pre-existing dirt no longer dirty after reject:\n%s", st)
	}
	// The pending entry rode along, and log.md is clean afterwards.
	if !strings.Contains(reviewtest.Git(t, root, "show", "HEAD", "--", "log.md"), "note 92118425") {
		t.Error("commit did not absorb the pending log.md entry")
	}
	if strings.Contains(st, "log.md") {
		t.Errorf("log.md still dirty after reject:\n%s", st)
	}
}

// TestRejectLogEntryFieldsAreAllowListed: log.md is rendered markdown and the
// fields come from extractor-written frontmatter, so an unterminated HTML
// comment would hide every entry below it and an injected " | " would misstate
// the entry's own field boundaries.
func TestRejectLogEntryFieldsAreAllowListed(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	art.ID = "loom-notify <!-- hidden | forged <script>x</script> [link](u)"

	if _, warn, err := rejectNow(art); err != nil || warn.NotCommitted != "" {
		t.Fatalf("reject: err=%v warn=%q", err, warn.NotCommitted)
	}

	entry := rejectEntry(t, root)
	if strings.ContainsAny(entry, "<>()") {
		t.Errorf("entry retains markdown/HTML syntax:\n%q", entry)
	}
	// The only brackets left are the entry's own date.
	if strings.Count(entry, "[") != 1 || strings.Count(entry, "]") != 1 {
		t.Errorf("entry retains injected brackets:\n%q", entry)
	}
	if n := strings.Count(entry, " | "); n != 2 {
		t.Errorf("entry has %d field separators, want 2:\n%q", n, entry)
	}
	if !strings.Contains(entry, "?") {
		t.Errorf("substituted runes vanished instead of reading as odd:\n%q", entry)
	}
}

// TestRejectLogEntryLongIDKeepsTail: the bound is per-field, so a model-length
// id cannot truncate the scope, type and basename off the end of the entry.
func TestRejectLogEntryLongIDKeepsTail(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	art.ID = strings.Repeat("a", 400)

	dest, warn, err := rejectNow(art)
	if err != nil || warn.NotCommitted != "" {
		t.Fatalf("reject: err=%v warn=%q", err, warn.NotCommitted)
	}

	entry := rejectEntry(t, root)
	if !strings.Contains(entry, "| loom | truth candidate "+filepath.Base(dest)+" archived") {
		t.Errorf("entry lost its tail to a long id:\n%q", entry)
	}
	if n := len([]rune(entry)); n > store.MessageMax {
		t.Errorf("entry is %d runes, want at most %d:\n%q", n, store.MessageMax, entry)
	}
}

// TestRejectLogEntryKeepsBasenameSuffix: a basename is "<id>--<timestamp>.md",
// so it outgrows its bound exactly when the id is long — and the part a tail cut
// would take is the timestamp, the only thing that tells apart siblings that
// share one id.
func TestRejectLogEntryKeepsBasenameSuffix(t *testing.T) {
	longID := strings.Repeat("a", 90)
	first := knowledge.Artifact{
		ID:    longID,
		Scope: "loom",
		Type:  "truth",
		Path:  filepath.Join("_candidates", "truths", "loom", longID+"--20260426-100856.md"),
	}
	second := first
	second.Path = filepath.Join("_candidates", "truths", "loom", longID+"--20260426-113000.md")

	one, two := decisionLogEntry(rejectLogFormat, first), decisionLogEntry(rejectLogFormat, second)
	if !strings.Contains(one, "--20260426-100856.md archived") {
		t.Errorf("entry dropped the basename's timestamp suffix:\n%q", one)
	}
	if one == two {
		t.Errorf("siblings differing only in timestamp produced the same entry:\n%q", one)
	}
}

// TestRejectLogEntryBoundsFitTheLine composes an entry with every field at its
// bound: the fixed scaffolding plus the four bounds has to land inside
// store.MessageMax, or store.SanitizeRecord backstops the composed line by cutting
// the tail — the failure the per-field bounds exist to prevent.
func TestRejectLogEntryBoundsFitTheLine(t *testing.T) {
	entry := strings.TrimSpace(decisionLogEntry(rejectLogFormat, knowledge.Artifact{
		ID:    strings.Repeat("a", logFieldIDMax),
		Scope: strings.Repeat("b", logFieldScopeMax),
		Type:  strings.Repeat("c", logFieldTypeMax),
		Path:  strings.Repeat("d", logFieldBaseMax(rejectLogFormat)),
	}))
	if n := len([]rune(entry)); n != store.MessageMax {
		t.Errorf("worst-case entry is %d runes, want exactly %d:\n%q", n, store.MessageMax, entry)
	}
	if !strings.HasSuffix(entry, " archived") {
		t.Errorf("worst-case entry was cut by the backstop:\n%q", entry)
	}
}

// rejectEntry returns the single "## [" entry the reject appended to log.md.
func rejectEntry(t *testing.T, root string) string {
	t.Helper()
	for _, line := range strings.Split(readLog(t, root), "\n") {
		if strings.HasPrefix(line, "## [") {
			return line
		}
	}
	t.Fatal("log.md carries no entry")
	return ""
}

// TestRejectLogEntryIsOneEntry pins the log.md record against forgery: the id
// comes from extractor-written frontmatter, and a newline in it would append a
// second entry to the store's own history.
func TestRejectLogEntryIsOneEntry(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	art.ID = forgedID

	if _, warn, err := rejectNow(art); err != nil || warn.NotCommitted != "" {
		t.Fatalf("reject: err=%v warn=%q", err, warn.NotCommitted)
	}

	logged := readLog(t, root)
	// Counted by line start: the seeded header names the entry format inline.
	entries := 0
	for _, line := range strings.Split(logged, "\n") {
		if strings.HasPrefix(line, "## [") {
			entries++
		}
	}
	if entries != 1 {
		t.Errorf("expected 1 log.md entry, got %d:\n%q", entries, logged)
	}
	if strings.Contains(logged, "\x07") {
		t.Errorf("log.md entry retains a control character:\n%q", logged)
	}
	if strings.ContainsAny(logged, "\u202e\u2066") {
		t.Errorf("log.md entry retains a bidi format character:\n%q", logged)
	}
}

// TestRejectMissingLogDegrades: log.md is bootstrapped at store init, so a TUI
// pointed at a root without one must report the missing record rather than
// write a log.md into existence.
func TestRejectMissingLogDegrades(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	reviewtest.Git(t, root, "rm", "-q", "--", filepath.Join(root, "log.md"))
	reviewtest.Git(t, root, "commit", "-m", "drop log")

	dest, warn, err := rejectNow(art)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if warn.NotCommitted == "" {
		t.Fatal("expected a degraded reject, got a clean record")
	}
	// The archive move still stands.
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("archived file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "log.md")); !os.IsNotExist(err) {
		t.Errorf("reject bootstrapped a log.md: %v", err)
	}
	logged, err := os.ReadFile(filepath.Join(config.Home(), "knowledge-git.log"))
	if err != nil {
		t.Fatalf("knowledge-git.log: %v", err)
	}
	if !strings.Contains(string(logged), "log.md") || !strings.Contains(string(logged), art.ID) {
		t.Errorf("log record does not carry the reason and the gesture:\n%q", string(logged))
	}
}

// TestRejectDeferredCommitCarriesTheGesturesReason: a closure that failed after
// the archive move composes its own reason onto the store's outcome, and that
// outcome only exists once the deferred commit runs — so the reason has to
// travel with the commit rather than be read at the gesture.
func TestRejectDeferredCommitCarriesTheGesturesReason(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	reviewtest.Git(t, root, "rm", "-q", "--", filepath.Join(root, "log.md"))
	reviewtest.Git(t, root, "commit", "-m", "drop log")

	dest, commit, err := rejectCandidate(art)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("archived file missing before the commit ran: %v", err)
	}
	warn := commit()
	if warn.NotCommitted == "" {
		t.Fatal("the deferred commit dropped the gesture's own reason")
	}
	if !strings.Contains(warn.NotCommitted, "log.md") {
		t.Errorf("reason %q does not name the record that could not be written", warn.NotCommitted)
	}
}

// TestRejectCommitFailureKeepsArchive: the archive is in the pathspec now, so a
// failed commit has to degrade like every other knowledge-store commit failure
// — the file stays archived, log.md keeps the entry, and neither is rolled back
// to buy a tidy history. The commit is failed by a stale lock on the branch ref,
// which git refuses at the commit while leaving the `git add` before it alone;
// the store pins hooks off, so the pre-commit hook cannot force this. The lock
// path is the loose-files ref backend's, so the fixture pins that backend rather
// than inheriting the host's default.
func TestRejectCommitFailureKeepsArchive(t *testing.T) {
	reviewtest.RequireRefFormatFiles(t)
	root, art := reviewtest.SeedGitCandidate(t, "--ref-format=files")
	head := reviewtest.Git(t, root, "rev-parse", "HEAD")
	branch := reviewtest.Git(t, root, "symbolic-ref", "--short", "HEAD")
	if err := os.WriteFile(filepath.Join(root, ".git", "refs", "heads", branch+".lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	dest, warn, err := rejectNow(art)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if warn.NotCommitted == "" {
		t.Fatal("expected a degraded reject, got a clean record")
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("archived file missing after a failed commit: %v", err)
	}
	if _, err := os.Stat(art.Path); !os.IsNotExist(err) {
		t.Errorf("archive move rolled back after a failed commit: %v", err)
	}
	if !strings.Contains(readLog(t, root), art.ID) {
		t.Errorf("log.md does not record the reject after a failed commit:\n%s", readLog(t, root))
	}
	if now := reviewtest.Git(t, root, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved despite a failed commit: %s -> %s", head, now)
	}
	logged, err := os.ReadFile(filepath.Join(config.Home(), "knowledge-git.log"))
	if err != nil {
		t.Fatalf("knowledge-git.log: %v", err)
	}
	// Naming the commit step pins which failure degraded the gesture — the
	// commit, not the add; the archive's place in the pathspec is
	// TestRejectCandidateCommits'.
	if !strings.Contains(string(logged), art.ID) || !strings.Contains(string(logged), "git commit") {
		t.Errorf("log record does not name the gesture and the failed commit:\n%q", string(logged))
	}
}

// TestPromoteWithAnUnremovableCandidateStillLands: the promoted file is written
// and committed before the candidate is dropped, so a failure at the removal is
// a gesture that landed with a candidate left behind — not "promote failed",
// which would leave the next attempt refused for a destination that is now
// there, and not a commit failure, since the commit landed. The leftover is
// reported on its own, and the store's own outcome — here an unpublished commit,
// the seeded store having no upstream — is the commit's, untouched by it.
func TestPromoteWithAnUnremovableCandidateStillLands(t *testing.T) {
	root, art := reviewtest.SeedGitCandidate(t)
	reviewtest.LockCandidateDir(t, art)

	dest, commit, leftover, err := promoteCandidate(art)

	if err != nil {
		t.Fatalf("promote reported a failure for a gesture that landed: %v", err)
	}
	if dest == "" {
		t.Fatal("promote returned no destination for a file it wrote")
	}
	if leftover == "" {
		t.Error("promote did not report the candidate it left behind")
	}
	warn := commit()
	if warn.NotCommitted != "" {
		t.Errorf("the leftover candidate was reported as a commit failure: %q", warn.NotCommitted)
	}
	if warn.NotPushed == "" {
		t.Error("promote dropped the store's own outcome: the commit that landed is unpushed")
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("promoted file missing: %v", err)
	}
	if _, err := os.Stat(art.Path); err != nil {
		t.Errorf("the candidate reported as left behind is not there: %v", err)
	}
	if names := reviewtest.Git(t, root, "show", "--name-status", "--format=", "HEAD"); !strings.Contains(names, "A\ttruths/loom/notify-state-default-path.md") {
		t.Errorf("the write that landed was not committed:\n%s", names)
	}
}

// TestUniversalFrontmatterKeepsOneOfEach: a promoted file carries exactly one
// id:, one scope: and one promoted_from:, whatever duplicates the source had,
// and a source with no id: or scope: still gets them. A source with no complete
// frontmatter block is an error, not a pass-through.
func TestUniversalFrontmatterKeepsOneOfEach(t *testing.T) {
	in := "---\nid: loom-x\nscope: loom\npromoted_from: old\nscope: loom\nid: loom-x\n---\n\nscope: loom stays in prose\n"
	want := "---\nid: universal-x\nscope: universal\npromoted_from: loom\nrelated:\n  - loom/x.md\n---\n\nscope: loom stays in prose\n"
	if got, err := universalFrontmatter(in, "loom", "x.md"); err != nil || got != want {
		t.Errorf("universalFrontmatter =\n%q, %v\nwant\n%q", got, err, want)
	}
	bare := "---\ntitle: t\n---\nbody\n"
	if got, err := universalFrontmatter(bare, "loom", "x.md"); err != nil ||
		got != "---\ntitle: t\nid: universal-x\nscope: universal\npromoted_from: loom\nrelated:\n  - loom/x.md\n---\nbody\n" {
		t.Errorf("universalFrontmatter without id: or scope: =\n%q, %v", got, err)
	}
	for _, body := range []string{"body only\n", "---\nid: x\nscope: loom\nbody\n"} {
		if got, err := universalFrontmatter(body, "loom", "x.md"); err == nil {
			t.Errorf("universalFrontmatter(%q) = %q, want an error", body, got)
		}
	}
}

// TestUniversalFrontmatterLinksSource: the project truth is appended to
// whatever related: the source already carries, in the form it carries it, and
// sub-fields of other keys pass through. A bare entry names a sibling of the
// project truth, so it is scoped to the project once the file sits in
// universal/; an entry that already carries a scope is left alone.
func TestUniversalFrontmatterLinksSource(t *testing.T) {
	const head = "---\nid: loom-x\nscope: loom\n"
	const out = "---\nid: universal-x\nscope: universal\npromoted_from: loom\n"
	const tail = "verified_at: 2026-01-01\n---\nbody\n"
	cases := map[string]struct{ in, want string }{
		"block list": {
			head + "related:\n  - a.md\n  - forge/b.md\n" + tail,
			out + "related:\n  - loom/a.md\n  - forge/b.md\n  - loom/x.md\n" + tail,
		},
		"block list at column zero": {
			head + "related:\n- a.md\n" + tail,
			out + "related:\n- loom/a.md\n- loom/x.md\n" + tail,
		},
		"block list closing the frontmatter": {
			head + "related:\n  - a.md\n---\nbody\n",
			out + "related:\n  - loom/a.md\n  - loom/x.md\n---\nbody\n",
		},
		"block list quoted and commented": {
			head + "related:\n  -  \"a.md\" # sibling\n  - 'forge/b.md'\n  # aside\n" + tail,
			out + "related:\n  -  \"loom/a.md\" # sibling\n  - 'forge/b.md'\n  # aside\n  - loom/x.md\n" + tail,
		},
		"block list tab-separated comment holding a slash": {
			head + "related:\n  - a.md\t# see docs/schema.md\n" + tail,
			out + "related:\n  - loom/a.md\t# see docs/schema.md\n  - loom/x.md\n" + tail,
		},
		"empty key": {
			head + "related:\n" + tail,
			out + "related:\n  - loom/x.md\n" + tail,
		},
		"null": {
			head + "related: ~\n" + tail,
			out + "related:\n  - loom/x.md\n" + tail,
		},
		"empty flow list": {
			head + "related: []\n" + tail,
			out + "related: [loom/x.md]\n" + tail,
		},
		"flow list": {
			head + "related: [a.md,forge/b.md]\n" + tail,
			out + "related: [loom/a.md, forge/b.md, loom/x.md]\n" + tail,
		},
		"scalar": {
			head + "related: a.md\n" + tail,
			out + "related:\n  - loom/a.md\n  - loom/x.md\n" + tail,
		},
		"scoped scalar": {
			head + "related: forge/b.md\n" + tail,
			out + "related:\n  - forge/b.md\n  - loom/x.md\n" + tail,
		},
		"none": {
			head + "evidence:\n  - path: internal/x.go\nverified_at: 2026-01-01\n---\nbody\n",
			out + "evidence:\n  - path: internal/x.go\nverified_at: 2026-01-01\nrelated:\n  - loom/x.md\n---\nbody\n",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got, err := universalFrontmatter(c.in, "loom", "x.md"); err != nil || got != c.want {
				t.Errorf("universalFrontmatter =\n%q, %v\nwant\n%q", got, err, c.want)
			}
		})
	}
}
