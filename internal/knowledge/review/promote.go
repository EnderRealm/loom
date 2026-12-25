package review

import (
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"loom/internal/knowledge"
	"loom/internal/knowledge/store"
)

// frontmatterKey matches a top-level "key: value" line inside a `---` block.
// Indented lines (sub-fields under sources:, evidence:) are ignored.
var frontmatterKey = regexp.MustCompile(`^([a-z_]+):\s*(.*)$`)

// relatedItem matches an entry of a related: block list, capturing its indent.
var relatedItem = regexp.MustCompile(`^(\s*)-\s`)

// candidateKebab derives the validated filename stem from a candidate id by
// stripping the leading "<scope>-" namespace. The validated tree keeps the full
// id inside frontmatter but drops the scope prefix from the filename.
func candidateKebab(id, scope string) string {
	if scope != "" && strings.HasPrefix(id, scope+"-") {
		return strings.TrimPrefix(id, scope+"-")
	}
	return id
}

// Promote moves a candidate from _candidates/<type>s/<scope>/ to its
// validated home <type>s/<scope>/, cleaning candidate-only frontmatter (drops
// extracted_at/extracted_by/scope_mismatch, flips status to validated, bumps
// verified_at), and defers the commit of the written destination and the
// removed source — those paths only, so unrelated working-tree dirt stays out
// of the record. The move
// has landed when it returns, so the list can be reloaded before the record is
// attempted; the returned Commit performs it and yields the reason the commit
// did not happen or was not published. Returns the destination path and that
// Commit, which is nil only alongside an error — the gesture itself did not
// land, so there is nothing to record. leftover is the reason the candidate
// could not be removed once the destination was written, empty otherwise: the
// promotion landed and the Commit records it, but the candidate is still there
// and resurfaces as a duplicate, which is no part of the commit's outcome. It
// never overwrites an existing validated file, and it refuses a candidate whose
// scope mismatch is unresolved, whose id does not yield a safe filename, or
// whose file is no longer the one loaded.
func (r *Reviewer) Promote(a knowledge.Artifact) (dest string, commit store.Commit, leftover string, err error) {
	if a.Type == TicketType {
		// A ticket's validated home is tk, not a tickets/ tree in this store.
		return "", nil, "", refuse(CodeNotApplicable, "a ticket candidate is filed into tk, not promoted")
	}
	if !isCandidate(a) {
		return "", nil, "", refuse(CodeNotApplicable, "not a candidate")
	}
	// The validated tree derives scope from the directory and never reads the
	// declaration again, so promoting past a scope_mismatch verdict would bury
	// a file whose scope: disagrees with where it lives.
	if declared, ok := unresolvedScopeMismatch(a.Body, a.Scope); ok {
		return "", nil, "", refuse(CodeScopeMismatch, "scope %q disagrees with directory %s — onboard it and move the file, or correct scope:",
			logField(declared, logFieldScopeMax), a.Scope)
	}
	// The id is untrusted frontmatter, so the stem it yields is refused
	// rather than sanitized unless it is already one inert path segment.
	// Sanitizing would name the file for something other than the id it
	// carries, and could fold two distinct forged ids onto one stem; refusing
	// writes nothing and leaves the candidate for the human to correct id: and
	// promote again. The stem is checked after the prefix strip, so "loom-.."
	// or "loom--x" is refused as ".." or "-x" would be.
	stem := candidateKebab(a.ID, a.Scope)
	if !knowledge.ArtifactID.MatchString(stem) {
		return "", nil, "", refuse(CodeUnsafeID, "id %q does not name a safe filename — correct id:",
			logField(a.ID, logFieldIDMax))
	}
	dest = filepath.Join(r.root, knowledge.TypeDir(a.Type), a.Scope, stem+".md")
	if err := unoccupied(dest); err != nil {
		return "", nil, "", err
	}
	// The files move inside the closure, so a failed commit is reported rather
	// than rolled back: undoing the move to keep history tidy would throw away the
	// human's review decision, which is the expensive part of the gesture.
	// Nothing here is droppable: the promoted file is the record, so a store
	// whose ignore rules cover the validated tree fails the commit loudly
	// rather than recording the candidate's removal alone.
	written := false
	commit, err = store.ApplyDeferred(r.root, Subject("promote", a), func(tx *store.Tx) error {
		if err := unchanged(tx.ReadFile, a); err != nil {
			return err
		}
		if err := tx.WriteFile(dest, []byte(promoteFrontmatter(a.Body))); err != nil {
			return err
		}
		written = true
		// Write succeeded; drop the candidate. A leftover source would resurface
		// as a duplicate candidate on the next refresh.
		return tx.Remove(a.Path)
	})
	if err != nil {
		// Once the destination exists the promote has landed, and the store still
		// records it: reporting "promote failed" would leave the candidate listed
		// and the next attempt refused for a destination that is now there. Only a
		// failure before the write leaves nothing behind. The commit's own outcome
		// is left as the store reports it — the removal's reason is not a commit
		// failure, and standing in for one would hide a commit that did fail.
		if !written {
			return "", nil, "", err
		}
		return dest, commit, store.ShortReason(err), nil
	}
	return dest, commit, "", nil
}

// UniversalGesture names the promotion to universal in its commit subject,
// distinct from a candidate's promote.
const UniversalGesture = "promote-universal"

// UniversalDest is where PromoteUniversal would file a in the store at root,
// or the reason it refuses: anything but a validated truth in a project scope, or a universal
// file already at the destination. Separate so the gesture can refuse on these
// grounds before its own preconditions, with nothing written either way.
func UniversalDest(root string, a knowledge.Artifact) (string, error) {
	if a.Type != "truth" {
		return "", refuse(CodeNotApplicable, "only truths can be promoted to universal")
	}
	if a.Scope == knowledge.UniversalScope {
		return "", refuse(CodeNotApplicable, "already universal")
	}
	// The status alone is frontmatter, which a file under _candidates/ can also
	// claim; the directory is what makes the source a validated truth.
	if a.Status != "validated" || a.State != knowledge.StateValidated {
		return "", refuse(CodeNotApplicable, "not a validated truth")
	}
	dest := filepath.Join(root, "truths", knowledge.UniversalScope, filepath.Base(a.Path))
	if err := unoccupied(dest); err != nil {
		return "", err
	}
	return dest, nil
}

// PromoteUniversal copies a validated truth from truths/<scope>/ to
// truths/universal/ under the same filename, leaving the project file
// untouched as the verified instance the universal claim rests on: its
// evidence paths and verify commands are relative to that project's root, so
// it is the instance that can still be checked. The copy's frontmatter is
// rewritten by universalFrontmatter — one store unit of work, its commit
// deferred as Promote's is. The claim is not rewritten here: a
// universal truth is abstracted from the project one, which is the human's
// edit after this returns. Returns the destination path and the
// Commit, nil only alongside an error. It refuses what UniversalDest refuses,
// and never overwrites an existing universal file.
func (r *Reviewer) PromoteUniversal(a knowledge.Artifact) (string, store.Commit, error) {
	dest, err := UniversalDest(r.root, a)
	if err != nil {
		return "", nil, err
	}
	commit, err := store.ApplyDeferred(r.root, Subject(UniversalGesture, a), func(tx *store.Tx) error {
		// Compared through the store, whose reads refuse a symlink: the load
		// follows one, so a source linked out of the store would otherwise copy
		// whatever it points at into truths/universal/ and commit it.
		if err := unchanged(tx.ReadFile, a); err != nil {
			return err
		}
		promoted, err := universalFrontmatter(a.Body, a.Scope, filepath.Base(a.Path))
		if err != nil {
			return err
		}
		return tx.WriteFile(dest, []byte(promoted))
	})
	if err != nil {
		return "", nil, err
	}
	return dest, commit, nil
}

// universalID is the id of the universal truth filed as name: distinct from the
// project truth's, since both stay in the store and ids key contradiction
// matching.
func universalID(name string) string {
	return knowledge.UniversalScope + "-" + strings.TrimSuffix(name, ".md")
}

// universalFrontmatter rewrites a project truth's frontmatter for
// truths/universal/<name>: the first top-level id: becomes universalID(name)
// and the first scope: becomes universal followed by promoted_from: <from>,
// with any further id:, scope: or prior promoted_from: lines dropped so the
// file carries one of each; a file missing id: or scope: gets them appended.
// <from>/<name>, the project truth it cites, is appended to related: — to a
// block list after its last entry, to a flow list inside its brackets, beside a
// single scalar entry as a block list — or added as a new related: list. A bare
// related: entry is a sibling filename that resolves within the file's own
// directory, so each one becomes <from>/<entry> to keep pointing at the project
// truth's sibling; entries already carrying a scope pass through. The body
// passes through untouched. A file with no complete frontmatter block is
// an error rather than a pass-through: there is nowhere to record the source.
func universalFrontmatter(body, from, name string) (string, error) {
	lines := strings.Split(body, "\n")
	end := frontmatterEnd(lines)
	if end < 0 {
		return "", refuse(CodeNoFrontmatter, "no frontmatter block to rewrite")
	}
	source := from + "/" + name

	var fm []string
	idDone, scopeDone, relatedDone := false, false, false
	// inRelated is set while the lines of a related: block list are passing
	// through; the source is appended where that block ends, at the indent its
	// own entries use.
	inRelated := false
	indent := "  "
	closeRelated := func() {
		if inRelated {
			fm = append(fm, indent+"- "+source)
			inRelated = false
		}
	}
	for _, line := range lines[1:end] {
		m := frontmatterKey.FindStringSubmatch(line)
		if m == nil {
			if inRelated {
				if item := relatedItem.FindStringSubmatch(line); item != nil {
					indent = item[1]
					line = item[0] + scopeRelated(line[len(item[0]):], from)
				}
			}
			fm = append(fm, line)
			continue
		}
		closeRelated()
		switch m[1] {
		case "id":
			if !idDone {
				fm = append(fm, "id: "+universalID(name))
				idDone = true
			}
		case "scope":
			if !scopeDone {
				fm = append(fm, "scope: "+knowledge.UniversalScope, "promoted_from: "+from)
				scopeDone = true
			}
		case "promoted_from":
			// replaced by this promotion's own
		case "related":
			if relatedDone {
				fm = append(fm, line)
				continue
			}
			relatedDone = true
			v := strings.TrimSpace(m[2])
			switch {
			case v == "" || strings.HasPrefix(v, "#"):
				fm = append(fm, line)
				inRelated = true
			case v == "null" || v == "~":
				fm = append(fm, "related:")
				inRelated = true
			case strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]"):
				if inner := strings.TrimSpace(v[1 : len(v)-1]); inner != "" {
					entries := strings.Split(inner, ",")
					for i, e := range entries {
						entries[i] = scopeRelated(strings.TrimSpace(e), from)
					}
					fm = append(fm, "related: ["+strings.Join(entries, ", ")+", "+source+"]")
				} else {
					fm = append(fm, "related: ["+source+"]")
				}
			default:
				fm = append(fm, "related:", indent+"- "+scopeRelated(v, from), indent+"- "+source)
			}
		default:
			fm = append(fm, line)
		}
	}
	closeRelated()
	if !idDone {
		fm = append(fm, "id: "+universalID(name))
	}
	if !scopeDone {
		fm = append(fm, "scope: "+knowledge.UniversalScope, "promoted_from: "+from)
	}
	if !relatedDone {
		fm = append(fm, "related:", indent+"- "+source)
	}

	out := make([]string, 0, len(lines)+5)
	out = append(out, "---")
	out = append(out, fm...)
	out = append(out, "---")
	out = append(out, lines[end+1:]...)
	return strings.Join(out, "\n"), nil
}

// scopeRelated prefixes a bare related: entry with <from>/, after any leading
// space and inside its opening quote, so a trailing comment rides along. An
// entry whose value already holds a / is scoped, and an empty or comment-only
// one is not an entry; both are returned unchanged.
func scopeRelated(entry, from string) string {
	rest := strings.TrimLeft(entry, " \t")
	lead := entry[:len(entry)-len(rest)]
	if strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, "'") {
		lead += rest[:1]
		rest = rest[1:]
	}
	// A YAML comment starts at a # preceded by a space or a tab.
	value := rest
	for i := 1; i < len(rest); i++ {
		if rest[i] == '#' && (rest[i-1] == ' ' || rest[i-1] == '\t') {
			value = rest[:i]
			break
		}
	}
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "#") || strings.Contains(value, "/") {
		return entry
	}
	return lead + from + "/" + rest
}

// frontmatterEnd is the index of the line closing the `---` block that opens
// lines, or -1 when lines open no complete block.
func frontmatterEnd(lines []string) int {
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != "---" {
		return -1
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return i
		}
	}
	return -1
}

// unresolvedScopeMismatch reports a candidate that still carries a
// scope_mismatch verdict while its top-level scope: — last one wins, one pair
// of surrounding quotes stripped — disagrees with dir, the directory-derived
// scope. A missing scope: counts as disagreeing, since agreement cannot be
// shown. Returns the declared value. A candidate whose scope: has been
// corrected to dir is resolved: the stale key is dropped at promotion.
func unresolvedScopeMismatch(body, dir string) (string, bool) {
	lines := strings.Split(body, "\n")
	end := frontmatterEnd(lines)
	if end < 0 {
		return "", false
	}
	flagged := false
	declared := ""
	for _, line := range lines[1:end] {
		m := frontmatterKey.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		switch m[1] {
		case "scope_mismatch":
			flagged = true
		case "scope":
			declared = strings.TrimSpace(m[2])
			if len(declared) >= 2 && (declared[0] == '"' || declared[0] == '\'') && declared[len(declared)-1] == declared[0] {
				declared = declared[1 : len(declared)-1]
			}
		}
	}
	return declared, flagged && declared != dir
}

// promoteFrontmatter rewrites a candidate's frontmatter for the validated tree:
// status→validated (deduped — candidates written before inject_frontmatter
// replaced keys carry a duplicate status line),
// verified_at bumped to today, extracted_at/extracted_by dropped, and
// scope_mismatch dropped — a routing verdict for the review gate,
// not artifact content. The body and indented sub-fields (evidence/sources
// children) pass through untouched.
func promoteFrontmatter(body string) string {
	lines := strings.Split(body, "\n")
	end := frontmatterEnd(lines)
	if end < 0 {
		return body
	}

	today := time.Now().Format("2006-01-02")
	var fm []string
	statusDone, verifiedDone := false, false
	for _, line := range lines[1:end] {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "-") {
			fm = append(fm, line)
			continue
		}
		m := frontmatterKey.FindStringSubmatch(line)
		if m == nil {
			fm = append(fm, line)
			continue
		}
		switch m[1] {
		case "extracted_at", "extracted_by", "scope_mismatch":
			// drop candidate-only provenance and the routing verdict
		case "status":
			if !statusDone {
				fm = append(fm, "status: validated")
				statusDone = true
			}
		case "verified_at":
			fm = append(fm, "verified_at: "+today)
			verifiedDone = true
		default:
			fm = append(fm, line)
		}
	}
	if !statusDone {
		fm = append(fm, "status: validated")
	}
	if !verifiedDone {
		fm = append(fm, "verified_at: "+today)
	}

	out := make([]string, 0, len(lines)+2)
	out = append(out, "---")
	out = append(out, fm...)
	out = append(out, "---")
	out = append(out, lines[end+1:]...)
	return strings.Join(out, "\n")
}
