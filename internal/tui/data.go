package tui

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"loom/internal/config"
	"loom/internal/summaries"
	"loom/internal/tkclient"
	"loom/transport/cursor"

	"github.com/EnderRealm/ticket/v8/pkg/ticket"
)

// Project aggregates session and ticket state for one identity-keyed
// project. Identity precedence: GitRemote > Cwd > slug. Worktrees (e.g.
// Forge's <project>/.claude/worktrees/<branch>) roll up under their
// parent project via GitRemote, so a single Project can span multiple
// slugs and worktrees.
type Project struct {
	Name      string // display name, e.g. "Loom"
	Slug      string // representative slug; one of many in Slugs
	Path      string // local cwd if it resolves to a real directory, else ""
	GitRemote string // origin URL when a meta sidecar / summary row carried one
	Cwd       string // raw cwd from sidecar / summary; authoritative when no remote

	Slugs        []string
	Worktrees    []string // display-only labels parsed from worktree-shaped slugs
	Agents       []string
	SessionCount int
	BytesTotal   int64
	LastActivity time.Time
	PendingBytes int64
	PendingCount int
	Sessions     []Session
	Tickets      *TicketSummary
	// TicketsErr is why no project's tickets could be read, so a nil Tickets
	// beside it is unknown rather than a project with none.
	TicketsErr error

	// Summary metrics rolled up from ~/.loom/summaries.db. Zero when the
	// summarizer hasn't run yet for this project's sessions.
	TurnCount     int
	ToolCallCount int
	ErrorCount    int
	Compactions   int
	TopTools      []summaries.ToolStat
}

// Session is one agent session tied to a project, with both on-disk
// (received) and in-flight (staging/ship) state collapsed into one row.
type Session struct {
	Agent        string
	SessionID    string
	Slug         string // slug the session was captured under (root or worktree)
	Worktree     string // worktree label if the slug is a worktree of the project
	Received     bool
	Staged       bool
	ReceivedSize int64
	StageSize    int64
	ShipCursor   int64
	Pending      int64
	Modified     time.Time

	// Summary metrics from ~/.loom/summaries.db. Zero when the summarizer
	// hasn't processed this session yet (e.g. brand new or DB missing).
	Summary *summaries.SessionMetrics
}

// TicketSummary is the rollup for one project's namespace in the ticket
// store, filtered out of the one snapshot every ticket read shares.
// Complete is false when that snapshot could not account for every ticket in
// the store — an unreadable file, a catalogued namespace with no directory —
// in which case tk derives no epic as done or closed anywhere, and Diagnostics
// says why, one line per cause. The lines follow tk's project-view rule: every
// skip that degrades the epics, from whichever namespace, plus this
// namespace's own. A tk server renders its skips to text, which carries no
// kind to filter on, so there the lines are all of them. Dir is empty there
// too: no local directory holds the namespace.
type TicketSummary struct {
	ProjectName string
	Dir         string
	Total       int
	Status      map[string]int
	Type        map[string]int
	Priority    map[int]int
	OpenTop     []*ticket.Ticket
	Complete    bool
	Diagnostics []string
}

// LoadProjects walks the loom state tree and returns one Project per
// authoritative identity (git remote, then raw cwd, then slug-derived
// key as the legacy fallback), sorted by most-recent activity.
//
// Identity precedence is what makes cross-machine grouping correct:
// `steve/code/loom` and `smacbeth/code/loom` shipped from different
// laptops resolve to the same git remote and roll up into one project.
// Pre-identity sessions (legacy capture, no meta sidecar, no DB row
// yet) fall through to a slug-derived key — splitWorktree collapses
// Forge worktrees back into the parent slug, and a basename-heuristic
// (projectKeyForSlug) handles cross-machine slug variants until those
// sessions are re-shipped under the new wire shape.
func LoadProjects() ([]Project, error) {
	home := config.Home()
	received := filepath.Join(home, "received")
	staging := filepath.Join(home, "transport", "staging")

	// Pull summary metrics first so their identity columns drive the
	// grouping decision, not the slug we're about to walk past.
	summary, _ := summaries.Load()

	// Pre-walk slugs so the legacy basename heuristic can match
	// suffixes against locally-resolved paths. Only consulted when a
	// session has no identity; identity-bearing sessions skip it.
	rootSlugs := map[string]bool{}
	collectSlugs := func(root string) {
		entries, err := os.ReadDir(root)
		if err != nil {
			return
		}
		for _, a := range entries {
			if !a.IsDir() || a.Name() == summaries.ExecutionsAgent || a.Name() == summaries.HostMetricsAgent {
				continue
			}
			slugs, err := os.ReadDir(filepath.Join(root, a.Name()))
			if err != nil {
				continue
			}
			for _, s := range slugs {
				if !s.IsDir() {
					continue
				}
				r, _ := splitDisplayWorktree(s.Name())
				rootSlugs[r] = true
			}
		}
	}
	collectSlugs(received)
	collectSlugs(staging)

	knownBases := map[string]bool{}
	pathByRoot := map[string]string{}
	for r := range rootSlugs {
		p := reconstructPath(r)
		pathByRoot[r] = p
		if p != "" {
			knownBases[strings.ToLower(filepath.Base(p))] = true
		}
	}

	projects := map[string]*Project{}
	// projectKey -> (agent + "\x00" + sessionID) -> session index.
	sessionIdx := map[string]map[string]int{}

	// resolveIdentity returns the authoritative (key, gitRemote, cwd,
	// displayName, localPath) for a session, drawing from summaries.db
	// (preferred) and the on-disk meta sidecar (fallback for sessions
	// the summarizer hasn't folded yet). When neither carries identity
	// it falls back to the legacy slug-basename heuristic so worktrees
	// and cross-machine variants of the same repo still collapse.
	resolveIdentity := func(agent, slug, sid, jsonlPath string) (key, gitRemote, cwd, name, localPath string) {
		if summary != nil {
			if m, ok := summary.BySession[summaries.SessionKey(agent, sid)]; ok {
				if m.GitRemote != "" {
					gitRemote = m.GitRemote
				}
				if m.CwdRaw != "" {
					cwd = m.CwdRaw
				} else if m.Cwd != "" {
					cwd = m.Cwd
				}
			}
		}
		if gitRemote == "" || cwd == "" {
			g, c := readSidecarIdentity(jsonlPath)
			if gitRemote == "" {
				gitRemote = g
			}
			if cwd == "" {
				cwd = c
			}
		}
		switch {
		case gitRemote != "":
			key = "remote:" + summaries.NormalizeRemote(gitRemote)
		case cwd != "":
			key = "cwd:" + cwd
		default:
			// Legacy path: collapse worktrees back into the parent
			// slug, then derive a basename key so cross-machine variants
			// of the same repo still group. Same algorithm the deleted
			// projectKeyFor used; lives here as a fallback only.
			rootSlug, _ := splitDisplayWorktree(slug)
			key = "slug:" + projectKeyForSlug(rootSlug, pathByRoot[rootSlug], rootSlugs, knownBases)
			if path := pathByRoot[rootSlug]; path != "" && localPath == "" {
				localPath = path
			}
		}
		if cwd != "" {
			if fi, err := os.Stat(cwd); err == nil && fi.IsDir() {
				localPath = cwd
			}
		}
		name = displayName(gitRemote, cwd, slug)
		return
	}

	upsert := func(agent, slug, sid, jsonlPath string) (*Project, *Session) {
		key, remote, cwd, name, path := resolveIdentity(agent, slug, sid, jsonlPath)
		p, ok := projects[key]
		if !ok {
			p = &Project{
				Slug:      slug,
				Name:      name,
				Path:      path,
				GitRemote: remote,
				Cwd:       cwd,
			}
			projects[key] = p
			sessionIdx[key] = map[string]int{}
		} else {
			// Patch in fields we learned from a later session in the
			// same group (e.g. the first one had no remote, the second
			// did).
			if p.GitRemote == "" && remote != "" {
				p.GitRemote = remote
			}
			if p.Cwd == "" && cwd != "" {
				p.Cwd = cwd
			}
			if p.Path == "" && path != "" {
				p.Path = path
				p.Name = name
			}
		}
		if !contains(p.Slugs, slug) {
			p.Slugs = append(p.Slugs, slug)
		}
		// Worktree label is display-only now; surface it when the slug
		// shape clearly identifies one (Forge's `.claude/worktrees/foo`
		// convention) so the detail panel can show it.
		if _, wt := splitDisplayWorktree(slug); wt != "" && !contains(p.Worktrees, wt) {
			p.Worktrees = append(p.Worktrees, wt)
		}

		k := agent + "\x00" + sid
		if i, ok := sessionIdx[key][k]; ok {
			return p, &p.Sessions[i]
		}
		_, worktree := splitDisplayWorktree(slug)
		p.Sessions = append(p.Sessions, Session{
			Agent:     agent,
			SessionID: sid,
			Slug:      slug,
			Worktree:  worktree,
		})
		i := len(p.Sessions) - 1
		sessionIdx[key][k] = i
		p.SessionCount++
		if !contains(p.Agents, agent) {
			p.Agents = append(p.Agents, agent)
		}
		return p, &p.Sessions[i]
	}

	if err := walkAgentSlugSessions(received, func(agent, slug, sid, path string, info os.FileInfo) {
		p, s := upsert(agent, slug, sid, path)
		s.Received = true
		s.ReceivedSize = info.Size()
		if info.ModTime().After(s.Modified) {
			s.Modified = info.ModTime()
		}
		p.BytesTotal += info.Size()
		if info.ModTime().After(p.LastActivity) {
			p.LastActivity = info.ModTime()
		}
	}); err != nil {
		return nil, err
	}

	if err := walkAgentSlugSessions(staging, func(agent, slug, sid, path string, info os.FileInfo) {
		p, s := upsert(agent, slug, sid, path)
		s.Staged = true
		s.StageSize = info.Size()
		if info.ModTime().After(s.Modified) {
			s.Modified = info.ModTime()
		}
		ship, _ := cursor.Read(cursor.KindShip, agent, sid)
		s.ShipCursor = ship
		if ship < info.Size() {
			s.Pending = info.Size() - ship
			p.PendingBytes += s.Pending
			p.PendingCount++
		}
		if info.ModTime().After(p.LastActivity) {
			p.LastActivity = info.ModTime()
		}
	}); err != nil {
		return nil, err
	}

	// One reading of the ticket store for every project: an epic's status is
	// derived from children in every namespace, so per-project reads could
	// disagree with each other and with the activity view.
	snap, ticketsErr := LoadTicketSnapshot()

	out := make([]Project, 0, len(projects))
	for _, p := range projects {
		sort.Slice(p.Sessions, func(i, j int) bool {
			return p.Sessions[i].Modified.After(p.Sessions[j].Modified)
		})
		sort.Strings(p.Agents)
		sort.Strings(p.Worktrees)
		sort.Strings(p.Slugs)
		p.Tickets, p.TicketsErr = ticketSummaryFrom(snap, p.Path), ticketsErr
		attachSummary(p, summary)
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SessionCount != out[j].SessionCount {
			return out[i].SessionCount > out[j].SessionCount
		}
		return out[i].LastActivity.After(out[j].LastActivity)
	})
	return out, nil
}

// readSidecarIdentity reads the meta sidecar next to a session JSONL.
// The receiver writes it under received/, the shipper under staging/.
// Missing or malformed sidecar is silent — pre-identity sessions just
// fall back to slug grouping.
func readSidecarIdentity(jsonlPath string) (gitRemote, cwd string) {
	metaPath := strings.TrimSuffix(jsonlPath, ".jsonl") + ".meta.json"
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return "", ""
	}
	var m struct {
		GitRemote string `json:"git_remote"`
		Cwd       string `json:"cwd"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return "", ""
	}
	return m.GitRemote, m.Cwd
}

// displayName picks a human label for a project. Prefers the repo
// basename from a git remote (e.g. "EnderRealm/loom" → "Loom"), then
// the cwd basename, then the slug's last segment.
func displayName(gitRemote, cwd, slug string) string {
	if gitRemote != "" {
		s := summaries.NormalizeRemote(gitRemote)
		// host/owner/repo or owner/repo — take the last component.
		if i := strings.LastIndex(s, "/"); i >= 0 {
			s = s[i+1:]
		}
		if s != "" {
			return titleCase(s)
		}
	}
	if cwd != "" {
		base := filepath.Base(cwd)
		if base != "" && base != "/" && base != "." {
			return titleCase(base)
		}
	}
	body := strings.TrimPrefix(slug, "-")
	parts := strings.Split(body, "-")
	if len(parts) > 0 {
		return titleCase(parts[len(parts)-1])
	}
	return slug
}

// splitDisplayWorktree separates a slug into root + worktree label.
// Forge stores worktrees at <project>/.claude/worktrees/<branch>, which
// sanitizes into "<root>--claude-worktrees-<branch>". Used for display
// labels and as the legacy slug-fallback's pre-collapse step so a
// worktree groups with its parent project even without identity.
func splitDisplayWorktree(slug string) (root, worktree string) {
	const marker = "--claude-worktrees-"
	if i := strings.Index(slug, marker); i > 0 {
		return slug[:i], slug[i+len(marker):]
	}
	return slug, ""
}

// projectKeyForSlug is the legacy basename heuristic used only when a
// session carries no identity (no sidecar, no summary row yet). It
// collapses cross-machine slug variants of the same repo by matching
// trailing path components against basenames learned from
// locally-resolved sibling slugs. Identity-bearing sessions never reach
// this function; once every session has been re-shipped under the new
// wire shape it can be deleted along with reconstructPath.
func projectKeyForSlug(rootSlug, resolvedPath string, allSlugs, knownBases map[string]bool) string {
	if resolvedPath != "" {
		return strings.ToLower(filepath.Base(resolvedPath))
	}
	body := strings.TrimPrefix(rootSlug, "-")
	parts := strings.Split(body, "-")

	// Suffix match against known basenames: e.g. a slug from another
	// machine like "Users-smacbeth-code-forge-data" lines up with
	// "forge-data" learned from a locally-resolved slug.
	for baseLen := len(parts); baseLen >= 1; baseLen-- {
		cand := strings.ToLower(strings.Join(parts[len(parts)-baseLen:], "-"))
		if knownBases[cand] {
			return cand
		}
	}

	// Longest parent-prefix removal: prefix qualifies if it's itself a
	// known root slug (someone ran an agent in that container) or if it
	// prefixes ≥2 other slugs (shared container directory).
	for prefixLen := len(parts) - 1; prefixLen >= 1; prefixLen-- {
		prefix := "-" + strings.Join(parts[:prefixLen], "-")
		if isParentPrefix(prefix, rootSlug, allSlugs) {
			return strings.ToLower(strings.Join(parts[prefixLen:], "-"))
		}
	}

	if len(parts) > 0 {
		return strings.ToLower(parts[len(parts)-1])
	}
	return rootSlug
}

func isParentPrefix(prefix, self string, allSlugs map[string]bool) bool {
	if allSlugs[prefix] && prefix != self {
		return true
	}
	count := 0
	pfx := prefix + "-"
	for s := range allSlugs {
		if s == self {
			continue
		}
		if strings.HasPrefix(s, pfx) {
			count++
			if count >= 2 {
				return true
			}
		}
	}
	return false
}

// reconstructPath inverts the agent-specific slug sanitization. Claude
// replaces '/' with '-'; Codex additionally replaces '.' with '_'. Both
// are lossy: from the slug alone we can't tell whether a '-' was a path
// separator or part of a directory name (e.g. "forge-data"). We try
// every possible split and stop at the first interpretation that
// resolves to a real directory; "" means "this slug came from a
// machine other than this one." Used only by the legacy fallback path.
func reconstructPath(slug string) string {
	body := strings.TrimPrefix(slug, "-")
	parts := strings.Split(body, "-")
	for baseLen := 1; baseLen <= len(parts); baseLen++ {
		prefix := parts[:len(parts)-baseLen]
		base := strings.Join(parts[len(parts)-baseLen:], "-")
		path := "/" + strings.Join(append(prefix, base), "/")
		path = filepath.Clean(path)
		if path == "/" || path == "." {
			continue
		}
		if fi, err := os.Stat(path); err == nil && fi.IsDir() {
			return path
		}
		if strings.Contains(path, "_") {
			alt := strings.ReplaceAll(path, "_", ".")
			if fi, err := os.Stat(alt); err == nil && fi.IsDir() {
				return alt
			}
		}
	}
	return ""
}

// projectName picks a human label. Prefers the basename of the reconstructed
// path (title-cased), falls back to the canonical grouping key.
func projectName(path, key string) string {
	if path != "" {
		if base := filepath.Base(path); base != "" && base != "/" && base != "." {
			return titleCase(base)
		}
	}
	if key != "" {
		return titleCase(key)
	}
	return key
}

// titleCase uppercases the first rune and lowercases the rest. Good enough for
// repo basenames like "forge" or "moo-rs" (which stays "Moo-rs" — intentional;
// we don't try to be clever about mixed-case repo names).
func titleCase(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	if r[0] >= 'a' && r[0] <= 'z' {
		r[0] -= 'a' - 'A'
	}
	return string(r)
}

// walkAgentSlugSessions visits every <root>/<agent>/<slug>/*.jsonl entry.
func walkAgentSlugSessions(root string, fn func(agent, slug, sid, path string, info os.FileInfo)) error {
	agents, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, a := range agents {
		if !a.IsDir() {
			continue
		}
		agent := a.Name()
		// The execution-record registry and host sample logs ship under an
		// agent segment like a transcript but are not sessions of any project.
		if agent == summaries.ExecutionsAgent || agent == summaries.HostMetricsAgent {
			continue
		}
		slugs, err := os.ReadDir(filepath.Join(root, agent))
		if err != nil {
			continue
		}
		for _, s := range slugs {
			if !s.IsDir() {
				continue
			}
			slug := s.Name()
			projectDir := filepath.Join(root, agent, slug)
			err = filepath.WalkDir(projectDir, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() {
					if path != projectDir && agent != "cursor-cli" {
						return filepath.SkipDir
					}
					return nil
				}
				if !strings.HasSuffix(d.Name(), ".jsonl") {
					return nil
				}
				info, err := d.Info()
				if err != nil {
					return nil
				}
				fn(agent, slug, strings.TrimSuffix(d.Name(), ".jsonl"), path, info)
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// TicketSnapshot is one reading of every ticket in every namespace, from the
// local central store or, on a machine in tk's hosted mode, from its tk
// server. Complete is false while tk could not account for every ticket, and
// Diagnostics says why. Namespaces is every namespace read in full.
type TicketSnapshot struct {
	Tickets     []*ticket.Ticket
	Complete    bool
	Namespaces  []string
	Diagnostics []string

	skips  []ticket.FileSkip // a local reading's, which Diagnostics renders
	hosted bool
}

// LoadTicketSnapshot reads every namespace of the tk store once. It is the one
// read behind every ticket view loom renders: the snapshot carries each epic's
// status and Completed already derived from its children across all
// namespaces, so a project rollup and the all-project activity built from the
// same snapshot cannot report an epic differently. It warns nothing to stderr
// — the TUI owns the terminal, and the incompleteness travels in the snapshot
// instead. Tickets read from a tk server carry no body or notes.
func LoadTicketSnapshot() (*TicketSnapshot, error) {
	return readTicketSnapshot(false)
}

// readTicketSnapshot is LoadTicketSnapshot, with the bodies and notes when
// full is set. A local reading always has them.
func readTicketSnapshot(full bool) (*TicketSnapshot, error) {
	server, err := config.HostedTickets()
	if err != nil {
		return nil, err
	}
	if server.URL != "" {
		client, err := tkclient.New(server)
		if err != nil {
			return nil, err
		}
		g, err := client.Graph(full)
		if err != nil {
			return nil, err
		}
		return &TicketSnapshot{
			Tickets:     g.Tickets,
			Complete:    g.Complete,
			Namespaces:  g.Namespaces,
			Diagnostics: g.Diagnostics,
			hosted:      true,
		}, nil
	}
	dir, err := config.CentralTicketsDir()
	if err != nil {
		return nil, err
	}
	snap, err := ticket.NewMultiStore(dir).Snapshot()
	if err != nil {
		return nil, err
	}
	return &TicketSnapshot{
		Tickets:     snap.Tickets,
		Complete:    snap.Complete,
		Namespaces:  snap.Namespaces(),
		Diagnostics: snap.Diagnostics(),
		skips:       snap.Skips,
	}, nil
}

// namespaceFor resolves a project's checkout to its tk namespace and, for a
// local store, the directory holding it. "" when nothing resolves.
func (snap *TicketSnapshot) namespaceFor(projectPath string) (ns, dir string) {
	if snap.hosted {
		ns, _ = tkclient.ProjectForRepo(projectPath)
		return ns, ""
	}
	store, _, err := ticket.ResolveStoreForRepo(projectPath)
	if err != nil || store == nil {
		return "", ""
	}
	return store.Project, store.Dir
}

// ticketSummaryFrom resolves projectPath to its namespace and rolls that
// namespace's slice of the snapshot into a summary. Returns nil without a
// snapshot, when the project can't be resolved (no config entry, no git
// remote, unresolvable path) or when the namespace holds no tickets. An
// incomplete snapshot cannot say a namespace holds none, so there the summary
// is an empty one carrying the diagnostics. IDs stay qualified; ticketIDSuffix
// strips them for display.
func ticketSummaryFrom(snap *TicketSnapshot, projectPath string) *TicketSummary {
	if snap == nil || projectPath == "" {
		return nil
	}
	project, dir := snap.namespaceFor(projectPath)
	if project == "" {
		return nil
	}
	var tickets []*ticket.Ticket
	for _, t := range snap.Tickets {
		if ns, _ := ticket.ParseNamespacedID(t.ID); ns == project {
			tickets = append(tickets, t)
		}
	}
	if len(tickets) == 0 && snap.Complete {
		return nil
	}
	s := &TicketSummary{
		ProjectName: project,
		Dir:         dir,
		Status:      map[string]int{},
		Type:        map[string]int{},
		Priority:    map[int]int{},
		Complete:    snap.Complete,
	}
	if snap.hosted {
		s.Diagnostics = snap.Diagnostics
	}
	for _, skip := range snap.skips {
		if skip.Kind.DegradesEpicStatus() || skip.Project == project {
			s.Diagnostics = append(s.Diagnostics, skipLine(skip))
		}
	}
	for _, t := range tickets {
		s.Total++
		s.Status[string(t.Status)]++
		s.Type[string(t.Type)]++
		s.Priority[t.Priority]++
	}
	// Top-N open/testing/ready tickets, by priority asc then Created asc:
	// ticket.Inbox's order. A testing ticket has landed but is unfinished until
	// a person passes it.
	var open []*ticket.Ticket
	for _, t := range tickets {
		if t.Status == ticket.StatusOpen || t.Status == ticket.StatusTesting || t.Status == ticket.StatusReady {
			open = append(open, t)
		}
	}
	sort.Slice(open, func(i, j int) bool {
		if open[i].Priority != open[j].Priority {
			return open[i].Priority < open[j].Priority
		}
		return open[i].Created.Before(open[j].Created)
	})
	const topN = 5
	if len(open) > topN {
		open = open[:topN]
	}
	s.OpenTop = open
	return s
}

// skipLine renders one snapshot skip as a single diagnostic line, in the
// shape tk's own Snapshot.Diagnostics uses: a namespace skip has no file, so
// it names the namespace alone; the catalog itself is a namespace skip with no
// project. Local because the per-project filter above needs the line for a
// subset of the skips and tk renders only the whole set.
func skipLine(skip ticket.FileSkip) string {
	switch {
	case skip.Kind == ticket.FileSkipNamespace && skip.Project == "":
		return "catalog: " + skip.Error
	case skip.Kind == ticket.FileSkipNamespace:
		return fmt.Sprintf("namespace %q: %s", skip.Project, skip.Error)
	case skip.Project != "":
		return fmt.Sprintf("%q (%s): %s", skip.Project+"/"+skip.File, skip.Kind, skip.Error)
	default:
		return fmt.Sprintf("%q (%s): %s", skip.File, skip.Kind, skip.Error)
	}
}

// TicketActivity is the rolling-window rollup of tickets created and closed
// across every namespace in the tk store, newest-first. Available is false
// when the store or the tk server couldn't be read, so the screen can
// distinguish a genuinely quiet window from a missing store. Complete and
// Diagnostics carry the snapshot's own account of what it could not read (see
// TicketSummary); Namespaces is every namespace it read in full, Root's
// `_root` among them when the catalog activates it — a Root ticket needs no
// repository or session to appear here.
type TicketActivity struct {
	Since       time.Time
	Available   bool
	Complete    bool
	Diagnostics []string
	Namespaces  []string
	Created     []TicketChange
	Closed      []TicketChange
}

// TicketChange is one created or closed ticket. When is the relevant
// timestamp: Created for the created list, Completed for the closed list.
type TicketChange struct {
	ID      string
	Title   string
	Project string
	Status  string
	When    time.Time
}

// LoadTicketActivity reads every ticket across all namespaces in the tk
// store and buckets them by Created/Completed within [now-window, now).
// Completed is tk's authoritative close timestamp (zero for non-terminal
// tickets; for an epic, derived from its latest child). Resilient: an
// unresolvable store yields an empty rollup rather than failing the whole
// screen.
func LoadTicketActivity(window time.Duration) TicketActivity {
	since := time.Now().Add(-window)
	snap, err := LoadTicketSnapshot()
	if err != nil {
		return TicketActivity{Since: since}
	}
	return ticketActivityFrom(snap, since)
}

// ticketActivityFrom is LoadTicketActivity over a snapshot the caller already
// holds, so one reading can feed both this and the per-project summaries.
func ticketActivityFrom(snap *TicketSnapshot, since time.Time) TicketActivity {
	ta := bucketTicketActivity(snap.Tickets, since)
	ta.Complete = snap.Complete
	ta.Diagnostics = snap.Diagnostics
	ta.Namespaces = snap.Namespaces
	return ta
}

// bucketTicketActivity splits a ticket list into the created/closed changes
// that fall within [since, now), newest-first. Pure over its inputs so the
// window/zero-value logic is testable without a real central store.
func bucketTicketActivity(tickets []*ticket.Ticket, since time.Time) TicketActivity {
	ta := TicketActivity{Since: since, Available: true}
	for _, t := range tickets {
		project, _ := ticket.ParseNamespacedID(t.ID)
		if !t.Created.IsZero() && !t.Created.Before(since) {
			ta.Created = append(ta.Created, TicketChange{
				ID: t.ID, Title: t.Title, Project: project,
				Status: string(t.Status), When: t.Created,
			})
		}
		if !t.Completed.IsZero() && !t.Completed.Before(since) {
			ta.Closed = append(ta.Closed, TicketChange{
				ID: t.ID, Title: t.Title, Project: project,
				Status: string(t.Status), When: t.Completed,
			})
		}
	}
	sort.Slice(ta.Created, func(i, j int) bool {
		return ta.Created[i].When.After(ta.Created[j].When)
	})
	sort.Slice(ta.Closed, func(i, j int) bool {
		return ta.Closed[i].When.After(ta.Closed[j].When)
	})
	return ta
}

// attachSummary joins a project's sessions with rows from summaries.db and
// rolls per-session metrics into project-level aggregates. No-op when the
// summary DB isn't available.
func attachSummary(p *Project, d *summaries.View) {
	if d == nil || !d.Available {
		return
	}
	// Per-session lookup.
	for i := range p.Sessions {
		s := &p.Sessions[i]
		if m, ok := d.BySession[summaries.SessionKey(s.Agent, s.SessionID)]; ok {
			s.Summary = m
			p.TurnCount += m.TurnCount
			p.ToolCallCount += m.ToolCallCount
			p.ErrorCount += m.ErrorCount
		}
	}
	// Top tools across the project's slugs (root + worktrees) merged into
	// one ranked list.
	merged := map[string]*summaries.ToolStat{}
	for _, slug := range p.Slugs {
		for _, ts := range d.ToolStats[slug] {
			cur, ok := merged[ts.Kind]
			if !ok {
				cp := ts
				merged[ts.Kind] = &cp
				continue
			}
			cur.TimedCalls += ts.TimedCalls
			cur.TotalMs += ts.TotalMs
			if cur.TimedCalls > 0 {
				cur.AvgMs = (cur.TotalMs + int64(cur.TimedCalls)/2) / int64(cur.TimedCalls)
			}
			cur.Calls += ts.Calls
			cur.Errors += ts.Errors
		}
		p.Compactions += d.CompactionsByProject[slug]
	}
	for _, ts := range merged {
		p.TopTools = append(p.TopTools, *ts)
	}
	sort.Slice(p.TopTools, func(i, j int) bool {
		return p.TopTools[i].Calls > p.TopTools[j].Calls
	})
}

func contains(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

func homeDir() (string, error) {
	return os.UserHomeDir()
}
