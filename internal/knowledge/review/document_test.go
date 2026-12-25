package review

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"loom/internal/knowledge/reviewtest"
)

// TestBusyReviewSaysNothingOfTheItem: a review that never got the lock never read
// the store, so its item is null for a candidate that is still there. The wait
// runs on a fake clock.
func TestBusyReviewSaysNothingOfTheItem(t *testing.T) {
	root, a := reviewtest.SeedGitCandidate(t)
	req := Request{Action: ActionReject, Ref: refOf(root, a.Path), Revision: a.Revision()}
	holder, err := Open(0)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		doc, err := Do(req)
		if err == nil || doc.State != StateRefused || doc.Reason.Code != CodeBusy {
			t.Fatalf("review under a held lock = %+v, %v; want it busy", doc, err)
		}
		if doc.Item != nil || doc.Record != nil {
			t.Errorf("item = %+v record = %+v, want neither", doc.Item, doc.Record)
		}
		if waited := time.Since(start); waited < LockWait {
			t.Errorf("gave up after %s, want %s", waited, LockWait)
		}
	})
	if err := Unchanged(a); err != nil {
		t.Errorf("the candidate did not stay: %v", err)
	}
	holder.Close()
	if doc, err := Do(req); err != nil || doc.Item == nil || doc.Item.State != "rejected" {
		t.Errorf("the same request once the lock is free = %+v, %v; want it done", doc, err)
	}
}

// TestNullItemOutcomes: the outcomes that leave item null, as
// docs/knowledge-review.md lists them, and one that reads no tickets but still
// has the item.
func TestNullItemOutcomes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	root, a, tk := seedFiling(t)
	req := Request{Action: ActionFile, Ref: refOf(root, a.Path), Revision: a.Revision(), Check: "any", Create: true}
	answer := func(name, state, code string, null bool) *ReviewDocument {
		t.Helper()
		doc, err := Do(req)
		if err == nil || doc.State != state || doc.Reason.Code != code || (doc.Item == nil) != null {
			t.Errorf("%s: %+v (item %+v), %v; want %s/%s with a null item: %v", name, doc, doc.Item, err, state, code, null)
		}
		return doc
	}

	tk.UseHosted(t, "http://127.0.0.1:1", "")
	answer("tk unreachable", StateUnavailable, CodeTicketsUnavailable, false)
	tk.UseLocal(t)

	if err := os.Chmod(a.Path, 0); err != nil {
		t.Fatal(err)
	}
	answer("unreadable item", StateUnavailable, CodeItemUnreadable, true)
	if err := os.Chmod(a.Path, 0o644); err != nil {
		t.Fatal(err)
	}

	scope := filepath.Dir(a.Path)
	if err := os.Chmod(scope, 0); err != nil {
		t.Fatal(err)
	}
	answer("unreadable directory", StateNotFound, CodeNotFound, true)
	if doc, err := Show(req.Ref); err == nil || doc.State != StateNotFound || doc.Complete {
		t.Errorf("show under an unreadable directory = %+v, %v; want not_found, incomplete", doc, err)
	}
	if err := os.Chmod(scope, 0o755); err != nil {
		t.Fatal(err)
	}

	// Removed while tk runs: the ticket exists and there is nothing to archive.
	real := os.Getenv("PATH")
	shim := t.TempDir()
	script := "#!/bin/sh\nrm -f \"$CANDIDATE\"\nPATH=\"$REAL_PATH\" exec tk \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "tk"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CANDIDATE", a.Path)
	t.Setenv("REAL_PATH", real)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+real)
	req.Check = mustCheck(t, a).Token
	if doc := answer("removed during the filing", StatePartial, CodeNotArchived, true); doc.Ticket == nil {
		t.Error("the partial answer names no ticket")
	}
	answer("gone", StateNotFound, CodeNotFound, true)

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_KNOWLEDGE_ROOT", file)
	answer("store that is a file", StateUnavailable, CodeStoreUnreadable, true)
	t.Setenv("LOOM_KNOWLEDGE_ROOT", file+"-absent")
	answer("missing store", StateUnavailable, CodeStoreMissing, true)
}
