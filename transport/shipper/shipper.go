// Package shipper drives the client side of the loom transport: it walks
// agent session files, stages new bytes locally, and ships staged deltas to
// the loom-receiver. Two-stage flow:
//
//  1. Capture: append new source bytes into ~/.loom/transport/staging so we
//     survive the agent cleaning up its own session files.
//  2. Ship: health-check the receiver, then post each staged session's delta
//     with retry+backoff and classified error logging.
//
// Both Once (one tick) and Daemon (in-process ticker) live here; the cobra
// surface in cmd/loom/cmd/shipper.go is a thin wrapper.
package shipper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/config"
	"loom/transport/cursor"
	"loom/transport/internal/notify"
	"loom/transport/internal/source"
	"loom/transport/internal/staging"
	"loom/transport/internal/wire"
)

// ---------- error classification ----------

type errClass string

const (
	classNone   errClass = ""
	classNet    errClass = "net"    // dial/timeout/EOF — retryable
	class5xx    errClass = "5xx"    // server error — retryable
	class4xx    errClass = "4xx"    // client error — NOT retryable
	classResync errClass = "resync" // 409 — handled by cursor correction
	classIO     errClass = "io"     // local file/cursor error
	classPolicy errClass = "policy" // redirect to a refused transport — NOT retryable
)

type httpError struct {
	status int
	body   string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("status %d: %s", e.status, e.body)
}

func classify(err error) errClass {
	if err == nil {
		return classNone
	}
	// Ahead of the net.Error check: the *url.Error around a CheckRedirect
	// refusal satisfies net.Error, and retrying cannot change the answer.
	if errors.Is(err, ErrTransportRefused) {
		return classPolicy
	}
	var re *wire.ResyncError
	if errors.As(err, &re) {
		return classResync
	}
	var he *httpError
	if errors.As(err, &he) {
		switch {
		case he.status >= 500:
			return class5xx
		case he.status >= 400:
			return class4xx
		}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return classNet
	}
	if isNetError(err) {
		return classNet
	}
	return classIO
}

func isNetError(err error) bool {
	msg := err.Error()
	for _, s := range []string{"connection refused", "no such host", "EOF", "broken pipe", "i/o timeout", "connect: "} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// ---------- once ----------

type tickCounts struct {
	captured      int
	captureFailed int
	shipped       int
	skipped       int
	failed        int
	byClass       map[errClass]int
	// pending is what the ship pass left not fully shipped, measured as
	// pendingSessions does; nil when staging could not be listed.
	pending map[string]bool
}

func (t *tickCounts) addFail(c errClass) {
	t.failed++
	if t.byClass == nil {
		t.byClass = map[errClass]int{}
	}
	t.byClass[c]++
}

func (t tickCounts) classBreakdown() string {
	if len(t.byClass) == 0 {
		return ""
	}
	parts := []string{}
	for _, c := range []errClass{classNet, class5xx, class4xx, classIO, classPolicy} {
		if n := t.byClass[c]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", c, n))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " ")
}

// Once executes one capture+ship pass. Holds the file lock for the pass so
// a concurrent Daemon and a manual `loom shipper once` don't race on
// staging or cursors. Errors are logged but not returned: the caller is
// the launchd job, and a non-zero exit there triggers KeepAlive respawn
// which we don't want for a normal failed tick.
func Once() {
	unlock, err := acquireLock()
	if err != nil {
		fmt.Fprintln(os.Stderr, "another shipper is running, skipping")
		return
	}
	defer unlock()

	cfg, err := LoadConfig()
	if err != nil {
		log.Printf("fail stage=config err=%q", err)
		recordConfigFailure()
		return
	}
	state := loadNotifyState()
	if cfg.AllowPlaintextTranscriptsAndToken {
		log.Printf("warn stage=config %s is set: transcripts and the bearer token may cross the network unencrypted", allowPlaintextKey)
	}

	if err := cursor.Migrate(); err != nil {
		log.Printf("fail stage=migrate err=%q", err)
	}

	counts := tickCounts{}
	now := time.Now().UTC()

	capturePass(cfg, &counts)

	healthErr := healthCheck(cfg)
	var shipSummary string
	if healthErr != nil {
		hClass := classify(healthErr)
		log.Printf("fail stage=healthcheck class=%s err=%q", hClass, healthErr)
		if pending, _ := pendingSessions(seen.shipped); pending != nil {
			state.PendingSessions = pending
		}
		maybeNotify(cfg, state, notify.Event{
			Kind:    notify.KindReceiverDown,
			Title:   "loom-shipper: receiver unavailable",
			Summary: fmt.Sprintf("Receiver unreachable (%s)", hClass),
			Now:     now,
		})
		shipSummary = "ship-skipped"
	} else {
		state.LastSuccessTS = now

		shipPass(cfg, &counts)
		if counts.pending != nil {
			state.PendingSessions = counts.pending
		}
		shipSummary = fmt.Sprintf("shipped=%d skipped=%d failed=%d%s",
			counts.shipped, counts.skipped, counts.failed, counts.classBreakdown())

		if counts.failed > 0 {
			maybeNotify(cfg, state, notify.Event{
				Kind:    notify.KindShipFailed,
				Title:   "loom-shipper: ship failures",
				Summary: fmt.Sprintf("%d session%s failed to ship (%s)", counts.failed, pluralS(counts.failed), classSummary(counts.byClass)),
				Now:     now,
			})
		} else if counts.captureFailed == 0 {
			maybeNotify(cfg, state, notify.Event{
				Kind:    notify.KindRecovered,
				Title:   "loom-shipper: recovered",
				Summary: "Shipping is healthy again",
				Now:     now,
			})
		}
	}

	if counts.captureFailed > 0 {
		maybeNotify(cfg, state, notify.Event{
			Kind:    notify.KindLocalError,
			Title:   "loom-shipper: local error",
			Summary: fmt.Sprintf("%d session%s failed to capture", counts.captureFailed, pluralS(counts.captureFailed)),
			Now:     now,
		})
	}

	state.FailureActive = healthErr != nil || counts.failed > 0 || counts.captureFailed > 0
	if err := state.Save(); err != nil {
		log.Printf("fail stage=notify-save err=%q", err)
	}

	log.Printf("done captured=%d capture-failed=%d %s pending=%d",
		counts.captured, counts.captureFailed, shipSummary, len(state.PendingSessions))
}

// loadNotifyState returns an empty state when the recorded one is unreadable,
// so that a damaged file does not stop a pass from recording its outcome.
func loadNotifyState() *notify.State {
	state, err := notify.LoadState()
	if err != nil {
		log.Printf("fail stage=notify-load err=%q", err)
		return &notify.State{PendingSessions: map[string]bool{}}
	}
	return state
}

// recordConfigFailure marks a failure outstanding and keeps the rest of the
// notify state. The caller holds the shipper lock. No notification:
// notify_on_failure is in the config that did not load.
func recordConfigFailure() {
	state := loadNotifyState()
	state.FailureActive = true
	if err := state.Save(); err != nil {
		log.Printf("fail stage=notify-save err=%q", err)
	}
}

// Daemon runs Once on a ticker driven by Config.Interval. Designed to run
// as a launchd KeepAlive job so the kernel respawns us on crash; we sleep
// between ticks ourselves rather than relying on launchd's StartInterval,
// which dasd coalesces aggressively.
//
// Cancellable via SIGINT / SIGTERM through the supplied context.
func Daemon(ctx context.Context) error {
	cfg, err := LoadConfig()
	if err != nil {
		// No tick will run to record this. A shipper already holding the lock
		// records its own outcome.
		if unlock, lockErr := acquireLock(); lockErr != nil {
			log.Printf("fail stage=lock err=%q", lockErr)
		} else {
			recordConfigFailure()
			unlock()
		}
		return err
	}
	d := cfg.Interval()
	log.Printf("daemon starting interval=%s", d)

	var fullPassAt time.Time
	tick := func() {
		if time.Since(fullPassAt) >= fullPassInterval {
			forgetSeen()
			fullPassAt = time.Now()
		}
		Once()
	}

	// Run once immediately so the agent gets fresh data on launchd's first
	// spawn, then settle into the ticker cadence.
	tick()

	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("daemon shutdown requested")
			return nil
		case <-t.C:
			tick()
		}
	}
}

// ---------- capture pass ----------

func capturePass(cfg *Config, counts *tickCounts) {
	adapters := source.Adapters()
	if cfg.HostMetricsLog != "" {
		adapters = append(adapters, source.HostMetrics(cfg.HostMetricsLog))
	}
	captureAdapters(counts, adapters)
}

func captureAdapters(counts *tickCounts, adapters []source.Adapter) {
	// One git-remote resolution per cwd per tick. Saves a fork+exec per
	// session when many sessions share the same repo.
	gitCache := map[string]string{}

	for _, ad := range adapters {
		agent := ad.Agent()
		sessions, err := ad.List()
		if err != nil {
			log.Printf("fail stage=capture agent=%s class=io err=%q", agent, err)
			counts.captureFailed++
		}
		for _, s := range sessions {
			if agent == source.ExecutionsAgent {
				project, err := registryDestination(s.Project)
				if err != nil {
					log.Printf("fail stage=capture agent=%s err=%q", agent, err)
					counts.captureFailed++
					continue
				}
				s.Project = project
			}
			if snapshot, ok := ad.(source.SnapshotAdapter); ok {
				captureSnapshot(snapshot, s, gitCache, counts)
				continue
			}
			if agent == source.HostMetricsAgent {
				captureFollowed(s, counts)
				continue
			}
			// A subagent gets its own cursor, namespaced under its parent.
			key := s.Key()
			parent := s.ParentID()
			seenKey := agent + "/" + key
			staged := stagedSession{version: s.Version, path: s.Path, project: s.Project, cwd: s.Cwd}
			if alreadyStaged(seenKey, staged) {
				continue
			}
			from, err := cursor.Read(cursor.KindSource, agent, key)
			if err != nil {
				log.Printf("fail stage=capture agent=%s project=%s session=%s parent=%s class=io err=%q",
					agent, s.Project, s.SessionID, parent, err)
				counts.captureFailed++
				continue
			}
			data, to, err := source.ReadDeltaBytes(s.Path, from)
			if err != nil {
				log.Printf("fail stage=capture agent=%s project=%s session=%s parent=%s class=io err=%q",
					agent, s.Project, s.SessionID, parent, err)
				counts.captureFailed++
				continue
			}
			// Refresh the dispatch sidecar ahead of the no-new-bytes
			// short-circuit: Claude Code can write it after the transcript's
			// bytes were captured, and shipOne only carries a sidecar
			// alongside a delta. That covers a sidecar landing while captured
			// bytes are still unshipped (a lagging or failed ship pass), not
			// one landing after the last delta shipped — that one refreshes
			// staging and never reaches the receiver. WriteSubagent skips the
			// rewrite when nothing changed; the session's Version covers the
			// source sidecar, so it is called only when that may have moved.
			sidecarWritten := true
			if s.Subagent != nil {
				if err := staging.WriteSubagent(agent, s.Project, parent, s.SessionID, staging.Subagent{
					ParentSessionID: s.Subagent.ParentSessionID,
					AgentType:       s.Subagent.AgentType,
					Description:     s.Subagent.Description,
					ToolUseID:       s.Subagent.ToolUseID,
					SpawnDepth:      s.Subagent.SpawnDepth,
				}); err != nil {
					log.Printf("fail stage=capture agent=%s project=%s session=%s parent=%s class=io err=%q (subagent meta)",
						agent, s.Project, s.SessionID, parent, err)
					sidecarWritten = false
				}
			}
			if len(data) == 0 {
				if sidecarWritten {
					markStaged(seenKey, staged)
				}
				continue
			}
			if err := staging.Append(agent, s.Project, parent, s.SessionID, data); err != nil {
				log.Printf("fail stage=capture agent=%s project=%s session=%s parent=%s class=io err=%q (append)",
					agent, s.Project, s.SessionID, parent, err)
				counts.captureFailed++
				continue
			}
			// Refresh the identity sidecar on every successful capture
			// so receiver and downstream readers see the latest cwd /
			// git remote even if the working tree was moved.
			if s.Cwd != "" {
				remote, ok := gitCache[s.Cwd]
				if !ok {
					remote = resolveGitRemote(s.Cwd)
					gitCache[s.Cwd] = remote
				}
				if err := staging.WriteIdentity(agent, s.Project, parent, s.SessionID, staging.Identity{
					GitRemote: remote,
					Cwd:       s.Cwd,
					RootSlug:  s.Project,
				}); err != nil {
					log.Printf("fail stage=capture agent=%s project=%s session=%s parent=%s class=io err=%q (meta)",
						agent, s.Project, s.SessionID, parent, err)
				}
			}
			if err := cursor.Write(cursor.KindSource, agent, key, to); err != nil {
				log.Printf("fail stage=capture agent=%s project=%s session=%s parent=%s class=io err=%q (cursor)",
					agent, s.Project, s.SessionID, parent, err)
				counts.captureFailed++
				continue
			}
			log.Printf("capture agent=%s project=%s session=%s parent=%s bytes=%d offset=%d→%d",
				agent, s.Project, s.SessionID, parent, len(data), from, to)
			counts.captured++
			// The version predates the read, so bytes it did not cover move
			// the next pass's version and are read then.
			if sidecarWritten {
				markStaged(seenKey, staged)
			}
		}
	}
}

// resolveGitRemote runs `git -C cwd remote get-url origin`. Returns the
// trimmed URL on success, "" on any failure (no repo, no origin remote,
// git not installed, cwd doesn't exist). Best effort — the receiver
// persists whatever identity we send; missing remote just means project
// grouping falls back to cwd.
func resolveGitRemote(cwd string) string {
	if cwd == "" {
		return ""
	}
	cmd := exec.Command("git", "-C", cwd, "remote", "get-url", "origin")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ---------- ship pass ----------

// shipPass ships every staged delta, then leaves in counts.pending what is
// still not fully shipped, so the tick needs no second walk to count it.
func shipPass(cfg *Config, counts *tickCounts) {
	agents, err := staging.AgentDirs()
	if err != nil {
		log.Printf("fail stage=ship class=io err=%q", err)
		counts.addFail(classIO)
		return
	}
	counts.pending = map[string]bool{}
	for _, agent := range agents {
		entries, err := staging.List(agent)
		if err != nil {
			log.Printf("fail stage=ship agent=%s class=io err=%q", agent, err)
			counts.addFail(classIO)
			continue
		}
		ship := func(e staging.Entry) { shipOne(cfg, e, counts) }
		if agent == source.ExecutionsAgent && len(entries) > 0 {
			if _, err := registryDestination(entries[0].Project); err != nil {
				log.Printf("fail stage=ship agent=%s err=%q", agent, err)
				counts.addFail(classIO)
				ship = nil
			}
		}
		skipped, _ := visitStaged(agent, entries, seen.shipped, ship, counts.pending)
		if ship != nil {
			counts.skipped += skipped
		}
	}
}

// visitStaged hands ship, when it is non-nil, each of one agent's staged
// transcripts not known to be fully shipped, then adds to pending each that is
// not, by the measure pendingSessions documents. known maps a staging path to
// the StatVersion it was last found fully shipped at, and is kept current; a
// nil known reads every transcript. It returns how many it skipped as known,
// and what could not be read.
func visitStaged(agent string, entries []staging.Entry, known map[string]string, ship func(staging.Entry), pending map[string]bool) (int, error) {
	occurrences := map[string]int{}
	for _, e := range entries {
		occurrences[e.Key()]++
	}
	skipped := 0
	var errs []error
	for _, e := range entries {
		key := notify.SessionKey(agent, e.Key())
		// Transcripts sharing a key share one ship cursor, which shipping
		// either moves, so neither is ever known shipped.
		shared := occurrences[e.Key()] > 1
		version := ""
		if known != nil && !shared {
			// Taken before the ship: bytes staged after it move the version.
			version = source.StatVersion(e.Path)
			if version != "" && known[e.Path] == version {
				skipped++
				continue
			}
		}
		if ship != nil {
			ship(e)
		}
		size, sizeErr := source.Size(e.Path)
		shipOff, cursorErr := cursor.Read(cursor.KindShip, agent, e.Key())
		if err := errors.Join(sizeErr, cursorErr); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
		if sizeErr != nil || cursorErr != nil || shipOff != size || shared {
			pending[key] = true
			if known != nil {
				delete(known, e.Path)
			}
			continue
		}
		if version != "" {
			known[e.Path] = version
		}
	}
	return skipped, errors.Join(errs...)
}

func shipOne(cfg *Config, e staging.Entry, counts *tickCounts) {
	key := e.Key()
	parent := e.ParentID()
	from, err := cursor.Read(cursor.KindShip, e.Agent, key)
	if err != nil {
		log.Printf("fail stage=ship agent=%s project=%s session=%s parent=%s class=io err=%q (cursor read)",
			e.Agent, e.Project, e.SessionID, parent, err)
		counts.addFail(classIO)
		return
	}
	lines, to, err := source.ReadDelta(e.Path, from)
	if err != nil {
		log.Printf("fail stage=ship agent=%s project=%s session=%s parent=%s class=io err=%q (read staging)",
			e.Agent, e.Project, e.SessionID, parent, err)
		counts.addFail(classIO)
		return
	}
	if len(lines) == 0 {
		counts.skipped++
		return
	}
	e = staging.ReadSidecars(e)
	req := wire.IngestRequest{
		Agent:      e.Agent,
		Project:    e.Project,
		SessionID:  e.SessionID,
		FromOffset: from,
		ToOffset:   to,
		Lines:      lines,
	}
	if e.Identity != (staging.Identity{}) {
		req.ProjectIdentity = &wire.ProjectIdentity{
			GitRemote: e.Identity.GitRemote,
			Cwd:       e.Identity.Cwd,
			RootSlug:  e.Identity.RootSlug,
		}
	}
	if e.Subagent != nil {
		req.Subagent = &wire.Subagent{
			ParentSessionID: e.Subagent.ParentSessionID,
			AgentType:       e.Subagent.AgentType,
			Description:     e.Subagent.Description,
			ToolUseID:       e.Subagent.ToolUseID,
			SpawnDepth:      e.Subagent.SpawnDepth,
		}
	}
	accepted, err := postIngestWithRetry(cfg, req, e)
	if err != nil {
		class := classify(err)
		var resyncErr *wire.ResyncError
		if errors.As(err, &resyncErr) {
			log.Printf("resync agent=%s project=%s session=%s parent=%s cursor=%d→%d (server expects %d: %s)",
				e.Agent, e.Project, e.SessionID, parent, from, resyncErr.ExpectedFrom, resyncErr.ExpectedFrom, resyncErr.Detail)
			if wErr := cursor.Write(cursor.KindShip, e.Agent, key, resyncErr.ExpectedFrom); wErr != nil {
				log.Printf("fail stage=ship agent=%s project=%s session=%s parent=%s class=io err=%q (cursor resync write)",
					e.Agent, e.Project, e.SessionID, parent, wErr)
				counts.addFail(classIO)
			}
			return
		}
		log.Printf("fail stage=ship agent=%s project=%s session=%s parent=%s class=%s offset=%d→%d lines=%d err=%q",
			e.Agent, e.Project, e.SessionID, parent, class, from, to, len(lines), err)
		counts.addFail(class)
		return
	}
	if err := cursor.Write(cursor.KindShip, e.Agent, key, accepted); err != nil {
		log.Printf("fail stage=ship agent=%s project=%s session=%s parent=%s class=io err=%q (cursor write)",
			e.Agent, e.Project, e.SessionID, parent, err)
		counts.addFail(classIO)
		return
	}
	log.Printf("ship agent=%s project=%s session=%s parent=%s offset=%d→%d lines=%d",
		e.Agent, e.Project, e.SessionID, parent, from, accepted, len(lines))
	counts.shipped++
}

func postIngestWithRetry(cfg *Config, req wire.IngestRequest, e staging.Entry) (int64, error) {
	parent := e.ParentID()
	backoffs := []time.Duration{0, 500 * time.Millisecond, 2 * time.Second}
	var lastErr error
	for attempt := 0; attempt < len(backoffs); attempt++ {
		if d := jitter(backoffs[attempt]); d > 0 {
			time.Sleep(d)
		}
		accepted, err := postIngest(cfg, req)
		if err == nil {
			return accepted, nil
		}
		lastErr = err
		class := classify(err)
		if class != classNet && class != class5xx {
			return 0, err
		}
		if attempt+1 < len(backoffs) {
			log.Printf("retry agent=%s project=%s session=%s parent=%s class=%s attempt=%d/%d err=%q",
				e.Agent, e.Project, e.SessionID, parent, class, attempt+1, len(backoffs), err)
		}
	}
	return 0, lastErr
}

func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	factor := 0.7 + rand.Float64()*0.6
	return time.Duration(float64(d) * factor)
}

func postIngest(cfg *Config, req wire.IngestRequest) (int64, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	url := strings.TrimRight(cfg.ServerURL, "/") + "/v1/ingest"
	httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if cfg.AuthToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	}
	resp, err := cfg.httpClient(30 * time.Second).Do(httpReq)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		var ie wire.IngestError
		if err := json.NewDecoder(resp.Body).Decode(&ie); err == nil && ie.ExpectedFrom != nil {
			return 0, &wire.ResyncError{
				ExpectedFrom: *ie.ExpectedFrom,
				Detail:       ie.Error,
			}
		}
		b, _ := io.ReadAll(resp.Body)
		return 0, &httpError{status: 409, body: strings.TrimSpace(string(b))}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return 0, &httpError{status: resp.StatusCode, body: strings.TrimSpace(string(b))}
	}
	var out wire.IngestResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("decode response: %w", err)
	}
	return out.AcceptedToOffset, nil
}

func healthCheck(cfg *Config) error {
	url := strings.TrimRight(cfg.ServerURL, "/") + "/healthz"
	resp, err := cfg.httpClient(2 * time.Second).Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return &httpError{status: resp.StatusCode, body: strings.TrimSpace(string(b))}
	}
	return nil
}

// httpClient holds every redirect hop to the transport rule server_url
// passed: a same-host redirect keeps the Authorization header, and a 307 or
// 308 re-sends the body, so https redirected to http would otherwise leak
// both. A CheckRedirect replaces the default policy, so it carries the
// default's hop limit too.
func (c *Config) httpClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return checkTransport(req.URL, c.AllowPlaintextTranscriptsAndToken)
		},
	}
}

// ---------- notifier helpers ----------

func refreshPending(state *notify.State) {
	// Best effort: what could be listed replaces the last count, and only a
	// staging dir that can't be read at all leaves it standing.
	if pending, _ := pendingSessions(nil); pending != nil {
		state.PendingSessions = pending
	}
}

// pendingSessions returns the staged sessions not fully shipped: those whose
// ship cursor is not at the staged file's size, and every one of two or more
// sharing a key. A non-nil error means the set is not a measurement: an agent
// whose staging could not be listed is missing from it, a session whose size
// or ship cursor could not be read is in it on no evidence, and it is nil when
// the staging dir itself could not be listed. known is as visitStaged takes
// it; a caller measuring from disk passes nil.
func pendingSessions(known map[string]string) (map[string]bool, error) {
	pending := map[string]bool{}
	agents, err := staging.AgentDirs()
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, agent := range agents {
		entries, err := staging.List(agent)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := visitStaged(agent, entries, known, nil, pending); err != nil {
			errs = append(errs, err)
		}
	}
	return pending, errors.Join(errs...)
}

func maybeNotify(cfg *Config, state *notify.State, ev notify.Event) {
	cooldown := time.Duration(cfg.NotifyCooldownMinutes) * time.Minute
	emitted, err := state.Maybe(cfg.NotifyEnabled(), cooldown, ev)
	if err != nil {
		log.Printf("fail stage=notify kind=%s err=%q", ev.Kind, err)
		return
	}
	if emitted {
		log.Printf("notify kind=%s title=%q", ev.Kind, ev.Title)
	}
}

func classSummary(byClass map[errClass]int) string {
	if len(byClass) == 0 {
		return "unknown"
	}
	parts := []string{}
	for _, c := range []errClass{classNet, class5xx, class4xx, classIO, classPolicy} {
		if n := byClass[c]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", c, n))
		}
	}
	return strings.Join(parts, " ")
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// ---------- lock ----------

// AgentLabel is the launchd label for the shipper. Exposed so the install
// path can name its plist consistently with what Daemon expects.
const AgentLabel = "com.loom.shipper"

func lockPath() string {
	return filepath.Join(config.TransportDir(), "shipper.lock")
}

// acquireLock takes the non-blocking exclusive lock and returns its release.
// flock locks belong to the open file description, so a second open in the
// same process conflicts with the first: the lock has to be released at the
// end of each pass, or the daemon's next tick is refused as another shipper
// until the leaked descriptor is finalized.
func acquireLock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath()), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// LastSync is when the shipper last reached the receiver, per the notify
// state file; false when no state is recorded or no tick has succeeded.
func LastSync() (time.Time, bool) {
	state, err := notify.LoadState()
	if err != nil || state.LastSuccessTS.IsZero() {
		return time.Time{}, false
	}
	return state.LastSuccessTS, true
}

// SyncHealth is the last sync, backlog and outstanding failure PrintHealth
// reports. A nil UnshippedSessions or FailureActive could not be read. A nil
// LastSuccess is no successful sync recorded, or unreadable when FailureActive
// is nil too: both come from the notify state.
type SyncHealth struct {
	LastSuccess       *time.Time
	UnshippedSessions *int
	FailureActive     *bool
}

// ReadSyncHealth returns what could be read beside an error naming what could
// not. Unlike PrintHealth it never reports a count it could not measure.
func ReadSyncHealth() (SyncHealth, error) {
	var h SyncHealth
	state, stateErr := notify.LoadState()
	if stateErr != nil {
		stateErr = fmt.Errorf("read notify state: %w", stateErr)
	} else {
		h.FailureActive = &state.FailureActive
		if !state.LastSuccessTS.IsZero() {
			h.LastSuccess = &state.LastSuccessTS
		}
	}
	pending, pendingErr := pendingSessions(nil)
	if pendingErr != nil {
		pendingErr = fmt.Errorf("count unshipped sessions: %w", pendingErr)
	} else {
		n := len(pending)
		h.UnshippedSessions = &n
	}
	return h, errors.Join(stateErr, pendingErr)
}

// Uncaptured is what PrintHealth's uncaptured sessions line reports: source
// sessions holding bytes not yet captured into staging, and those bytes. Both
// are nil when the reading could not be taken.
type Uncaptured struct {
	Sessions *int
	Bytes    *int64
}

// ReadUncaptured returns the uncaptured reading, or an error naming what could
// not be read. Unlike PrintHealth it never reports a count it could not
// measure: one unreadable adapter or session voids both figures.
func ReadUncaptured() (Uncaptured, error) {
	uncap, err := countUncapturedSessions()
	if err != nil {
		return Uncaptured{}, fmt.Errorf("count uncaptured sessions: %w", err)
	}
	n, b := sumSessions(uncap), sumBytes(uncap)
	return Uncaptured{Sessions: &n, Bytes: &b}, nil
}

// ---------- health printer ----------

// PrintHealth surfaces the same info carried in failure notifications: when
// the shipper last succeeded, how many sessions are unsynced, and which
// kind of failure (if any) is currently outstanding. `loom status` calls it.
func PrintHealth(w io.Writer) error {
	state, err := notify.LoadState()
	if err != nil {
		return fmt.Errorf("read notify state: %w", err)
	}
	refreshPending(state)
	now := time.Now().UTC()

	if state.LastSuccessTS.IsZero() {
		fmt.Fprintln(w, "  last successful sync: never")
	} else {
		fmt.Fprintf(w, "  last successful sync: %s (%s ago)\n",
			state.LastSuccessTS.Local().Format("2006-01-02 15:04:05 MST"),
			notify.FormatDuration(now.Sub(state.LastSuccessTS)))
	}

	pending := len(state.PendingSessions)
	if pending == 0 {
		fmt.Fprintln(w, "  unshipped sessions:   0")
	} else {
		fmt.Fprintf(w, "  unshipped sessions:   %d\n", pending)
		printPendingByProject(w, state.PendingSessions)
	}

	captured, captureErr := cursor.Read(cursor.KindSource, source.ExecutionsAgent, registrySession)
	shipped, shipErr := cursor.Read(cursor.KindShip, source.ExecutionsAgent, registrySession)
	if captureErr == nil && shipErr == nil && captured > shipped {
		fmt.Fprintf(w, "  unshipped registry:   %d captured bytes (%s)\n", captured-shipped, humanBytes(captured-shipped))
	}
	// Best effort, as refreshPending: what could be read is shown.
	uncap, _ := countUncapturedSessions()
	if len(uncap) == 0 {
		fmt.Fprintln(w, "  uncaptured sessions:  0")
	} else {
		fmt.Fprintf(w, "  uncaptured sessions:  %d (%s not yet captured)\n",
			sumSessions(uncap), humanBytes(sumBytes(uncap)))
		sort.Slice(uncap, func(i, j int) bool {
			if uncap[i].agent != uncap[j].agent {
				return uncap[i].agent < uncap[j].agent
			}
			return uncap[i].project < uncap[j].project
		})
		for _, c := range uncap {
			fmt.Fprintf(w, "    %s / %s: %d session%s, %s\n",
				c.agent, c.project, c.sessions, pluralS(c.sessions), humanBytes(c.bytes))
		}
	}

	if state.LastNotifiedTS.IsZero() {
		fmt.Fprintln(w, "  last notification:    none")
	} else {
		fmt.Fprintf(w, "  last notification:    %s at %s (%s ago)\n",
			state.LastNotifiedKind,
			state.LastNotifiedTS.Local().Format("2006-01-02 15:04:05 MST"),
			notify.FormatDuration(now.Sub(state.LastNotifiedTS)))
	}

	if state.FailureActive {
		fmt.Fprintln(w, "  failure active:       yes (next healthy tick clears it)")
	} else {
		fmt.Fprintln(w, "  failure active:       no")
	}
	return nil
}

type uncapturedBucket struct {
	agent    string
	project  string
	sessions int
	bytes    int64
}

// countUncapturedSessions buckets the source bytes not yet captured by agent
// and project. A non-nil error means the buckets are not a measurement: an
// adapter that could not be listed may be missing sessions, a session whose
// size, snapshot or staging could not be read is left out, and one whose
// source cursor could not be read is counted from offset 0. A snapshot session
// is read only when its capture record does not already cover it. Adapters are
// independent and list separately, so they are read concurrently.
func countUncapturedSessions() ([]uncapturedBucket, error) {
	adapters := source.Adapters()
	buckets := make([][]uncapturedBucket, len(adapters))
	errs := make([]error, len(adapters))
	var wg sync.WaitGroup
	for i, ad := range adapters {
		wg.Go(func() { buckets[i], errs[i] = countUncapturedAdapter(ad) })
	}
	wg.Wait()
	var out []uncapturedBucket
	for _, b := range buckets {
		out = append(out, b...)
	}
	return out, errors.Join(errs...)
}

// countUncapturedAdapter buckets one adapter's sessions by project.
func countUncapturedAdapter(ad source.Adapter) ([]uncapturedBucket, error) {
	byProject := map[string]*uncapturedBucket{}
	agent := ad.Agent()
	var errs []error
	sessions, err := ad.List()
	if err != nil {
		log.Printf("fail stage=status agent=%s class=io err=%q", agent, err)
		errs = append(errs, fmt.Errorf("list %s sessions: %w", agent, err))
	}
	for _, s := range sessions {
		var size, off int64
		var err error
		if snapshot, ok := ad.(source.SnapshotAdapter); ok {
			if staging.SnapshotCaptured(agent, s.Project, s.ParentID(), s.SessionID, s.Version) {
				continue
			}
			var records []source.SnapshotRecord
			records, err = snapshot.ReadSnapshot(s)
			if err == nil {
				size, err = staging.SnapshotPending(staging.Path(agent, s.Project, s.ParentID(), s.SessionID), records)
			}
		} else {
			size, err = source.Size(s.Path)
			var cursorErr error
			off, cursorErr = cursor.Read(cursor.KindSource, agent, s.Key())
			if cursorErr != nil {
				errs = append(errs, fmt.Errorf("%s: %w", notify.SessionKey(agent, s.Key()), cursorErr))
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", notify.SessionKey(agent, s.Key()), err))
			continue
		}
		if size <= off {
			continue
		}
		b, ok := byProject[s.Project]
		if !ok {
			b = &uncapturedBucket{agent: agent, project: s.Project}
			byProject[s.Project] = b
		}
		b.sessions++
		b.bytes += size - off
	}
	out := make([]uncapturedBucket, 0, len(byProject))
	for _, b := range byProject {
		out = append(out, *b)
	}
	return out, errors.Join(errs...)
}

func sumSessions(bs []uncapturedBucket) int {
	n := 0
	for _, b := range bs {
		n += b.sessions
	}
	return n
}

func sumBytes(bs []uncapturedBucket) int64 {
	var n int64
	for _, b := range bs {
		n += b.bytes
	}
	return n
}

func humanBytes(n int64) string {
	const (
		kb = 1024
		mb = 1024 * 1024
		gb = 1024 * 1024 * 1024
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func printPendingByProject(w io.Writer, pending map[string]bool) {
	type bucket struct {
		agent, project string
	}
	counts := map[bucket]int{}

	agents := map[string]bool{}
	for k := range pending {
		if i := strings.IndexByte(k, '/'); i > 0 {
			agents[k[:i]] = true
		}
	}

	projectOf := map[string]string{}
	for agent := range agents {
		entries, err := staging.List(agent)
		if err != nil {
			continue
		}
		for _, e := range entries {
			projectOf[notify.SessionKey(e.Agent, e.Key())] = e.Project
		}
	}

	for k := range pending {
		i := strings.IndexByte(k, '/')
		if i <= 0 {
			counts[bucket{"(unknown)", "(unknown)"}]++
			continue
		}
		agent := k[:i]
		project := projectOf[k]
		if project == "" {
			project = "(unknown project)"
		}
		counts[bucket{agent, project}]++
	}

	keys := make([]bucket, 0, len(counts))
	for b := range counts {
		keys = append(keys, b)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].agent != keys[j].agent {
			return keys[i].agent < keys[j].agent
		}
		return keys[i].project < keys[j].project
	})

	for _, b := range keys {
		fmt.Fprintf(w, "    %s / %s: %d\n", b.agent, b.project, counts[b])
	}
}
