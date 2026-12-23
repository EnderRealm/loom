// Package scope derives which knowledge scope a session belongs to and reports
// which scopes the store has. A scope is one project's namespace in the
// knowledge store, named by a checkout's .loom-project marker or, when there is
// none to read on this host, by its git remote. See docs/knowledge-scopes.md.
package scope

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"loom/internal/knowledge"
	"loom/internal/summaries"
)

// AddCommand is the command that creates a scope the store lacks.
const AddCommand = "loom knowledge scope add <name>"

// namePattern bounds a derived scope to one conservative path segment.
// git_remote is client-supplied — the shipper sends it, the receiver stores it
// verbatim, the summarizer copies it into sessions.git_remote — and the scope
// derived from it becomes a path under the knowledge store. Requiring a leading
// alphanumeric is what rejects "." and "..", which filepath.Join would
// otherwise clean into the store's parent.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// errUnknownScope is a name that clears the safety gate but has no directory in
// the store. Typed because it is the one failure `loom knowledge scope add`
// reverses: Status tallies the pending scope by name and pulls it back out with
// errors.As. remote is the remoteKey the scope was derived from: only the
// git-remote branch returns this error, since a marker naming a scope the store
// lacks falls through to the remote, so a pending scope always has one.
type errUnknownScope struct{ scope, remote string }

func (e errUnknownScope) Error() string {
	return fmt.Sprintf("unknown scope %s (no such directory under %s)", echoScope(e.scope), TruthsDir())
}

// TruthsDir is the store's reference tree, and the only place a scope name
// becomes a path. `loom knowledge scope add` creates its directory through here,
// so the directory it creates is the one Status and List read.
func TruthsDir() string {
	return filepath.Join(knowledge.Root(), "truths")
}

// List returns the store's scopes: every directory under truths/ whose name
// clears ValidName. That drops what the store keeps beside the scopes —
// `_`-prefixed entries, which the name pattern's leading [a-z0-9] refuses,
// and files such as _schema.md. A truths/ that cannot be read is an error,
// not an empty list: no scopes would read as no projects.
func List() ([]string, error) {
	entries, err := os.ReadDir(TruthsDir())
	if err != nil {
		return nil, err
	}
	var scopes []string
	for _, e := range entries {
		if e.IsDir() && ValidName(e.Name()) == nil {
			scopes = append(scopes, e.Name())
		}
	}
	return scopes, nil
}

// markerName is the repo-root file a project declares its canonical name in:
// the nearest usable marker from the cwd up to the repo root wins, and an
// unusable one continues the walk rather than ending it. A marker naming a
// scope this store has no directory for counts as unusable.
const markerName = ".loom-project"

// resolution is a resolved scope and the remoteKey (host/owner/repo, not its
// basename) it was derived from. remote is "" when the marker named the scope:
// two repos sharing a basename derive one scope, and the full remote is what
// tells them apart afterwards.
type resolution struct {
	scope  string
	remote string
}

// resolve derives a session's knowledge scope, preferring the .loom-project
// marker of the checkout it ran in and falling back to the basename of its
// normalized git remote (github.com/enderrealm/loom → loom). A session with
// neither, one whose basename isn't a safe scope name, or one whose scope has
// no directory in the knowledge store is an error rather than a default scope.
//
// The marker is an additional source of truth, never a new way to fail: a cwd
// that names nothing on this host, and a marker chain with nothing usable in
// it, both fall through to the remote.
func resolve(cwdRaw, gitRemote string) (resolution, error) {
	if scope := markerScope(cwdRaw); scope != "" {
		return resolution{scope: scope}, nil
	}
	scope := scopeFromRemote(gitRemote)
	if scope == "" {
		return resolution{}, errors.New("no git remote")
	}
	key := remoteKey(gitRemote)
	if err := ValidName(scope); err != nil {
		return resolution{}, err
	}
	if !inStore(scope) {
		return resolution{}, errUnknownScope{scope: scope, remote: key}
	}
	return resolution{scope: scope, remote: key}, nil
}

// remoteKey is the identity a scope's remote is recorded and compared under:
// the normalized remote with any userinfo stripped from its host. A remote is
// client-supplied and may carry a token (https://u:secret@host/o/r), and
// NormalizeRemote keeps it — internal/tui depends on that output — so the
// collision lines take the key from here instead. The key still folds one
// repo's ssh and https clones together: NormalizeRemote turns
// git@github.com:o/r into github.com/o/r before this looks for an "@".
func remoteKey(gitRemote string) string {
	return stripUserinfo(summaries.NormalizeRemote(gitRemote))
}

// stripUserinfo drops everything up to and including the last "@" in a
// remote's authority — the first path segment once NormalizeRemote has removed
// the scheme, or what sits between "://" and the next "/" for a scheme it
// leaves in place (ftp://u:secret@host/o/r) — leaving host/owner/repo. The
// last "@" rather than the first because a password may itself hold an
// unescaped "@" (u:pass@word@host), and stopping at the first would store the
// rest of it as the host. An "@" past the authority is a path character and
// is kept.
func stripUserinfo(remote string) string {
	scheme := ""
	if i := strings.Index(remote, "://"); i >= 0 {
		scheme, remote = remote[:i+3], remote[i+3:]
	}
	host := remote
	if i := strings.Index(remote, "/"); i >= 0 {
		host = remote[:i]
	}
	if i := strings.LastIndex(host, "@"); i >= 0 {
		return scheme + remote[i+1:]
	}
	return scheme + remote
}

// scopeFromRemote is the git-remote derivation on its own: the basename of the
// normalized remote, or "" when the session records no remote.
func scopeFromRemote(gitRemote string) string {
	if strings.TrimSpace(gitRemote) == "" {
		return ""
	}
	scope := summaries.NormalizeRemote(gitRemote)
	if i := strings.LastIndex(scope, "/"); i >= 0 {
		scope = scope[i+1:]
	}
	return scope
}

// ValidName reports what makes a name unsafe to join onto truths/, with no
// claim that the store has such a scope: `loom knowledge scope add` is about to
// create the directory inStore looks for.
func ValidName(scope string) error {
	if !namePattern.MatchString(scope) {
		return fmt.Errorf("unsafe scope %s", echoScope(scope))
	}
	truths := TruthsDir()
	dir := filepath.Join(truths, scope)
	// Belt and braces on the pattern above: the scope must still name a direct
	// child of truths/ after Join has cleaned the path.
	if filepath.Dir(dir) != truths {
		return fmt.Errorf("scope %s escapes %s", echoScope(scope), truths)
	}
	return nil
}

// inStore reports whether the store has truths/<scope>/. There is deliberately
// no default to fall back to — see docs/knowledge-scopes.md.
func inStore(scope string) bool {
	fi, err := os.Stat(filepath.Join(TruthsDir(), scope))
	return err == nil && fi.IsDir()
}

// markerScope reads the .loom-project marker for a session's recorded cwd,
// returning the scope it names or "" when this host has nothing usable there.
// The cwd is a real absolute path (sessions.cwd_raw, from the receiver's
// per-session sidecar), but it was recorded on whichever host ran the session,
// so a path that has moved or never existed here is an ordinary input rather
// than an error.
//
// Lowercased because everything on this side is lowercase by construction:
// summaries.NormalizeRemote lowercases and namePattern requires it.
func markerScope(cwdRaw string) string {
	start := strings.TrimSpace(cwdRaw)
	// Absolute only: a relative path would resolve against this process's working
	// directory, which has nothing to do with the session's checkout.
	if !filepath.IsAbs(start) {
		return ""
	}
	// Symlinks resolved first: the walk below is lexical, so a symlinked
	// component would otherwise make it climb a chain of directories that are not
	// the checkout's real ancestors. Fails when the path doesn't exist on this
	// host, which is the ordinary case for a session captured elsewhere.
	start, err := filepath.EvalSymlinks(start)
	if err != nil {
		return ""
	}
	if fi, err := os.Stat(start); err != nil || !fi.IsDir() {
		return ""
	}
	root := repoRoot(start)
	if root == "" {
		return ""
	}
	// The nearest usable marker from the cwd up to the repo root inclusive wins,
	// and the walk stops there: a stray marker in $HOME must never capture a
	// repo. Validity is judged inside the walk so an unusable marker continues
	// the chain instead of discarding it — a repo whose root declares its name
	// resolves to it despite a bad marker in a subdirectory.
	for dir := start; ; dir = filepath.Dir(dir) {
		scope := strings.ToLower(markerValue(filepath.Join(dir, markerName)))
		// The marker's value is repo-controlled text reached through a
		// client-supplied cwd, so it clears the gate a remote-derived name does.
		if ValidName(scope) == nil && inStore(scope) {
			return scope
		}
		if dir == root {
			return ""
		}
	}
}

// repoRoot returns the first ancestor of dir (inclusive) holding a .git entry,
// or "" when there is none. Worktrees and submodules carry a .git file rather
// than a directory, so both count.
func repoRoot(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// maxMarkerBytes caps the marker read. A marker is one line of text declaring a
// project name, but the file is repo-controlled and reached through a
// client-supplied cwd, so a session can point this read at any file of that name
// on the host: it is read through a bound rather than whole, and anything past
// the bound is not a marker, so it fails closed to the remote derivation.
const maxMarkerBytes = 4096

// markerValue is a marker file's first non-empty, non-comment line, or "" when
// there is no marker there or it is not one this process will read.
func markerValue(path string) string {
	// Regular files only: reading follows links, and cwd_raw is client-supplied,
	// so a symlinked marker would be a read-anything channel into a value this
	// process then acts on. O_NOFOLLOW covers the final component only — the
	// ancestors are whatever EvalSymlinks resolved the cwd to, and are trusted
	// from there — and what it does guarantee is that the regular-file check and
	// the read see one inode, since both go through this descriptor rather than
	// re-resolving the path. O_NONBLOCK so a fifo left at the path fails the
	// regular-file check instead of hanging the open.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMarkerBytes+1))
	// The marker's byte format is a documented contract, not a property of this
	// host's locale, and it arrives from a repo this host didn't author.
	if err != nil || len(data) > maxMarkerBytes || !utf8.Valid(data) {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	return ""
}

// echoLimit bounds how much of a rejected name or a remote one line echoes.
// Both are client-supplied and unbounded in length. Long enough to read back a
// typo'd project name.
const echoLimit = 40

// boundEcho cuts a value to echoLimit and reports whether it cut. Characters
// rather than bytes: a byte cut would split a multi-byte rune into \xNN escape
// noise.
func boundEcho(s string) (string, bool) {
	if utf8.RuneCountInString(s) <= echoLimit {
		return s, false
	}
	return string([]rune(s)[:echoLimit]), true
}

// echoScope renders a rejected name for an error: bounded, and quoted so a
// control character in it can't forge a line of its own.
func echoScope(scope string) string {
	bounded, cut := boundEcho(scope)
	if cut {
		return strconv.Quote(bounded) + "…"
	}
	return strconv.Quote(bounded)
}

// echoRemote renders a client-supplied remote for `loom status`: bounded, and
// quoted only when it carries something unprintable, so an ordinary remote
// reads as it is spelled.
func echoRemote(s string) string {
	bounded, cut := boundEcho(s)
	if strings.ContainsFunc(bounded, func(r rune) bool { return !unicode.IsPrint(r) }) {
		bounded = strconv.Quote(bounded)
	}
	if cut {
		return bounded + "…"
	}
	return bounded
}
