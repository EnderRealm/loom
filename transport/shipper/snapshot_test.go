package shipper

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/transport/internal/source"
	"loom/transport/internal/staging"
)

type stubSnapshotAdapter struct {
	records []source.SnapshotRecord
}

func (stubSnapshotAdapter) Agent() string { return source.CursorAgent }

func (stubSnapshotAdapter) List() ([]source.Session, error) { return nil, nil }

func (s stubSnapshotAdapter) ReadSnapshot(source.Session) ([]source.SnapshotRecord, error) {
	return s.records, nil
}

// stageSnapshot calls WriteIdentity every tick even when the snapshot delta
// is empty; unchanged identity must not touch staging.
func TestSnapshotIdleTickSkipsUnchangedIdentity(t *testing.T) {
	t.Setenv("LOOM_HOME", t.TempDir())

	records := []source.SnapshotRecord{{
		Format: source.CursorStoreFormat, Kind: "blobs", Key: "k", ValueType: "blob", Value: []byte("v"),
	}}
	ad := stubSnapshotAdapter{records: records}
	s := source.Session{
		Project: "proj", SessionID: "sess", Cwd: "/Users/steve/code/loom",
	}
	gitCache := map[string]string{"/Users/steve/code/loom": "git@github.com:EnderRealm/loom.git"}

	if n, err := stageSnapshot(ad, s, gitCache); err != nil || n == 0 {
		t.Fatalf("first capture: n=%d err=%v", n, err)
	}
	meta := filepath.Join(staging.Dir(), source.CursorAgent, "proj", "sess.meta.json")
	info, err := os.Stat(meta)
	if err != nil {
		t.Fatal(err)
	}
	firstMod := info.ModTime()

	time.Sleep(20 * time.Millisecond)

	if n, err := stageSnapshot(ad, s, gitCache); err != nil || n != 0 {
		t.Fatalf("idle tick: n=%d err=%v", n, err)
	}
	info, err = os.Stat(meta)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(firstMod) {
		t.Fatalf("meta mtime changed on idle tick: %v -> %v", firstMod, info.ModTime())
	}
	stagingRoot := staging.Dir()
	var tmpFound bool
	err = filepath.Walk(stagingRoot, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return nil
		}
		if filepath.Ext(path) == ".tmp" || filepath.Base(path) == ".snapshot-interrupted" {
			tmpFound = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if tmpFound {
		t.Fatal("idle tick left a temp file under staging")
	}
}

const (
	idleParent = "33333333-3333-4333-8333-333333333333"
	idleChild  = "44444444-4444-4444-8444-444444444444"
)

// cursorStore lays out a Cursor CLI store the way Cursor leaves it on exit:
// WAL mode with the writer closed, so no -wal or -shm remains. A subagent
// has no meta.json and resolves its cwd through its parent's.
func cursorStore(t *testing.T, home, sid, parent string) string {
	t.Helper()
	dir := filepath.Join(home, ".cursor", "chats", "workspace-hash", sid)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{"agentId": sid}
	if parent != "" {
		meta["subagentInfo"] = map[string]string{"parentAgentId": parent, "rootParentAgentId": parent, "typeName": "generalPurpose", "toolCallId": "dispatch-id"}
	} else {
		body, _ := json.Marshal(map[string]any{"schemaVersion": 1, "cwd": filepath.Join(home, "project")})
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body, _ := json.Marshal(meta)
	db := cursorWriter(t, filepath.Join(dir, "store.db"))
	for _, stmt := range []string{
		"PRAGMA journal_mode=WAL", "PRAGMA user_version=1",
		"CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB)",
		"CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO meta VALUES ('0', ?)", hex.EncodeToString(body)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func cursorWriter(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func cursorSourceAdapter(t *testing.T) source.Adapter {
	t.Helper()
	for _, ad := range source.Adapters() {
		if ad.Agent() == source.CursorAgent {
			return ad
		}
	}
	t.Fatal("Cursor adapter not registered")
	return nil
}

func cursorTick(t *testing.T, ad source.Adapter, captured, failed int) {
	t.Helper()
	var counts tickCounts
	captureAdapters(&counts, []source.Adapter{ad})
	if counts.captured != captured || counts.captureFailed != failed {
		t.Fatalf("captured=%d capture-failed=%d, want %d and %d", counts.captured, counts.captureFailed, captured, failed)
	}
}

func cursorJournal(t *testing.T, ad source.Adapter, sid string) []source.SnapshotRecord {
	t.Helper()
	sessions, err := ad.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.SessionID != sid {
			continue
		}
		data, err := os.ReadFile(staging.Path(source.CursorAgent, s.Project, s.ParentID(), s.SessionID))
		if err != nil {
			t.Fatal(err)
		}
		var records []source.SnapshotRecord
		for _, line := range bytes.Split(bytes.TrimSpace(data), []byte{'\n'}) {
			var r source.SnapshotRecord
			if err := json.Unmarshal(line, &r); err != nil {
				t.Fatal(err)
			}
			records = append(records, r)
		}
		return records
	}
	t.Fatalf("session %s not listed", sid)
	return nil
}

type fileState struct {
	size  int64
	mtime int64
}

func statTree(t *testing.T, root string) map[string]fileState {
	t.Helper()
	files := map[string]fileState{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		files[path] = fileState{size: info.Size(), mtime: info.ModTime().UnixNano()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A read-only SQLite open of a WAL store still creates, truncates and
// writes its -shm, so an idle tick must not open an unchanged store at all —
// including a parent opened only to resolve a subagent's cwd.
func TestCursorIdleTickWritesNothingUnderChats(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", t.TempDir())
	cursorStore(t, home, idleParent, "")
	cursorStore(t, home, idleChild, idleParent)
	ad := cursorSourceAdapter(t)

	cursorTick(t, ad, 2, 0)
	chats := filepath.Join(home, ".cursor", "chats")
	before := statTree(t, chats)
	time.Sleep(50 * time.Millisecond)
	cursorTick(t, ad, 0, 0)
	after := statTree(t, chats)
	for path, was := range before {
		if now, ok := after[path]; !ok || now != was {
			t.Errorf("%s changed on idle tick: %+v -> %+v (present=%v)", path, was, now, ok)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("%s created on idle tick", path)
		}
	}
}

func TestCursorChangedStoreIsCapturedNextTick(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", t.TempDir())
	dir := cursorStore(t, home, idleParent, "")
	history := filepath.Join(dir, "prompt_history.json")
	if err := os.WriteFile(history, []byte(`["one"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	ad := cursorSourceAdapter(t)
	cursorTick(t, ad, 1, 0)
	cursorTick(t, ad, 0, 0)

	// Cursor running: the writer stays open, so the commit lives in -wal.
	db := cursorWriter(t, filepath.Join(dir, "store.db"))
	if _, err := db.Exec("INSERT INTO blobs VALUES ('turn', ?)", []byte("new turn")); err != nil {
		t.Fatal(err)
	}
	cursorTick(t, ad, 1, 0)
	records := cursorJournal(t, ad, idleParent)
	last := records[len(records)-1]
	if last.Kind != "blobs" || last.Key != "turn" || string(last.Value) != "new turn" {
		t.Fatalf("new blob not captured: %+v", last)
	}

	if err := os.WriteFile(history, []byte(`["one","two"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	cursorTick(t, ad, 1, 0)
	records = cursorJournal(t, ad, idleParent)
	last = records[len(records)-1]
	if last.Kind != "file" || last.Key != "prompt_history.json" || string(last.Value) != `["one","two"]` {
		t.Fatalf("prompt history change not captured: %+v", last)
	}
}

// countingAdapter counts the sessions whose contents were read.
type countingAdapter struct {
	source.SnapshotAdapter
	reads int
}

func (a *countingAdapter) ReadSnapshot(s source.Session) ([]source.SnapshotRecord, error) {
	a.reads++
	return a.SnapshotAdapter.ReadSnapshot(s)
}

// uncaptured takes the reading loom status takes. It consults nothing the
// capture pass holds in memory, so it reads as a fresh process would.
func uncaptured(t *testing.T, ad source.Adapter) (int, int64) {
	t.Helper()
	buckets, err := countUncapturedAdapter(ad)
	if err != nil {
		t.Fatal(err)
	}
	return sumSessions(buckets), sumBytes(buckets)
}

// spoilJournal overwrites a staged journal under the size and mtime it had, so
// that only a reader of its contents can tell.
func spoilJournal(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, int(info.Size())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// Reading every store and decoding every staged journal took loom status
// --json past the status page's limit, so a session the capture pass has
// covered must be told from stat alone.
func TestUncapturedReadsNoUnchangedCursorSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", t.TempDir())
	cursorStore(t, home, idleParent, "")
	cursorStore(t, home, idleChild, idleParent)
	ad := &countingAdapter{SnapshotAdapter: cursorSourceAdapter(t).(source.SnapshotAdapter)}
	cursorTick(t, ad, 2, 0)
	entries, err := staging.List(source.CursorAgent)
	if err != nil || len(entries) != 2 {
		t.Fatalf("staged %d transcripts, want 2: %v", len(entries), err)
	}

	ad.reads = 0
	if n, b := uncaptured(t, ad); n != 0 || b != 0 {
		t.Errorf("uncaptured = %d sessions, %d bytes, want none", n, b)
	}
	if ad.reads != 0 {
		t.Errorf("read the contents of %d unchanged stores, want 0", ad.reads)
	}
	for _, e := range entries {
		spoilJournal(t, e.Path)
	}
	if _, err := countUncapturedAdapter(ad); err != nil {
		t.Errorf("decoded the journal of an unchanged session: %v", err)
	}
}

// A capture record vouches only for the store and journal it was taken over.
// Anything else is counted by the full comparison.
func TestUncapturedComparesWhatTheCaptureRecordDoesNotCover(t *testing.T) {
	store := func(t *testing.T, dir, _ string) {
		db := cursorWriter(t, filepath.Join(dir, "store.db"))
		if _, err := db.Exec("INSERT INTO blobs VALUES ('turn', ?)", []byte("new turn")); err != nil {
			t.Fatal(err)
		}
	}
	record := func(journal string) string { return strings.TrimSuffix(journal, ".jsonl") + ".capture.json" }
	for _, tc := range []struct {
		name    string
		change  func(t *testing.T, dir, journal string)
		pending bool
	}{
		{"store changed", store, true},
		{"prompt history added", func(t *testing.T, dir, _ string) {
			writeFile(t, filepath.Join(dir, "prompt_history.json"), `["one"]`)
		}, true},
		{"journal gone", func(t *testing.T, _, journal string) {
			if err := os.Remove(journal); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"record missing", func(t *testing.T, _, journal string) {
			if err := os.Remove(record(journal)); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"record malformed", func(t *testing.T, _, journal string) {
			writeFile(t, record(journal), "{")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("LOOM_HOME", t.TempDir())
			dir := cursorStore(t, home, idleParent, "")
			ad := &countingAdapter{SnapshotAdapter: cursorSourceAdapter(t).(source.SnapshotAdapter)}
			cursorTick(t, ad, 1, 0)
			sessions, err := ad.List()
			if err != nil || len(sessions) != 1 {
				t.Fatalf("listed %d sessions, want 1: %v", len(sessions), err)
			}
			s := sessions[0]
			journal := staging.Path(source.CursorAgent, s.Project, "", s.SessionID)
			tc.change(t, dir, journal)

			records, err := ad.SnapshotAdapter.ReadSnapshot(s)
			if err != nil {
				t.Fatal(err)
			}
			want, err := staging.SnapshotPending(journal, records)
			if err != nil {
				t.Fatal(err)
			}
			if (want > 0) != tc.pending {
				t.Fatalf("full comparison found %d bytes pending", want)
			}
			ad.reads = 0
			before := statTree(t, staging.Dir())
			if _, b := uncaptured(t, ad); b != want {
				t.Errorf("uncaptured bytes = %d, want %d", b, want)
			}
			if ad.reads != 1 {
				t.Errorf("read the store %d times, want 1", ad.reads)
			}
			if after := statTree(t, staging.Dir()); !maps.Equal(before, after) {
				t.Errorf("the reading wrote to staging: %v -> %v", before, after)
			}
		})
	}
}

// The record only spares loom status a read, so failing to write it must not
// fail the capture, and must not be remembered as done either.
func TestCaptureRecordFailureIsRetriedNextTick(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", t.TempDir())
	cursorStore(t, home, idleParent, "")
	ad := &countingAdapter{SnapshotAdapter: cursorSourceAdapter(t).(source.SnapshotAdapter)}
	sessions, err := ad.List()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("listed %d sessions, want 1: %v", len(sessions), err)
	}
	journal := staging.Path(source.CursorAgent, sessions[0].Project, "", idleParent)
	// A directory where the record belongs fails its rename alone.
	blocker := strings.TrimSuffix(journal, ".jsonl") + ".capture.json"
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	cursorTick(t, ad, 1, 0)
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	cursorTick(t, ad, 0, 0)
	ad.reads = 0
	if n, _ := uncaptured(t, ad); n != 0 || ad.reads != 0 {
		t.Fatalf("after the retry: uncaptured = %d sessions, %d stores read, want none", n, ad.reads)
	}
}

func TestCursorFailedStageIsRetriedNextTick(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", t.TempDir())
	cursorStore(t, home, idleParent, "")
	ad := cursorSourceAdapter(t)

	// A file where the agent's staging directory belongs fails the stage
	// without touching the source.
	blocker := filepath.Join(staging.Dir(), source.CursorAgent)
	if err := os.MkdirAll(staging.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cursorTick(t, ad, 0, 1)
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	cursorTick(t, ad, 1, 0)
	if records := cursorJournal(t, ad, idleParent); len(records) == 0 {
		t.Fatal("retried stage wrote no records")
	}
}
