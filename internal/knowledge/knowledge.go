// Package knowledge loads the durable truth/decision corpus under
// ~/.loom/knowledge/ and ranks artifacts by relevance to a ticket. The
// loader is shared by the TUI candidate-review screen and the `loom
// relevant` command; both read the same on-disk shape.
package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"loom/internal/config"
)

// Artifact is one truth, decision or ticket file under ~/.loom/knowledge/.
// Both validated artifacts (truths/<scope>/, decisions/<scope>/) and candidates
// (_candidates/<type>/<scope>/) are loaded into this same shape; Status
// distinguishes them. A ticket is only ever a candidate: its validated home is
// the tk store, not this one.
type Artifact struct {
	ID       string
	Title    string
	Scope    string
	Type     string // "truth" | "decision" | "ticket"
	Status   string // "validated" | "candidate" | "deprecated"
	State    string // the tree the file sits in, whatever its frontmatter says
	Path     string
	Body     string // full file contents (eager-loaded; corpus is small)
	Modified time.Time

	// FirstNoticed is the earliest parseable `sources[].date` in the
	// frontmatter — when the fact was learned, as opposed to when the
	// pipeline wrote the file. Zero when no source carries a usable date.
	FirstNoticed time.Time

	// Evidence and Sources are the entries of the `evidence:` and `sources:`
	// blocks, in file order.
	Evidence []Evidence
	Sources  []Source

	// EvidencePaths are project-relative paths from the `evidence:` block,
	// used by the ranker for file-overlap scoring.
	EvidencePaths []string
	// Claim is the text of the `## Claim` section, used for keyword overlap.
	Claim string

	// Sessions are the `sources[].session` ids, in file order: the sessions a
	// ticket candidate cites when it is filed.
	Sessions []string
	// TicketType is a ticket candidate's `ticket_type:` — the tk type it is
	// filed as.
	TicketType string

	// Contradicts holds the artifact ids named by the `contradicts:` field.
	// Entries that are not an id — a `- file:` mapping (the doc-override shape
	// the store's truths/_schema.md documents), a `- path:` entry, an
	// unterminated flow list, block content with no list dash — are kept
	// verbatim in badContradicts so linkContradictions can warn about them
	// rather than drop them.
	Contradicts    []string
	badContradicts []string

	// Set by Load on candidates: the validated ids this candidate contradicts,
	// and one line per contradicts entry that resolved to no validated artifact.
	Conflicts           []string
	ContradictsWarnings []string
	// Set by Load on validated artifacts: the ids of candidates contradicting it.
	ContradictedBy []string
}

// Evidence is one `evidence:` entry: a path, with an optional line or line
// range, or a commit. A field the entry does not carry is empty; one that is
// plain text rather than a mapping is its Note.
type Evidence struct {
	Path, Line, Commit, Note string
}

// Source is one `sources:` entry: the session an artifact was learned in, or
// the ticket that session's commits landed under. A field the entry does not
// carry is empty.
type Source struct {
	Session, Project, Date, Role, Note, Ticket string
}

// The trees an artifact can sit in, as Artifact.State.
const (
	StateValidated = "validated" // <type>s/<scope>/
	StateCandidate = "candidate" // _candidates/<type>s/<scope>/
	StateRejected  = "rejected"  // _candidates/_rejected/<type>s/<scope>/
	StateFiled     = "filed"     // _candidates/_filed/tickets/<scope>/
)

// Revision identifies the file's contents as loaded: the hash of its bytes.
func (a Artifact) Revision() string { return RevisionOf([]byte(a.Body)) }

// RevisionOf is the revision of a file holding body.
func RevisionOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// WithBody is the artifact its file would load as if it held body.
func (a Artifact) WithBody(body string) Artifact {
	return parseArtifact(body, a.Path, a.Scope, TypeDir(a.Type), a.State)
}

// TypeDir maps a singular artifact type to the directory segment used in the
// store (truth → truths, decision → decisions, ticket → tickets).
func TypeDir(t string) string {
	switch t {
	case "truth":
		return "truths"
	case "decision":
		return "decisions"
	case "ticket":
		return "tickets"
	}
	return ""
}

// AgeBasis returns the timestamp an artifact's age is measured from:
// FirstNoticed when the frontmatter carried a usable source date, else the
// file mtime. Both the list's AGE column and Load's ordering use it so the
// sort key cannot drift from the displayed value.
func (a Artifact) AgeBasis() time.Time {
	if !a.FirstNoticed.IsZero() {
		return a.FirstNoticed
	}
	return a.Modified
}

// UniversalScope is the cross-project scope: truths/universal/ holds claims
// abstracted from project truths that apply to every project, so the ranker
// counts it as a scope match for any ticket.
const UniversalScope = "universal"

// Root returns the durable knowledge store path, honoring
// LOOM_KNOWLEDGE_ROOT. Defaults to $LOOM_HOME/knowledge.
func Root() string {
	if v := os.Getenv("LOOM_KNOWLEDGE_ROOT"); v != "" {
		return v
	}
	return filepath.Join(config.Home(), "knowledge")
}

// Load walks the store and returns every artifact: candidates first
// (status=candidate), then validated (status=validated), then any other
// status (e.g. a deprecated truth demoted in place under truths/). Within each
// status group, results are sorted oldest-first by AgeBasis (first-noticed
// date, falling back to file mtime) so the stalest claims — the ones most
// likely to need re-verifying — surface at the top of the review list.
func Load() ([]Artifact, error) {
	out, skips := loadListed(Root())
	for _, s := range skips {
		if s.dirErr != nil {
			return nil, s.dirErr
		}
	}
	return out, nil
}

// Reading is every item of the store: what Load lists, in its order, then the
// rejected and the filed candidates. Skips is what could not be read. Only
// Load's artifacts are linked by their contradictions.
type Reading struct {
	Artifacts []Artifact
	Skips     []Skip
}

// Skip is a file or directory a Reading left out, and why.
type Skip struct {
	Path   string
	Code   string
	Detail string

	dirErr error // set for a directory, which fails the whole of Load
}

// Skip codes.
const (
	SkipUnreadable = "unreadable"
	SkipNoID       = "no_id"
)

// ReadAll reads the whole store, returning what it can and naming the rest. The
// error is a store that is missing or is not a directory. _archived/ and
// _retired/ are not read.
func ReadAll() (Reading, error) {
	root := Root()
	if info, err := os.Stat(root); err != nil {
		return Reading{}, err
	} else if !info.IsDir() {
		return Reading{}, fmt.Errorf("%s is not a directory", root)
	}
	var r Reading
	r.Artifacts, r.Skips = loadListed(root)
	for _, tree := range []struct {
		dir, state string
		types      []string
	}{
		{"_rejected", StateRejected, []string{"truths", "decisions", "tickets"}},
		{"_filed", StateFiled, []string{"tickets"}},
	} {
		var archived []Artifact
		for _, t := range tree.types {
			more, skips := walkArtifacts(filepath.Join(root, "_candidates", tree.dir, t), t, tree.state)
			archived = append(archived, more...)
			r.Skips = append(r.Skips, skips...)
		}
		sortArtifacts(archived)
		r.Artifacts = append(r.Artifacts, archived...)
	}
	return r, nil
}

// loadListed reads the validated and candidate trees, sorted and linked.
func loadListed(root string) ([]Artifact, []Skip) {
	var out []Artifact
	var skips []Skip

	// Validated: <type>s/<scope>/*.md
	for _, t := range []string{"truths", "decisions"} {
		more, skipped := walkArtifacts(filepath.Join(root, t), t, StateValidated)
		out = append(out, more...)
		skips = append(skips, skipped...)
	}

	// Candidates: _candidates/<type>s/<scope>/*.md. The archives beside the
	// types — _rejected/, _filed/, _archived/ — are not read.
	for _, t := range []string{"truths", "decisions", "tickets"} {
		more, skipped := walkArtifacts(filepath.Join(root, "_candidates", t), t, StateCandidate)
		out = append(out, more...)
		skips = append(skips, skipped...)
	}

	sortArtifacts(out)
	linkContradictions(out)
	return out, skips
}

func sortArtifacts(arts []Artifact) {
	sort.SliceStable(arts, func(i, j int) bool {
		if ri, rj := statusRank(arts[i].Status), statusRank(arts[j].Status); ri != rj {
			return ri < rj
		}
		return arts[i].AgeBasis().Before(arts[j].AgeBasis())
	})
}

// statusRank is Load's primary sort key: candidates (most actionable), then
// validated, then every other status. Ranking all statuses keeps the
// comparator a strict weak ordering; ranking only candidate leaves validated
// and deprecated incomparable, and the sort then cannot order validated rows
// separated by a deprecated one.
func statusRank(status string) int {
	switch status {
	case "candidate":
		return 0
	case "validated":
		return 1
	}
	return 2
}

// linkContradictions resolves each candidate's contradicts entries against the
// validated artifacts, recording the link on both sides so a reviewer landing
// on either sees the other. An entry that names no validated artifact, or is
// not an id at all, becomes a warning on the candidate. Only candidates are
// linked: the store's validated artifacts use contradicts: for the
// doc-override entries truths/_schema.md documents, which name files rather
// than artifacts. A candidate id is linked to a target once, however many
// times it is named or however many files carry it.
func linkContradictions(arts []Artifact) {
	validated := map[string][]int{}
	for i, a := range arts {
		if a.Status == "validated" {
			validated[a.ID] = append(validated[a.ID], i)
		}
	}
	for i := range arts {
		c := &arts[i]
		if c.Status != "candidate" {
			continue
		}
		for _, raw := range c.badContradicts {
			c.ContradictsWarnings = append(c.ContradictsWarnings,
				fmt.Sprintf("unreadable contradicts entry %q (expected a list of artifact ids)", raw))
		}
		for _, id := range c.Contradicts {
			targets := validated[id]
			if len(targets) == 0 {
				c.ContradictsWarnings = append(c.ContradictsWarnings,
					fmt.Sprintf("contradicts %s, but no validated artifact has that id", id))
				continue
			}
			if slices.Contains(c.Conflicts, id) {
				continue
			}
			c.Conflicts = append(c.Conflicts, id)
			for _, j := range targets {
				if !slices.Contains(arts[j].ContradictedBy, c.ID) {
					arts[j].ContradictedBy = append(arts[j].ContradictedBy, c.ID)
				}
			}
		}
	}
}

// walkArtifacts reads one <type>s/ tree, returning beside its artifacts every
// file and directory it could not read or identify.
func walkArtifacts(base, plural, state string) ([]Artifact, []Skip) {
	if _, err := os.Stat(base); os.IsNotExist(err) {
		return nil, nil
	}
	var out []Artifact
	var skips []Skip
	unreadable := func(path string, err error, dirErr error) {
		skips = append(skips, Skip{Path: path, Code: SkipUnreadable, Detail: err.Error(), dirErr: dirErr})
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		unreadable(base, err, err)
		return nil, skips
	}
	for _, scopeEntry := range entries {
		if !scopeEntry.IsDir() {
			continue
		}
		// Skip _rejected/ archive (sibling of <scope> dirs under _candidates/)
		if strings.HasPrefix(scopeEntry.Name(), "_") {
			continue
		}
		scope := scopeEntry.Name()
		scopeDir := filepath.Join(base, scope)
		files, err := os.ReadDir(scopeDir)
		if err != nil {
			unreadable(scopeDir, err, err)
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".md") {
				continue
			}
			if strings.HasPrefix(f.Name(), "_") || f.Name() == "README.md" {
				continue
			}
			path := filepath.Join(scopeDir, f.Name())
			body, err := os.ReadFile(path)
			if err != nil {
				unreadable(path, err, nil)
				continue
			}
			info, _ := f.Info()
			a := parseArtifact(string(body), path, scope, plural, state)
			if a.ID == "" {
				skips = append(skips, Skip{Path: path, Code: SkipNoID, Detail: "no complete frontmatter block with an id:"})
				continue
			}
			if info != nil {
				a.Modified = info.ModTime()
			}
			out = append(out, a)
		}
	}
	return out, skips
}

// frontmatterKey matches a top-level "key: value" line inside a `---` block.
// Indented lines (sub-fields under sources:, evidence:) are ignored.
var frontmatterKey = regexp.MustCompile(`^([a-z_]+):\s*(.*)$`)

// evidencePath matches an indented "- path: <value>" sub-line inside the
// `evidence:` block.
var evidencePath = regexp.MustCompile(`^\s*-\s*path:\s*(.*)$`)

// sourceDate matches an indented "date: <value>" sub-line inside the
// `sources:` block, with or without the entry's leading dash.
var sourceDate = regexp.MustCompile(`^\s*-?\s*date:\s*(.*)$`)

// sourceSession matches a "session: <value>" sub-line inside the `sources:`
// block, with or without the entry's leading dash.
var sourceSession = regexp.MustCompile(`^\s*-?\s*session:\s*(.*)$`)

// listItem matches a "- <value>" entry of a block list.
var listItem = regexp.MustCompile(`^\s*-\s*(.*)$`)

// ArtifactID is the shape of an artifact id (`<scope>-<kebab-slug>`), used to
// tell a contradicts entry naming an artifact from any other value, and by the
// TUI to hold a promoted file's name to one inert path segment: the leading
// alphanumeric rules out "-", "." and "..", and the class admits no separator,
// line break or control character.
var ArtifactID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// sourceDateLayout is the date layout for `sources[].date`.
const sourceDateLayout = "2006-01-02"

// parseSourceDate reads a `sources[].date` value, reporting false when it
// carries no date at all (a `<YYYY-MM-DD>` placeholder); the artifact then
// falls back to its file mtime.
//
// A leading date is read even when text follows it: a candidate carries a
// range (`2026-03-19 to 2026-03-22`, `2026-03-09/2026-03-10`) for a session
// spanning several days, and the start of the range is when the fact was
// first noticed. The whole-value attempt cannot yield a different answer than
// the prefix one — the layout consumes exactly 10 bytes and time.Parse
// rejects trailing text, so a value parsing whole is 10 bytes and is its own
// prefix — and is kept only to state the single-date case explicitly.
func parseSourceDate(v string) (time.Time, bool) {
	if d, err := time.Parse(sourceDateLayout, v); err == nil {
		return d, true
	}
	if len(v) < len(sourceDateLayout) {
		return time.Time{}, false
	}
	if d, err := time.Parse(sourceDateLayout, v[:len(sourceDateLayout)]); err == nil {
		return d, true
	}
	return time.Time{}, false
}

// addContradicts records one contradicts entry: as an id when it reads as one
// (quotes stripped), verbatim in badContradicts otherwise. Reports whether it
// was an id.
func (a *Artifact) addContradicts(v string) bool {
	v = strings.TrimSpace(v)
	id := strings.Trim(v, `"'`)
	if ArtifactID.MatchString(id) {
		a.Contradicts = append(a.Contradicts, id)
		return true
	}
	a.badContradicts = append(a.badContradicts, v)
	return false
}

// parseContradictsValue reads the inline value of a `contradicts:` line. Empty
// (or a YAML null) means nothing or a block list follows; `[...]` is a flow
// list of ids; anything else is read as a single entry.
func (a *Artifact) parseContradictsValue(v string) {
	v = strings.TrimSpace(v)
	switch v {
	case "", "null", "~":
		return
	}
	if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") {
		a.addContradicts(v)
		return
	}
	for _, item := range strings.Split(v[1:len(v)-1], ",") {
		if strings.TrimSpace(item) != "" {
			a.addContradicts(item)
		}
	}
}

// parseArtifact reads one file's text. Its Status is the frontmatter's, or the
// state of the tree it sits in when the frontmatter gives none.
func parseArtifact(body, path, scope, plural, state string) Artifact {
	a := Artifact{Path: path, Scope: scope, Body: body, Status: state, State: state}
	switch plural {
	case "truths":
		a.Type = "truth"
	case "decisions":
		a.Type = "decision"
	case "tickets":
		a.Type = "ticket"
	}

	// Carve out frontmatter (between the first two `---` lines).
	lines := strings.Split(body, "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != "---" {
		return a
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return a
	}
	var curKey string
	// Indent of the contradicts: block line that opened a non-id entry, or -1.
	// Lines indented deeper than it continue that entry (a mapping's claim:,
	// status:) and are not entries of their own.
	openEntryIndent := -1
	var evidence, sources []string
	for _, line := range lines[1:end] {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "-") {
			// Sub-line of the current top-level key.
			if curKey == "evidence" {
				evidence = append(evidence, line)
				if m := evidencePath.FindStringSubmatch(line); m != nil {
					a.EvidencePaths = append(a.EvidencePaths, strings.TrimSpace(m[1]))
				}
			}
			if curKey == "sources" {
				sources = append(sources, line)
				if m := sourceSession.FindStringSubmatch(line); m != nil {
					if id := strings.TrimSpace(m[1]); id != "" {
						a.Sessions = append(a.Sessions, id)
					}
				}
				if m := sourceDate.FindStringSubmatch(line); m != nil {
					if d, ok := parseSourceDate(strings.TrimSpace(m[1])); ok {
						if a.FirstNoticed.IsZero() || d.Before(a.FirstNoticed) {
							a.FirstNoticed = d
						}
					}
				}
			}
			if curKey == "contradicts" && strings.TrimSpace(line) != "" {
				indent := len(line) - len(strings.TrimLeft(line, " \t"))
				if m := listItem.FindStringSubmatch(line); m != nil {
					openEntryIndent = -1
					if !a.addContradicts(m[1]) {
						openEntryIndent = indent
					}
				} else if openEntryIndent < 0 || indent <= openEntryIndent {
					// Block content with no list dash (an indented scalar, a
					// mapping) is not a list of ids, even when it reads as one
					// id; kept so it warns.
					a.badContradicts = append(a.badContradicts, strings.TrimSpace(line))
					openEntryIndent = indent
				}
			}
			continue
		}
		m := frontmatterKey.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		curKey = m[1]
		// Last-write-wins: candidates written before inject_frontmatter replaced
		// keys carry a duplicate status line, and the later one is authoritative.
		switch m[1] {
		case "id":
			a.ID = strings.TrimSpace(m[2])
		case "title":
			a.Title = strings.TrimSpace(m[2])
		case "ticket_type":
			a.TicketType = strings.TrimSpace(m[2])
		case "status":
			if v := strings.TrimSpace(m[2]); v != "" {
				a.Status = v
			}
		case "contradicts":
			a.Contradicts, a.badContradicts = nil, nil
			openEntryIndent = -1
			a.parseContradictsValue(m[2])
		}
	}

	for _, e := range parseEntries(evidence) {
		a.Evidence = append(a.Evidence, Evidence{Path: e["path"], Line: e["line"], Commit: e["commit"], Note: e.note()})
	}
	for _, e := range parseEntries(sources) {
		a.Sources = append(a.Sources, Source{Session: e["session"], Project: e["project"], Date: e["date"],
			Role: e["role"], Note: e.note(), Ticket: e["ticket"]})
	}
	a.Claim = claimSection(lines[end+1:])
	return a
}

// claimSection returns the text under the `## Claim` heading, up to the next
// `## ` heading or end of file.
func claimSection(lines []string) string {
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "## Claim" {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return ""
	}
	var b strings.Builder
	for _, line := range lines[start:] {
		if strings.HasPrefix(line, "## ") {
			break
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}
