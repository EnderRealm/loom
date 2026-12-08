// Package extract drives knowledge extraction without a human command. It
// sweeps the summary DB for sessions summarized since the trigger was first
// installed that have not been through extractors/extract.py, derives each
// session's knowledge scope from its checkout's .loom-project marker or, when
// there is none to read on this host, from its git remote, and shells out to the
// extractor so candidates land in ~/.loom/knowledge/_candidates/. A session
// whose agent the extractor can't read is skipped with a logged reason, and
// every session is visited at most once; a session whose scope can't be
// resolved is counted in the sweep's summary and left unclaimed, so onboarding
// its scope later rescues it (docs/knowledge-scopes.md).
//
// The same Run entry point backs the `loom extract` subcommand and the
// com.loom.extractor LaunchAgent (`loom extract --watch`).
package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/config"
	"loom/internal/knowledge"
	"loom/internal/parse/summary"
	"loom/internal/summaries"
)

// AgentLabel is the launchd label for the extraction daemon.
const AgentLabel = "com.loom.extractor"

// DefaultInterval is the watch-mode sweep cadence. Extraction is minutes of
// LLM time per session, so sweeping faster than this buys nothing.
const DefaultInterval = 15 * time.Minute

// DefaultIdle is how long a session's artifact must sit untouched before it
// is extracted. A live session's jsonl keeps growing and the summarizer
// re-folds it on every tick; extracting the first partial copy would compress
// a fragment and, since a session is visited at most once, permanently lose
// the rest.
const DefaultIdle = 30 * time.Minute

// maxPerSweep bounds how many extractions one sweep starts. Each is several
// LLM calls, so the cap spreads a burst of freshly summarized sessions over
// successive sweeps instead of spending it in one go.
const maxPerSweep = 4

// The extractor's own defaults (codex / gpt-5) are rejected under a ChatGPT
// account — see loom/extract-py-default-d2f2 — so the trigger always passes
// an explicit provider and model. Both are tunable so the pair can be
// retuned on a host without a rebuild.
const (
	defaultProvider = "claude"
	defaultModel    = "sonnet"
)

// defaultMinTurns is the turn count below which a session is a stub not worth a
// round trip. Measured over 467 extracted sessions: 1- and 2-turn sessions
// yield zero candidates 44% and 50% of the time against 13% at 3–4 turns and 7%
// at 5+, and mean 2.7/1.9 candidates against 4.2/5.9 — a cliff between 2 and 3.
// Tunable, since the corpus a host accumulates decides where its own cliff is.
const defaultMinTurns = 3

// extract.py's --extract-type values (its TYPE_CONFIG keys). Named because a
// retrospect runs both and keys its per-type candidate counts off the same
// values.
const (
	extractTypeTruth    = "truth"
	extractTypeDecision = "decision"
)

// ticketDestination is the truth extractor's second destination (DESTINATIONS
// in extract.py): ticket candidates, which a truth run reports apart from its
// truths so a retrospect does not count them as truths.
const ticketDestination = "ticket"

// extractType pins extract.py's --extract-type instead of relying on its
// default, for the same reason provider and model are pinned: the trigger
// runs unattended, so a change to the script's defaults must not silently
// redirect what it produces.
const extractType = extractTypeTruth

// ScopeAddCommand is the remedy a session waiting on a knowledge scope names.
// Declared once because two readers state it — the sweep's log line and
// `loom status` — and an operator who is told the wrong command reads the
// pending count as a defect rather than as an onboarding step.
const ScopeAddCommand = "loom knowledge scope add <name>"

// Options configure one Run. Zero Interval/Idle mean "no wait", which only
// tests want; the CLI supplies the Default* values.
type Options struct {
	Watch    bool
	Interval time.Duration
	Idle     time.Duration

	// MinTurns excludes sessions the summarizer folded fewer turns for than
	// this; a session at the threshold is selected. Zero or less disables the
	// filter, which reproduces the selection that predates it.
	MinTurns int

	// Backfill covers the historical backlog the watermark excludes. It is
	// operator-initiated — one pass, no watch loop, no maxPerSweep cap — and
	// bounded by Scopes and Limit instead. DryRun reports what such a run
	// would do without spending anything.
	Backfill bool
	Scopes   []string
	Limit    int
	DryRun   bool
}

// LogPath returns the canonical extractor log file path.
func LogPath() string {
	return filepath.Join(config.Home(), "extractor.log")
}

// teeToLog appends this process's log output to extractor.log alongside its
// current destination, and returns a function restoring that destination. The
// LaunchAgent's output lands there because launchd redirects its stdout, but a
// backfill is always a foreground invocation (--backfill and --watch are
// mutually exclusive), and a multi-hour run spending real LLM quota must leave
// the same audit trail without the operator remembering a redirect. Stderr is
// kept so the run stays watchable in the terminal it was started from.
func teeToLog() func() {
	prev := log.Writer()
	p := LogPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		log.Printf("open %s: %v", p, err)
		return func() {}
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("open %s: %v", p, err)
		return func() {}
	}
	log.SetOutput(io.MultiWriter(prev, f))
	return func() {
		log.SetOutput(prev)
		f.Close()
	}
}

// ExtractorsDir returns the directory holding extract.py. The script lives in
// a loom checkout and is not part of the release tarball the updater
// installs, so the agent resolves it from the LOOM_EXTRACTORS_DIR tunable and
// falls back to the conventional checkout location. That checkout is the
// production pipeline: the sweep runs whatever it holds, which is why sweep
// gates on extractorsRevision (docs/knowledge-store-writes.md).
func ExtractorsDir() string {
	if v := tunable(EnvExtractorsDir); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join("code", "loom", "extractors")
	}
	return filepath.Join(home, "code", "loom", "extractors")
}

// knowledgeRoot returns the store the extractor loads references from and
// writes candidates into. LOOM_KNOWLEDGE_ROOT is a persisted tunable so the
// Go side and the extract.py child agree on the store even when the agent's
// environment doesn't carry it.
func knowledgeRoot() string {
	if v := tunable(EnvKnowledgeRoot); v != "" {
		return v
	}
	return knowledge.Root()
}

// ScriptPath returns the absolute path to extract.py, or an error naming the
// path that was tried. A missing script is not fatal: sweeps no-op and say so
// in the log rather than crash-looping the agent.
func ScriptPath() (string, error) {
	p := filepath.Join(ExtractorsDir(), "extract.py")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("%s not found — point LOOM_EXTRACTORS_DIR at a loom checkout", p)
	}
	return p, nil
}

// extractorsRevision reports the commit dir's checkout is at and whether dir
// holds changes that commit does not: modified, staged, deleted or untracked
// files under it. Ignored files (__pycache__/, results/) do not count — they
// are not code a run executes. An error means dir is not in a git work tree or
// git could not answer; either way the code a run would execute cannot be traced
// to a commit.
func extractorsRevision(ctx context.Context, dir string) (rev string, dirty bool, err error) {
	out, err := gitIn(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", false, err
	}
	rev = strings.TrimSpace(out)
	out, err = gitIn(ctx, dir, "status", "--porcelain", "--untracked-files=all", "--", ".")
	if err != nil {
		return "", false, err
	}
	return rev, strings.TrimSpace(out) != "", nil
}

// gitIn runs git read-only in dir. --no-optional-locks keeps status from
// refreshing the index under .git/index.lock: the daemon checks a checkout a
// developer is working in, and must not collide with their own git add/commit.
func gitIn(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, tail(stderr.String(), 200))
	}
	return string(out), nil
}

// logExtractorsRevision states which extractor code a run that writes the store
// is about to run, so the store commits it produces trace back to a revision.
// It returns what extractorsRevision found, for the sweep's gate; the
// foreground commands log it and run regardless.
func logExtractorsRevision(ctx context.Context, dir string) (rev string, dirty bool, err error) {
	rev, dirty, err = extractorsRevision(ctx, dir)
	if err != nil {
		log.Printf("extractors dir=%s: %s", logSafe(dir), logSafe(err.Error()))
		return "", false, err
	}
	log.Printf("extractors dir=%s rev=%s dirty=%t", logSafe(dir), rev, dirty)
	return rev, dirty, nil
}

// Run performs one sweep and, in watch mode, keeps sweeping on a ticker until
// SIGINT/SIGTERM. With Backfill set it performs one backfill pass instead.
func Run(opts Options) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if opts.Backfill {
		// Before the log is teed: a rejected run spends nothing, so it has no
		// trail to leave in extractor.log.
		if err := validateScopes(opts.Scopes); err != nil {
			return err
		}
		restore := teeToLog()
		defer restore()
		backfill(ctx, opts)
		return nil
	}

	sweep(ctx, opts)

	if !opts.Watch {
		return nil
	}

	tick := time.NewTicker(opts.Interval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Print("watch: shutdown requested")
			return nil
		case <-tick.C:
			sweep(ctx, opts)
		}
	}
}

type sweepResult struct {
	extracted, skipped, failed, deferred, belowThreshold int
	// pendingScopes counts the sessions declined per scope the store has no
	// directory for — the exclusion an operator can reverse, so it is reported
	// by name rather than as one total.
	pendingScopes map[string]int
	// unresolvedReasons counts the scope failures onboarding cannot reverse, by
	// reason. Their sum is the summary line's unresolved-scope count; the
	// breakdown is what keeps a hostile or malformed remote visible in
	// extractor.log now that these sessions are neither marked nor logged one by
	// one.
	unresolvedReasons map[string]int
	// gated is set when the extractors checkout was dirty or untraceable — at
	// the start, or before any extraction after it — or moved to another
	// commit mid-sweep, and the sweep stopped there, so its remaining sessions
	// wait for the next sweep.
	gated bool
}

// scopeFailureReason labels a resolveScope failure for that breakdown. The label
// set is closed and carries no part of the offending name: the whole point of
// the aggregate is one line per sweep rather than one per session, and a
// client-supplied remote must not be able to multiply the buckets. Classified by
// error rather than by message for the same reason — the message is mostly the
// name — with a fallback bucket so a failure path added later lands somewhere
// rather than under an empty label.
func scopeFailureReason(err error) string {
	var unsafe errUnsafeScope
	var escapes errScopeEscapes
	switch {
	case errors.Is(err, errNoRemote):
		return reasonNoRemote
	case errors.As(err, &unsafe):
		return reasonUnsafeScope
	case errors.As(err, &escapes):
		return reasonScopeEscapes
	}
	return reasonScopeFailed
}

// belowMinTurns reports whether the threshold excludes this session. An unknown
// turn count fails open: turn_count is nullable, and a row carrying no count is
// a session of unknown size rather than a stub.
func belowMinTurns(s summaries.SessionSource, minTurns int) bool {
	if minTurns <= 0 || !s.TurnCountKnown {
		return false
	}
	return s.TurnCount < minTurns
}

func supportedAgent(agent string) bool {
	return agent == string(summary.AgentClaude) || agent == string(summary.AgentCursor) ||
		agent == string(summary.AgentAntigravity)
}

func sweep(ctx context.Context, opts Options) sweepResult {
	r := sweepResult{pendingScopes: map[string]int{}, unresolvedReasons: map[string]int{}}

	script, err := ScriptPath()
	if err != nil {
		log.Printf("extractor unavailable: %v", err)
		return r
	}
	// The checkout is the production pipeline, and nobody watches the sweep, so
	// only committed code may write the store from here. Checked before the
	// ledger is touched: a gated sweep visits nothing, so its sessions are
	// extracted once the change is committed rather than marked failed by a
	// half-saved edit.
	dir := filepath.Dir(script)
	rev, dirty, err := logExtractorsRevision(ctx, dir)
	if err != nil {
		r.gated = true
		log.Print("sweep skipped: the extractors dir is not a git checkout at a commit — sessions stay queued until it is")
		return r
	}
	if dirty {
		r.gated = true
		log.Print("sweep skipped: the extractors dir has uncommitted or untracked changes — sessions stay queued until they are committed")
		return r
	}
	st, err := loadState()
	if err != nil {
		log.Printf("load state: %v", err)
		return r
	}
	// Sessions summarized before the trigger existed are the batch runner's
	// job (loom/batch-runner-session-12da); an unattended sweep must not
	// spend the user's LLM quota chewing through the historical backlog.
	sessions, err := summaries.LoadSessionSources(st.Watermark)
	if err != nil {
		log.Printf("load sessions: %v", err)
		return r
	}

	// A repo's marker facts are stated once per sweep, not once per session.
	seen := logOnce{}

	for _, s := range sessions {
		if ctx.Err() != nil {
			break
		}
		if st.visited(s.Agent, s.SessionID) {
			continue
		}
		if !supportedAgent(s.Agent) {
			r.skipped++
			markSkip(st, s, fmt.Sprintf("unsupported agent %q (supported: claude-code, cursor-cli, antigravity-cli)", s.Agent))
			continue
		}
		if belowMinTurns(s, opts.MinTurns) {
			// Not marked, unlike the sweep's other skips: the ledger is
			// permanent, so recording this would keep the session out after the
			// threshold is lowered — the one decision a threshold must stay
			// reversible on. Re-deciding it each tick is a map lookup and an
			// int compare, and the count below keeps it visible.
			r.belowThreshold++
			continue
		}
		info, err := os.Stat(s.SourcePath)
		if err != nil {
			r.skipped++
			markSkip(st, s, fmt.Sprintf("artifact unreadable: %v", err))
			continue
		}
		if time.Since(info.ModTime()) < opts.Idle {
			// Still being written to; revisit on a later sweep.
			r.deferred++
			continue
		}
		res, err := resolveScope(s.CwdRaw, s.GitRemote, seen)
		if err != nil {
			// Neither marked nor logged per session, for belowMinTurns' reason
			// carried further: creating truths/<scope>/ is what reverses this,
			// and a ledger record would mean the directory could never rescue
			// the very sessions it was created for. Unrecorded means re-decided
			// every sweep, so the per-session line has to go too — the backlog
			// is a thousand sessions wide here, and one line each per tick would
			// bury the log these skips are reported in. The aggregate below
			// replaces both.
			var unknown errUnknownScope
			if errors.As(err, &unknown) {
				r.pendingScopes[unknown.scope]++
			} else {
				r.unresolvedReasons[scopeFailureReason(err)]++
			}
			continue
		}
		if r.extracted+r.failed >= maxPerSweep {
			r.deferred++
			continue
		}

		// Rechecked per extraction: each one runs extract.py afresh from the
		// checkout, minutes after the last, so an edit or commit landing
		// mid-sweep would otherwise run unchecked under the revision logged
		// above. Stopping on a moved HEAD keeps every extraction in this sweep
		// attributable to that one line; the next sweep logs the new revision.
		if now, nowDirty, err := extractorsRevision(ctx, dir); err != nil || nowDirty || now != rev {
			r.gated = true
			switch {
			case err != nil:
				log.Printf("sweep stopped: the extractors dir is no longer traceable to a commit (%s) — remaining sessions stay queued",
					logSafe(err.Error()))
			case nowDirty:
				log.Print("sweep stopped: the extractors dir gained uncommitted or untracked changes mid-sweep — remaining sessions stay queued until they are committed")
			default:
				log.Printf("sweep stopped: the extractors dir moved from rev=%s to rev=%s mid-sweep — remaining sessions stay queued for the next sweep", rev, now)
			}
			break
		}

		outcome := extractOne(ctx, st, script, s, res, seen)
		if outcome == "" {
			// Interrupted; the session stays unvisited for the next run.
			break
		}
		if outcome == outcomeFailed {
			r.failed++
			continue
		}
		r.extracted++
	}

	log.Printf("sweep sessions=%d extracted=%d skipped=%d failed=%d deferred=%d below-min-turns=%d unresolved-scope=%d",
		len(sessions), r.extracted, r.skipped, r.failed, r.deferred, r.belowThreshold, total(r.unresolvedReasons))
	if len(r.pendingScopes) > 0 {
		// The scopes are named, and the remedy with them: a count alone reads as
		// a defect, where the whole of the fix is a directory nobody created.
		log.Printf("sweep: %d session(s) waiting on a knowledge scope (%s) — onboard with: %s",
			total(r.pendingScopes), formatPendingScopes(r.pendingScopes), ScopeAddCommand)
	}
	if len(r.unresolvedReasons) > 0 {
		// The rest of the scope failures, which no directory fixes. Named by
		// reason and not by session, but named: extractor.log is the audit record
		// for what the sweep declined, and a bare unresolved-scope=N leaves a
		// malformed or hostile remote indistinguishable from a laptop's worth of
		// sessions captured outside a checkout.
		log.Printf("sweep: %d session(s) with no resolvable scope (%s)",
			total(r.unresolvedReasons), formatCounts(r.unresolvedReasons))
	}
	return r
}

// extractOne runs one session through the extractor and records the outcome in
// the ledger. Returns outcomeExtracted or outcomeFailed, or "" when a shutdown
// killed the child rather than the extractor failing — the caller stops there
// and leaves the session unvisited so the next run retries it.
//
// The record carries the remote the scope was derived from, on the failed mark
// as well as the extracted one: both are sessions filed under that scope, and
// the collision check below reads the ledger rather than the outcome. seen is
// the run's dedupe map, so a scope shared by two repos is stated once per run
// rather than once per session filed into it.
func extractOne(ctx context.Context, st *state, script string, s summaries.SessionSource, res resolution, seen logger) string {
	log.Printf("extract %s/%s scope=%s source=%s input=%s", logSafe(s.Agent), logSafe(s.SessionID),
		res.scope, res.source, logSafe(s.SourcePath))
	start := time.Now()
	run, err := runExtractor(ctx, logKey(s), script, s.SourcePath, res.scope, extractType)
	if err != nil {
		if ctx.Err() != nil {
			log.Printf("extract %s/%s: interrupted", logSafe(s.Agent), logSafe(s.SessionID))
			return ""
		}
		// Recorded as visited so one poisoned session can't consume the
		// per-sweep budget forever. Re-running it means deleting its entry
		// from the state file.
		log.Printf("extract %s/%s: FAILED after %s: %v", logSafe(s.Agent), logSafe(s.SessionID),
			time.Since(start).Round(time.Second), err)
		st.mark(s.Agent, s.SessionID, record{Outcome: outcomeFailed, Scope: res.scope, Remote: res.remote, Reason: err.Error()})
		noteCollision(st, res, seen)
		return outcomeFailed
	}
	log.Printf("extract %s/%s: ok in %s (candidates=%d score=%.2f)", logSafe(s.Agent), logSafe(s.SessionID),
		time.Since(start).Round(time.Second), run.Candidates, run.Score)
	st.mark(s.Agent, s.SessionID, record{
		Outcome:    outcomeExtracted,
		Scope:      res.scope,
		Remote:     res.remote,
		Candidates: run.Candidates,
		Score:      run.Score,
	})
	noteCollision(st, res, seen)
	return outcomeExtracted
}

// noteCollision runs the collision check for a session filed by its remote. A
// marker resolution records no remote and is never checked: the marker is the
// project's own name, so it cannot have merged two repos.
func noteCollision(st *state, res resolution, seen logger) {
	if res.remote == "" {
		return
	}
	reportCollision(st, res.scope, seen)
}

// markSkip records the skip as visited so it isn't re-logged every sweep.
func markSkip(st *state, s summaries.SessionSource, reason string) {
	logSkip(s, reason)
	st.mark(s.Agent, s.SessionID, record{Outcome: outcomeSkipped, Reason: reason})
}

// logKey is the `<agent>/<session>` identity the extractor's forwarded output is
// logged under, matching how the sweep's own lines about a session spell it.
// Distinct from state.go's sessionKey, which is the ledger's.
func logKey(s summaries.SessionSource) string {
	return logSafe(s.Agent) + "/" + logSafe(s.SessionID)
}

// logSkip escapes the reason as well as the identity: the "artifact
// unreadable" case wraps an *os.PathError whose path is derived from the
// session id, so the id reaches the line through the reason too. The ledger
// keeps the raw reason — json.MarshalIndent escapes it there.
func logSkip(s summaries.SessionSource, reason string) {
	log.Printf("skip %s/%s: %s", logSafe(s.Agent), logSafe(s.SessionID), logSafe(reason))
}

// logSafe renders a client-supplied value for extractor.log. Agent, session
// id and source path all originate from a remote shipper (the receiver stores
// what it is sent, the summarizer copies it into sessions), so a control
// character in one would otherwise write extra lines into the log — a
// fabricated "skip claude-code/x: extracted" makes an unhandled session look
// handled, and the log is the audit record for what the sweep declined to do.
// Quoting only values that aren't plain printable text, rather than %q
// everywhere, keeps routine lines (UUID ids, ordinary paths) unquoted so the
// log stays readable enough that operators keep reading it.
func logSafe(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return s
	}
	return strconv.Quote(s)
}

// scopeEchoLimit bounds how much of a rejected name a log line echoes. A
// rejected name is arbitrary content — a marker's value is repo-controlled text
// reached through a client-supplied cwd — and the line is the audit record in
// extractor.log, so it must not be able to carry a whole line of someone's file
// into it. Long enough to read back a typo'd project name, which is what the
// line is for. resolve_project.py bounds the same echo at the same width
// (VALUE_ECHO_LIMIT).
const scopeEchoLimit = 40

// boundEcho cuts a value to limit and reports whether it cut. Characters rather
// than bytes: resolve_project.py slices its own echo by character, so both echo
// the same 40 characters of the same name, and a byte cut would also split a
// multi-byte rune into \xNN escape noise.
func boundEcho(s string, limit int) (string, bool) {
	if utf8.RuneCountInString(s) <= limit {
		return s, false
	}
	return string([]rune(s)[:limit]), true
}

// pendingScopeListLimit caps how many pending scopes the sweep's waiting line
// names. A pending scope is a client-derived name that has cleared scopePattern,
// which bounds neither its length nor how many distinct ones a batch of sessions
// can carry, and the decision is re-made every sweep by design — so each name
// listed is restated on every tick indefinitely. Enough to read back the
// scopes an operator would onboard at once; past that the count says the
// rest, and `loom status` lists them all.
const pendingScopeListLimit = 8

// formatPendingScopes renders the sweep's pending-scope breakdown: the same
// fixed order as formatCounts, each name bounded at scopeEchoLimit, and at most
// pendingScopeListLimit entries with the remainder summarized. Bare rather than
// quoted, like the reason breakdowns beside it: every key has cleared
// scopePattern, which admits no control character.
func formatPendingScopes(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	listed := keys
	if len(listed) > pendingScopeListLimit {
		listed = keys[:pendingScopeListLimit]
	}
	parts := make([]string, 0, len(listed)+1)
	for _, k := range listed {
		name := k
		if bounded, cut := boundEcho(k, scopeEchoLimit); cut {
			name = bounded + "…"
		}
		parts = append(parts, fmt.Sprintf("%s=%d", name, counts[k]))
	}
	if rest := len(keys) - len(listed); rest > 0 {
		parts = append(parts, fmt.Sprintf("… and %d more scope(s)", rest))
	}
	return strings.Join(parts, ", ")
}

// echoScope renders a rejected name for a log line: bounded, and quoted so a
// control character in it can't forge a line of its own.
func echoScope(scope string) string {
	if bounded, cut := boundEcho(scope, scopeEchoLimit); cut {
		return strconv.Quote(bounded) + "…"
	}
	return strconv.Quote(scope)
}

// echoRemote renders a client-supplied remote, or the scope derived from it,
// for the disagreement line. Neither has been through validScope on that path,
// so both are the arbitrary-length client content scopeEchoLimit exists to
// bound — but the line also states the ordinary case, so it keeps logSafe's
// quote-only-what-needs-it rule rather than quoting every remote URL.
func echoRemote(s string) string {
	if bounded, cut := boundEcho(s, scopeEchoLimit); cut {
		return logSafe(bounded) + "…"
	}
	return logSafe(s)
}

// logger is the sink resolveScope states a repo's marker facts to. An interface
// rather than logOnce itself so a read-only caller can pass discardLog:
// `loom status` resolves every session's scope to report onboarding, and must
// not write marker warnings into the operator's terminal to do it.
type logger interface {
	printf(format string, args ...any)
}

// discardLog is the logger for a caller that derives scopes to count them, not
// to act on them.
type discardLog struct{}

func (discardLog) printf(string, ...any) {}

// logOnce dedupes lines that state a fact about a repo rather than about a
// session. Scope resolution runs per session, so a backfill over a repo's whole
// history would otherwise restate the same marker disagreement once per session
// — hundreds of identical lines ahead of the selection report a dry run exists
// to be read from.
type logOnce map[string]bool

// printf logs a line the first time this run states it. A nil logOnce is a
// caller that isn't deduping — writing the record of the line into it would
// panic, so it logs every line instead.
func (o logOnce) printf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if o == nil {
		log.Print(msg)
		return
	}
	if o[msg] {
		return
	}
	o[msg] = true
	log.Print(msg)
}

// extractRun is what one extract.py invocation reported through --json-out:
// how many candidates it emitted, and how its coverage against the scope's
// references scored.
type extractRun struct {
	Candidates int     `json:"candidates_valid"`
	Tickets    int     `json:"ticket_candidates"` // of Candidates, the ticket-destined
	Score      float64 `json:"mean_score"`
}

// runExtractor invokes extract.py against one session artifact. `key` is the
// caller's `<agent>/<session>` log key, so the lines this forwards read as the
// caller's own do. A package var so tests substitute a stub — the real path
// costs several LLM calls per session.
//
// Success is the presence of the --json-out result, not the exit status:
// extract.py exits non-zero when its coverage score is below --threshold,
// which for a scope holding a handful of validated truths is the ordinary
// case, and it emits candidates and appends to log.md before that exit. A
// CLI or provider error dies earlier and leaves no result file, which is the
// failure worth recording.
var runExtractor = func(ctx context.Context, key, script, input, scope, kind string) (extractRun, error) {
	// extract.py derives its raw-output and intermediate-summary paths from
	// --json-out, so the whole run's scratch lives in one throwaway dir.
	dir, err := os.MkdirTemp("", "loom-extract-")
	if err != nil {
		return extractRun{}, err
	}
	defer os.RemoveAll(dir)
	jsonOut := filepath.Join(dir, "result.json")

	cmd := exec.CommandContext(ctx, script,
		"--input", input,
		"--scope", scope,
		"--input-format", "raw",
		"--extract-type", kind,
		"--provider", tunableOr(EnvProvider, defaultProvider),
		"--model", tunableOr(EnvModel, defaultModel),
		// Keyword scoring: the score is recorded for auditing only, and the
		// llm judge would spend a second model call per session to compute it.
		"--judge", "keyword",
		"--json-out", jsonOut,
		// Raw transcripts are summarized before extraction; the extra call
		// buys markedly better candidates than extracting the transcript.
		"--summarize",
	)
	// extract.py defaults the store to ~/.loom/knowledge; pin it so candidates
	// land in the same store the TUI reads under a non-default LOOM_HOME.
	cmd.Env = append(os.Environ(), EnvKnowledgeRoot+"="+knowledgeRoot())
	// extract.py writes the store through `loom knowledge write` rather than
	// touching it directly. Pin that binary to the one running here: the
	// LaunchAgent's PATH may carry a stale loom or none at all, and a sweep must
	// write through the same build it was launched from. A binary we cannot name
	// is left to the child's own PATH lookup, which reports its own failure.
	if self, err := os.Executable(); err == nil {
		cmd.Env = append(cmd.Env, EnvLoomBin+"="+self)
	}
	// Separate rather than CombinedOutput: the child's stdout carries
	// model-authored candidate titles, and the [redact] lines read below are an
	// audit record. Merged, a model could write its own counts into it.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	data, err := os.ReadFile(jsonOut)
	if err != nil {
		if runErr == nil {
			runErr = err
		}
		// stderr last: tail keeps the end of what it is given, and the
		// extractor's fatal message is on stderr. Ordered the other way, a
		// chatty stdout — one line per candidate — evicts it from the tail.
		both := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
		return extractRun{}, fmt.Errorf("%s: %w: %s", filepath.Base(script), runErr, tail(both, 800))
	}
	logRedactions(key, stderr.String())
	var run extractRun
	if err := json.Unmarshal(data, &run); err != nil {
		return extractRun{}, fmt.Errorf("%s: parse result: %w", filepath.Base(script), err)
	}
	return run, nil
}

// redactEchoLimit bounds one echoed [redact] line. The extractor writes these,
// but the audit record still must not be able to carry a paragraph into
// extractor.log. A real line names at most one count per pattern kind and fits
// well inside this.
const redactEchoLimit = 200

// logRedactions surfaces extract.py's [redact] counts on a run that succeeded.
// The child's output is otherwise read only in the failure branch, so the one
// signal that distinguishes a pattern that replaced forty thousand characters
// from one that replaced forty would be discarded on exactly the runs that
// happen unattended. Only the child's stderr is scanned: its stdout is
// model-authored. See docs/transcript-trust-and-redaction.md.
func logRedactions(key, stderr string) {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, "[redact] ") {
			continue
		}
		if bounded, cut := boundEcho(line, redactEchoLimit); cut {
			log.Printf("extract %s: %s…", key, logSafe(bounded))
			continue
		}
		log.Printf("extract %s: %s", key, logSafe(line))
	}
}

// tail returns the last n bytes of s, so a failure log carries the
// extractor's actual error without the whole transcript of its progress.
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
