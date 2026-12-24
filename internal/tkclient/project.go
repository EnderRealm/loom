package tkclient

import (
	"os/exec"
	"path/filepath"
	"strings"

	"loom/internal/config"
)

// ProjectForRepo names the project a directory belongs to in hosted mode, by
// the rules tk resolves one with (project.ResolveName in the ticket module):
// the registered checkout that encloses it, its origin remote's name, then the
// name of its git root or, outside a repository, its own. "" when none gives a
// name. The library's own resolution ends in a local store directory, which a
// hosted machine does not have. The name may be one the server holds no
// tickets for: a caller matches it against the namespaces it read.
func ProjectForRepo(dir string) (string, error) {
	paths, _, err := config.ProjectRepoPaths()
	if err != nil {
		return "", err
	}
	abs := canonicalPath(dir)
	name, longest := "", 0
	for project, path := range paths {
		if path == "" {
			continue
		}
		path = canonicalPath(path)
		if (abs == path || strings.HasPrefix(abs, path+string(filepath.Separator))) && len(path) > longest {
			name, longest = project, len(path)
		}
	}
	if name != "" {
		return validName(name), nil
	}
	if remote := gitLine(dir, "config", "--get", "remote.origin.url"); remote != "" {
		remote = strings.TrimSuffix(strings.TrimSuffix(remote, ".git"), "/")
		if name := validName(strings.TrimSpace(remote[strings.LastIndexAny(remote, "/:")+1:])); name != "" {
			return name, nil
		}
	}
	root := abs
	if top := gitLine(dir, "rev-parse", "--show-toplevel"); top != "" {
		root = canonicalPath(top)
	}
	return validName(filepath.Base(root)), nil
}

// validName is name, or "" for one tk accepts as no project's.
func validName(name string) string {
	if name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return ""
	}
	return name
}

// gitLine is the output of a git query in dir, "" when git fails or has none.
func gitLine(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func canonicalPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return eval
	}
	return abs
}
