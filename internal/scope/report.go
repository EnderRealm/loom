package scope

import (
	"errors"
	"os"
	"sort"
	"strings"

	"loom/internal/parse/summary"
	"loom/internal/summaries"
)

// CountedAgent and MinTurns are the sessions Status counts. Harness and smoke
// runs, which are mostly stubs or another agent's, would otherwise name more
// pending scopes and colliding remotes than the projects worked on do. The
// threshold is 3 because the stubs it excludes run one or two turns.
const (
	CountedAgent = summary.AgentClaude
	MinTurns     = 3
)

// Stat is one knowledge scope's state: whether the store holds truths/<Name>/,
// and how many of the counted sessions resolve to it. A stat with Onboarded
// false is a project the store has no scope for, so `loom summarize` keeps no
// project state for it.
type Stat struct {
	Name      string
	Onboarded bool
	Sessions  int
}

// Report is what `loom status` prints about scopes.
type Report struct {
	TruthsDir string
	// TruthsDirExists reports whether that tree was there to read. Carried
	// rather than left to the caller to stat again, so the answer is the one the
	// scopes below were derived from. False means no scope has been onboarded on
	// this machine, which is not the same as no store.
	TruthsDirExists bool
	// Scopes holds every scope the store has, at zero sessions if that is the
	// honest number, and every scope sessions resolve to that the store lacks.
	Scopes []Stat
	// Unresolved is how many counted sessions have no derivable scope at all — no marker
	// naming a scope this store has, and no usable git remote — which no
	// directory fixes.
	Unresolved int
	// Sessions is how many were counted.
	Sessions int
	// Collisions names every scope, onboarded or pending, that more than one
	// distinct remote resolves to, with those remotes.
	Collisions []Collision
}

// Status tallies scopes across the summarized sessions of CountedAgent with at
// least MinTurns turns, whatever their age. Collisions come from the same pass,
// so a pending scope two repos derive is named before its directory exists,
// which is the cheap moment to notice.
//
// A host with no summaries.db is an error rather than an empty tally: the DB
// lives only on the host, and a client reporting zero sessions per scope would
// be stating a number with nothing behind it. A host with the DB and no
// knowledge store reports an empty tally.
func Status() (Report, error) {
	if err := summaries.RequireStore(); err != nil {
		return Report{}, err
	}
	rep := Report{TruthsDir: TruthsDir()}

	counts := map[string]int{}
	onboarded := map[string]bool{}
	remotes := remoteSets{}
	// A tree that isn't there yet has no scopes, which is the same answer as an
	// empty one; the error is kept only to tell those two apart for the report.
	entries, err := os.ReadDir(rep.TruthsDir)
	rep.TruthsDirExists = err == nil
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		onboarded[e.Name()] = true
		// Seeded so a scope that exists and has drawn nothing reads as zero
		// rather than as absent.
		counts[e.Name()] = 0
	}

	sessions, err := summaries.LoadSessionSources()
	if err != nil {
		return Report{}, err
	}
	for _, s := range sessions {
		if s.Agent != string(CountedAgent) || s.TurnCount < MinTurns {
			continue
		}
		rep.Sessions++
		res, err := resolve(s.CwdRaw, s.GitRemote)
		if err != nil {
			var unknown errUnknownScope
			if errors.As(err, &unknown) {
				counts[unknown.scope]++
				remotes.add(unknown.scope, unknown.remote)
				continue
			}
			rep.Unresolved++
			continue
		}
		counts[res.scope]++
		if res.remote != "" {
			remotes.add(res.scope, res.remote)
		}
	}
	rep.Collisions = remotes.collisions()

	for name, n := range counts {
		rep.Scopes = append(rep.Scopes, Stat{Name: name, Onboarded: onboarded[name], Sessions: n})
	}
	sort.Slice(rep.Scopes, func(i, j int) bool { return rep.Scopes[i].Name < rep.Scopes[j].Name })
	return rep, nil
}

// Collision is a scope more than one distinct git remote resolves to. The
// scope is a remote's basename, so github.com/a/tools and github.com/b/tools
// both derive tools and share one namespace; nothing about the merged directory
// says so, which is why the remotes are named. Detection only — the resolution
// is a .loom-project marker in one of the repos (docs/knowledge-scopes.md,
// "Collisions").
type Collision struct {
	Name string
	// Remotes are the remoteKeys, sorted. Print them through EchoRemotes rather
	// than directly: they are client-supplied and unrendered.
	Remotes []string
}

// EchoRemotes renders the remotes for `loom status`, joined for one line. Each
// is bounded and quoted by echoRemote, since a remote never went through
// ValidName.
func (c Collision) EchoRemotes() string {
	out := make([]string, 0, len(c.Remotes))
	for _, remote := range c.Remotes {
		out = append(out, echoRemote(remote))
	}
	return strings.Join(out, ", ")
}

// remoteSets is the distinct remote keys seen per scope.
type remoteSets map[string]map[string]bool

func (r remoteSets) add(scope, remote string) {
	if r[scope] == nil {
		r[scope] = map[string]bool{}
	}
	r[scope][remote] = true
}

// collisions lists every scope holding more than one remote, sorted by name
// with its remotes sorted, so the report reads the same on every run.
func (r remoteSets) collisions() []Collision {
	var out []Collision
	for scope, remotes := range r {
		if len(remotes) < 2 {
			continue
		}
		c := Collision{Name: scope}
		for remote := range remotes {
			c.Remotes = append(c.Remotes, remote)
		}
		sort.Strings(c.Remotes)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
