// Package store persists summary.SessionSummary into a SQLite database for
// cross-session pattern analysis (bottleneck detection, error rates, learnings).
package summaries

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"loom/internal/parse/summary"
)

// ErrSchemaOutdated is returned by Open when the database is older than this
// binary: the on-disk schema version is below schemaVersion. The summary DB is
// permanently disposable; the caller (summarize CLI) handles this by surfacing
// the `--rebuild` flag, which drops and rebuilds from ~/.loom/received/.
var ErrSchemaOutdated = errors.New("summary db schema is outdated")

// ErrSchemaTooNew is the mirror case: the database is newer than this binary,
// its schema version above schemaVersion. Without this guard an old binary
// stamps its own lower version over the marker and then folds old-shaped data
// into a newer DB — the tables it doesn't know about simply stop being
// written, and nothing surfaces the gap. The remedy is updating loom, never
// `--rebuild`: the database isn't corrupt, only unreadable by this binary, and
// a rebuild would discard it.
var ErrSchemaTooNew = errors.New("summary db schema is newer than this binary")

// Store is a thin wrapper over a SQLite database.
type Store struct {
	db *sql.DB
	// folds is what this handle has folded, or found current, by source path.
	// It lives on the Store because a fold is only known to have happened to
	// this database: a rebuild's fresh Store has to start without it.
	folds sync.Map
}

// foldStamp is a source file's size and effective mtime at its last fold, or
// when its row was last found current; folded tells the two apart.
type foldStamp struct {
	size   int64
	mtime  time.Time
	folded bool
}

// busyTimeout is how long Open and the writes that follow it wait for another
// connection's lock before returning SQLITE_BUSY.
const busyTimeout = 5 * time.Second

// Open opens (and migrates) the SQLite database at path. The file is created
// if it doesn't exist. Concurrent writers from the same process share one
// *Store; cross-process writers should still avoid stepping on each other.
func Open(path string) (*Store, error) {
	// A file: URI reads '#' and '?' as fragment and query delimiters, so a
	// path carrying either would be cut short and the database opened
	// somewhere else; the escaped form is decoded by SQLite's URI parser.
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)" +
		"&_pragma=busy_timeout(" + strconv.FormatInt(busyTimeout.Milliseconds(), 10) + ")"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := connect(db, busyTimeout); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// connect makes db's connection, which runs the DSN's pragmas, and retries for
// up to timeout while another connection holds the lock. busy_timeout does not
// cover the switch of a new database into WAL: SQLite reads the header and then
// upgrades that read to a write, and an upgrade that finds another writer
// returns SQLITE_BUSY without calling the busy handler. Two first opens at once
// meet there.
func connect(db *sql.DB, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := db.Ping()
		var se *sqlite.Error
		// The low byte is the primary code; the rest says which kind of busy.
		if !errors.As(err, &se) || se.Code()&0xff != sqlite3.SQLITE_BUSY || time.Now().After(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readOnlyDSN is the DSN the package's readers open path with. The path is
// escaped as Open's is; unescaped, a '#' or '?' would also drop mode=ro and
// open a writable database at the truncated prefix.
func readOnlyDSN(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=ro&_pragma=busy_timeout(2000)"
}

func (s *Store) Close() error { return s.db.Close() }

// DB exposes the underlying *sql.DB so tools can run ad-hoc queries without
// going through this package. Read-only callers only — schema is owned here.
func (s *Store) DB() *sql.DB { return s.db }

func migrate(db *sql.DB) error {
	// schema_meta may not exist on a fresh DB; create it before reading version
	// so the version check is uniform across fresh/existing databases.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("create schema_meta: %w", err)
	}
	var current int
	row := db.QueryRow(`SELECT value FROM schema_meta WHERE key = 'schema_version'`)
	var v sql.NullString
	if err := row.Scan(&v); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read schema version: %w", err)
	}
	if v.Valid {
		n, err := strconv.Atoi(v.String)
		if err != nil {
			return fmt.Errorf("parse schema version: %w", err)
		}
		current = n
	}
	if current != 0 && current < schemaVersion {
		return fmt.Errorf("%w: on disk %d, want %d", ErrSchemaOutdated, current, schemaVersion)
	}
	// Must precede both the schema apply and the marker write below: on a
	// too-new DB neither may run, or this binary silently downgrades the
	// marker and keeps writing old-shaped data.
	if current > schemaVersion {
		// Shaped like the outdated wrap above; the remedy belongs to the
		// caller, which is the layer that already owns the --rebuild hint for
		// the sibling case.
		return fmt.Errorf("%w: on disk %d, this binary writes %d", ErrSchemaTooNew, current, schemaVersion)
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	if err := addRunsRootTranscript(db); err != nil {
		return err
	}
	_, err := db.Exec(
		`INSERT OR REPLACE INTO schema_meta(key, value) VALUES (?, ?)`,
		"schema_version", strconv.Itoa(schemaVersion),
	)
	return err
}

// addRunsRootTranscript adds runs.root_transcript to a v12 database created
// before the column existed; CREATE TABLE IF NOT EXISTS leaves such a table
// as it was. See schemaSQL for why this is not a version bump.
func addRunsRootTranscript(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('runs') WHERE name = 'root_transcript'`).Scan(&n); err != nil {
		return fmt.Errorf("inspect runs: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE runs ADD COLUMN root_transcript TEXT`); err != nil {
		return fmt.Errorf("add runs.root_transcript: %w", err)
	}
	return nil
}

// lastSweepKey is the schema_meta row holding when the summarizer last
// completed a sweep, RFC3339Nano UTC. A reader compares it against the
// sweep cadence to tell a live summary DB from one nothing is folding into.
const lastSweepKey = "last_sweep_at"

// SetLastSweep records t as the end of the latest completed sweep.
func (s *Store) SetLastSweep(t time.Time) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO schema_meta(key, value) VALUES (?, ?)`,
		lastSweepKey, t.UTC().Format(time.RFC3339Nano))
	return err
}

// LastSweep reads the sweep marker off any handle on the database, so a
// read-only reader (run-report, the TUI) can report freshness without a
// Store.
func LastSweep(db *sql.DB) (time.Time, bool, error) {
	var v string
	err := db.QueryRow(`SELECT value FROM schema_meta WHERE key = ?`, lastSweepKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read last sweep: %w", err)
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse last sweep: %w", err)
	}
	return t, true, nil
}

// SessionAlreadyCurrent reports whether the DB already has a summary for
// this (agent, session_id) whose source_size and source_mtime match. Used to
// skip re-summarizing unchanged files.
func (s *Store) SessionAlreadyCurrent(agent, sessionID string, size int64,
	mtime time.Time) (bool, error) {
	row := s.db.QueryRow(
		`SELECT source_size, source_mtime FROM sessions WHERE agent = ? AND session_id = ?`,
		agent, sessionID,
	)
	var existingSize sql.NullInt64
	var existingMtime sql.NullString
	if err := row.Scan(&existingSize, &existingMtime); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if !existingSize.Valid || existingSize.Int64 != size {
		return false, nil
	}
	if !existingMtime.Valid {
		return false, nil
	}
	if existingMtime.String != mtime.UTC().Format(time.RFC3339Nano) {
		return false, nil
	}
	return true, nil
}

// RecordFold notes that the source file at path folded successfully at this
// size and mtime.
func (s *Store) RecordFold(path string, size int64, mtime time.Time) {
	s.folds.Store(path, foldStamp{size: size, mtime: mtime, folded: true})
}

// RecordCurrent notes that the file at path needs no fold at this size and
// mtime, so later sweeps skip it without asking the database again.
func (s *Store) RecordCurrent(path string, size int64, mtime time.Time) {
	s.folds.Store(path, foldStamp{size: size, mtime: mtime})
}

// ForgetCurrent drops what RecordCurrent noted, so the next sweep asks the
// database about those files again and sees a row changed behind this handle.
// Folds are kept: two files resolving to one row are told apart by them alone.
func (s *Store) ForgetCurrent() {
	s.folds.Range(func(path, v any) bool {
		if !v.(foldStamp).folded {
			s.folds.Delete(path)
		}
		return true
	})
}

// FoldedUnchanged reports whether this Store already folded the file at path,
// or found it current, at this size and mtime. SessionAlreadyCurrent can't
// answer that for two files that resolve to one row: each fold overwrites the
// size and mtime the other is compared against, so without this neither ever
// reads as current.
func (s *Store) FoldedUnchanged(path string, size int64, mtime time.Time) bool {
	v, ok := s.folds.Load(path)
	if !ok {
		return false
	}
	stamp := v.(foldStamp)
	return stamp.size == size && stamp.mtime.Equal(mtime)
}

// SessionSourcePath returns the source_path of the (agent, session_id) row,
// empty when there is no row or it records no path.
func (s *Store) SessionSourcePath(agent, sessionID string) (string, error) {
	var path sql.NullString
	err := s.db.QueryRow(
		`SELECT source_path FROM sessions WHERE agent = ? AND session_id = ?`,
		agent, sessionID,
	).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return path.String, err
}

// WriteSummary upserts one SessionSummary into the DB inside a transaction.
// All child rows for the session are deleted first so the write is
// idempotent — re-summarizing a session won't duplicate rows.
func (s *Store) WriteSummary(ctx context.Context, sum *summary.SessionSummary,
	source SourceInfo) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	agent := string(sum.Agent)
	if err := clearSession(ctx, tx, agent, sum.SessionID); err != nil {
		return err
	}

	durationMs := int64(0)
	if !sum.StartTime.IsZero() && !sum.EndTime.IsZero() {
		durationMs = sum.EndTime.Sub(sum.StartTime).Milliseconds()
	}
	errCount := len(sum.Errors)
	// Both NULL together for a session nothing spawned: a depth of 0 there
	// would read as a recorded top-level placement rather than as unknown.
	var spawnDepth any
	if sum.ParentSessionID != "" {
		spawnDepth = sum.SpawnDepth
	}

	// The DELETE-first loop above already cleared (agent, session_id) from
	// every table including sessions, so a plain INSERT is sufficient and
	// keeps the per-session write idempotent without an ON CONFLICT clause.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO sessions (
		    agent, session_id, project, cwd, cwd_raw, git_remote,
		    git_branch, cli_version,
		    model_provider, model, personality, custom_title, agent_name,
		    pr_url, start_time, end_time, duration_ms, turn_count,
		    tool_call_count, error_count, compacted, input_tokens,
		    output_tokens, cache_read_tokens, usage_known, source_path, source_size,
		    source_mtime, summarized_at, parent_session_id, spawn_depth, parent_tool_call_id
		) VALUES (
		    ?, ?, ?, ?, ?, ?,
		    ?, ?,
		    ?, ?, ?, ?, ?,
		    ?, ?, ?, ?, ?,
		    ?, ?, ?, ?,
		    ?, ?, ?, ?, ?,
		    ?, ?, ?, ?, ?
		)
	`,
		agent, sum.SessionID, source.Project, sum.Cwd, source.CwdRaw, source.GitRemote,
		sum.GitBranch, sum.CLIVersion,
		sum.ModelProvider, sum.Model, sum.Personality,
		sum.CustomTitle, sum.AgentName,
		sum.PRURL, isoOrNull(sum.StartTime), isoOrNull(sum.EndTime),
		durationMs, len(sum.Turns),
		len(sum.ToolCalls), errCount, boolToInt(sum.Compacted),
		usageValue(sum.UsageUnavailable, sum.InputTokens),
		usageValue(sum.UsageUnavailable, sum.OutputTokens), usageValue(sum.UsageUnavailable, sum.CacheReadTokens),
		boolToInt(!sum.UsageUnavailable),
		source.Path, source.Size,
		isoOrNull(source.Mtime), time.Now().UTC().Format(time.RFC3339Nano),
		strOrNull(sum.ParentSessionID), spawnDepth, strOrNull(sum.ParentToolCallID),
	)
	if err != nil {
		return fmt.Errorf("insert sessions: %w", err)
	}

	if err := writeTurns(ctx, tx, sum); err != nil {
		return err
	}
	if err := writeToolCalls(ctx, tx, sum); err != nil {
		return err
	}
	if err := writeCommits(ctx, tx, sum, source); err != nil {
		return err
	}
	if err := writeErrors(ctx, tx, sum); err != nil {
		return err
	}
	if err := writeCompactions(ctx, tx, sum); err != nil {
		return err
	}
	if err := writeTokenCounts(ctx, tx, sum); err != nil {
		return err
	}
	if err := writeFilesTouched(ctx, tx, sum); err != nil {
		return err
	}
	if err := writeSubagents(ctx, tx, sum); err != nil {
		return err
	}
	if err := writeLenses(ctx, tx, sum, source); err != nil {
		return err
	}
	if err := writeFriction(ctx, tx, sum, source); err != nil {
		return err
	}
	if err := writeUnknown(ctx, tx, sum); err != nil {
		return err
	}

	return tx.Commit()
}

// clearSession deletes every row WriteSummary writes for (agent, sessionID).
func clearSession(ctx context.Context, tx *sql.Tx, agent, sessionID string) error {
	for _, table := range []string{
		"sessions", "turns", "tool_calls", "commits", "errors", "compactions",
		"token_counts", "files_touched", "subagents", "friction",
		"unknown_records",
	} {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM "+table+" WHERE agent = ? AND session_id = ?",
			agent, sessionID); err != nil {
			return fmt.Errorf("clear %s: %w", table, err)
		}
	}
	return clearLenses(ctx, tx, agent, sessionID)
}

// DeleteSession removes a session the sweep no longer folds, reporting
// whether it had a row. WriteSummary writes the sessions row in the same
// transaction as every child row, so a session without one has nothing to
// clear and costs a single read.
func (s *Store) DeleteSession(ctx context.Context, agent, sessionID string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE agent = ? AND session_id = ?`,
		agent, sessionID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := clearSession(ctx, tx, agent, sessionID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SourceInfo is the per-file provenance the writer needs to mark a session
// as up-to-date. CwdRaw and GitRemote come from the receiver's
// per-session meta sidecar; both are empty for legacy sessions captured
// before wire-level identity existed.
type SourceInfo struct {
	Project   string
	Path      string
	Size      int64
	Mtime     time.Time
	CwdRaw    string
	GitRemote string
}

func writeTurns(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO turns (
		    agent, session_id, idx, turn_id, user_message, assistant_text,
		    reasoning_chars, stop_reason, completion_status,
		    model, effort, cli_version,
		    input_tokens, output_tokens, cache_read_tokens,
		    cache_creation_tokens, cache_creation_1h_tokens, speed, usage_mixed,
		    started_at, ended_at, wall_clock_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, t := range sum.Turns {
		ms := int64(0)
		if !t.StartedAt.IsZero() && !t.EndedAt.IsZero() {
			ms = t.EndedAt.Sub(t.StartedAt).Milliseconds()
		}
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, t.Idx, t.TurnID, t.UserMessage,
			t.AssistantText, t.ReasoningChars, t.StopReason,
			string(t.CompletionStatus),
			strOrNull(t.Model), strOrNull(t.Effort), strOrNull(t.CLIVersion),
			usageValue(sum.UsageUnavailable, t.InputTokens), usageValue(sum.UsageUnavailable, t.OutputTokens),
			usageValue(sum.UsageUnavailable, t.CacheReadTokens), usageValue(sum.UsageUnavailable, t.CacheCreationTokens), usageValue(sum.UsageUnavailable, t.CacheCreation1hTokens),
			strOrNull(t.Speed), boolToInt(t.Mixed), isoOrNull(t.StartedAt),
			isoOrNull(t.EndedAt), ms,
		); err != nil {
			return fmt.Errorf("insert turn %d: %w", t.Idx, err)
		}
	}
	return nil
}

func writeToolCalls(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO tool_calls (
		    agent, session_id, turn_idx, seq, call_id, tool_kind, tool_name,
		    key_arg, started_at, duration_ms, exit_code, is_error,
		    result_summary, child_session_id, child_duration_ms, child_resume_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, tc := range sum.ToolCalls {
		var exit any
		if tc.ExitCode != nil {
			exit = *tc.ExitCode
		}
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, tc.TurnIdx, i, tc.CallID, string(tc.Kind),
			tc.ToolName, tc.KeyArg, isoOrNull(tc.StartedAt),
			usageValue(tc.DurationUnavailable, tc.DurationMs), exit, boolToInt(tc.IsError),
			tc.ResultSummary, strOrNull(tc.ChildSessionID), tc.ChildDurationMs, strOrNull(tc.ChildResumeID),
		); err != nil {
			return fmt.Errorf("insert tool_call %d: %w", i, err)
		}
	}
	return nil
}

func usageValue(unavailable bool, value int64) any {
	if unavailable {
		return nil
	}
	return value
}

// writeCommits derives git commits from the session's shell tool output and
// inserts one row each. git_remote/cwd are stamped from the same SourceInfo
// the sessions row uses so the 24h activity view can group by repo. The
// DELETE-first loop in WriteSummary already cleared this session's rows, so a
// plain seq-keyed INSERT keeps the write idempotent across re-folds.
func writeCommits(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary, source SourceInfo) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO commits (
		    agent, session_id, seq, committed_at, git_remote, cwd,
		    commit_hash, branch, subject, files_changed
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, c := range extractCommits(sum.ToolCalls) {
		var files any
		if c.filesChanged != nil {
			files = *c.filesChanged
		}
		// A bash call's StartedAt can be zero when the transcript record
		// carried no parseable timestamp; fall back to the session start so
		// the commit still lands in the 24h window rather than vanishing
		// behind the reader's committed_at IS NOT NULL guard.
		committedAt := c.committedAt
		if committedAt.IsZero() {
			committedAt = sum.StartTime
		}
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, i, isoOrNull(committedAt),
			source.GitRemote, source.CwdRaw, c.commitHash, c.branch,
			c.subject, files,
		); err != nil {
			return fmt.Errorf("insert commit %d: %w", i, err)
		}
	}
	return nil
}

func writeErrors(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO errors (agent, session_id, seq, turn_idx, source, message, ts)
		VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, e := range sum.Errors {
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, i, e.TurnIdx, e.Source, e.Message,
			isoOrNull(e.Time),
		); err != nil {
			return err
		}
	}
	return nil
}

func writeCompactions(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO compactions (agent, session_id, seq, ts, anchor,
		    tokens_before, tokens_after)
		VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, c := range sum.Compactions {
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, i, isoOrNull(c.Time), c.Anchor,
			usageValue(c.UsageUnavailable, c.TokensBefore), usageValue(c.UsageUnavailable, c.TokensAfter),
		); err != nil {
			return err
		}
	}
	return nil
}

func writeTokenCounts(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO token_counts (
		    agent, session_id, seq, turn_idx, ts, input, output, cached,
		    reasoning, limit_id, limit_used_pct
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, tc := range sum.TokenCounts {
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, i, tc.TurnIdx, isoOrNull(tc.Time),
			tc.Input, tc.Output, tc.Cached, tc.Reasoning,
			tc.LimitID, tc.LimitUsedPercent,
		); err != nil {
			return err
		}
	}
	return nil
}

func writeFilesTouched(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO files_touched (agent, session_id, path, op, count)
		VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, f := range sum.FilesTouched {
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, f.Path, f.Op, f.Count,
		); err != nil {
			return err
		}
	}
	return nil
}

func writeSubagents(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO subagents (agent, session_id, seq, parent_turn_idx,
		    agent_type, prompt, result_summary, duration_ms, error_count,
		    model, speed, input_tokens, output_tokens, cache_read_tokens,
		    cache_creation_tokens, cache_creation_1h_tokens, usage_mixed,
		    tool_use_id, started_at, ended_at, child_session_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, sa := range sum.Subagents {
		var dur any
		if sa.DurationMs != nil {
			dur = *sa.DurationMs
		}
		// All eight usage columns are NULL together when the dispatch had no
		// transcript: a zero there would read as a free dispatch.
		var model, speed, input, output, cacheRead, cacheCreation, cacheCreation1h, mixed any
		if u := sa.Usage; u != nil {
			model = strOrNull(u.Model)
			speed = strOrNull(u.Speed)
			input = u.InputTokens
			output = u.OutputTokens
			cacheRead = u.CacheReadTokens
			cacheCreation = u.CacheCreationTokens
			cacheCreation1h = u.CacheCreation1hTokens
			mixed = boolToInt(u.Mixed)
		}
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, i, sa.ParentTurnIdx, sa.AgentType,
			sa.Prompt, sa.ResultSummary, dur, sa.ErrorCount,
			model, speed, input, output, cacheRead, cacheCreation, cacheCreation1h, mixed,
			strOrNull(sa.ToolUseID), isoOrNull(sa.StartedAt), isoOrNull(sa.EndedAt),
			strOrNull(sa.SessionID),
		); err != nil {
			return err
		}
	}
	return nil
}

// writeFriction stamps project, git_remote and cwd on every row so the
// friction view can name the repo a session stood in without a join, the
// fix for a signature usually living somewhere else entirely.
func writeFriction(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary, source SourceInfo) error {
	agent := string(sum.Agent)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO friction (agent, session_id, seq, turn_idx, ts, project,
		    git_remote, cwd, kind, signature, tool, detail, agent_type)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, f := range sum.Friction {
		if _, err := stmt.ExecContext(ctx,
			agent, sum.SessionID, i, f.TurnIdx, isoOrNull(f.Time),
			strOrNull(source.Project), strOrNull(source.GitRemote), strOrNull(sum.Cwd),
			f.Kind, f.Signature, strOrNull(f.Tool), strOrNull(f.Detail),
			strOrNull(f.AgentType),
		); err != nil {
			return fmt.Errorf("insert friction %d: %w", i, err)
		}
	}
	return nil
}

func writeUnknown(ctx context.Context, tx *sql.Tx,
	sum *summary.SessionSummary) error {
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO unknown_records (agent, session_id, type, subtype,
		    count, first_seen)
		VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, u := range sum.Unknown {
		if _, err := stmt.ExecContext(ctx,
			string(u.Agent), sum.SessionID, u.Type, u.Subtype,
			u.Count, isoOrNull(u.FirstSeen),
		); err != nil {
			return err
		}
	}
	return nil
}

func isoOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// strOrNull stores an empty string as NULL, so "not recorded" is
// distinguishable from a recorded empty value.
func strOrNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
