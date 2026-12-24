package config

import (
	"bufio"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// tkStoreRootEnv is tk's own override of the central store root
// (project.StoreRootEnv in the ticket module). Honored here on tk's terms so
// loom's direct reads of the central store and the library's own project
// resolution — which reads the variable itself — point at the same store.
const tkStoreRootEnv = "TK_STORE_ROOT"

// CentralStoreRoot reads the tk central store root: TK_STORE_ROOT when it is
// set, else the `central_root:` key of ~/.ticket/config.yaml. loom carries no
// YAML dependency, so it scans for the single top-level key rather than
// parsing the whole document.
//
// A set-but-unusable override — empty, or not an absolute path — is an error
// and never a fall-through to the configured root: the override exists so a
// harness can point a run at a throwaway store, and silently resolving the
// real one from a broken override is the failure it exists to prevent. The
// rule is tk's (project.StoreRootOverride), kept in step by hand.
func CentralStoreRoot() (string, error) {
	if root, ok := os.LookupEnv(tkStoreRootEnv); ok {
		if !filepath.IsAbs(root) {
			return "", fmt.Errorf("%s must be an absolute path, got %q", tkStoreRootEnv, root)
		}
		return root, nil
	}
	cfgPath, err := homeTicketConfig()
	if err != nil {
		return "", fmt.Errorf("tk central store not configured: %w", err)
	}
	keys, err := topLevelKeys(cfgPath)
	if err != nil {
		return "", fmt.Errorf("tk central store not configured: %w", err)
	}
	if root := keys["central_root"]; root != "" {
		return root, nil
	}
	return "", fmt.Errorf("tk central store not configured: no central_root in %s", cfgPath)
}

// CentralTicketsDir is the central store's tickets directory. One that is not
// there is an error: the ticket library lists a missing directory as a store
// with no tickets, and a lost checkout is not that.
func CentralTicketsDir() (string, error) {
	root, err := CentralStoreRoot()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "tickets")
	if _, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("tk central store unavailable: %w", err)
	}
	return dir, nil
}

// homeTicketConfig is ~/.ticket/config.yaml, tk's local config on this machine.
func homeTicketConfig() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ticket", "config.yaml"), nil
}

// topLevelKeys scans a tk config for its top-level keys and their scalar
// values, "" for a key that holds a block.
func topLevelKeys(cfgPath string) (map[string]string, error) {
	f, err := os.Open(cfgPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	keys := map[string]string{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			keys[strings.TrimSpace(k)] = yamlScalar(v)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", cfgPath, err)
	}
	return keys, nil
}

// yamlScalar is the value of a one-line YAML scalar: quotes and a trailing
// comment dropped, null read as empty.
func yamlScalar(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v[0] == '#' {
		return ""
	}
	if v[0] == '"' || v[0] == '\'' {
		if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
			return v[1 : 1+end]
		}
		return v
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	if v == "~" || v == "null" {
		return ""
	}
	return v
}

// ProjectRepoPath reads the repository registered for project on this
// machine: `projects.<project>.path` in tk's local config.
func ProjectRepoPath(project string) (string, error) {
	paths, cfgPath, err := ProjectRepoPaths()
	if err != nil {
		return "", err
	}
	if p := paths[project]; p != "" {
		return p, nil
	}
	return "", fmt.Errorf("project %q has no repository registered in %s", project, cfgPath)
}

// ProjectRepoPaths reads every `projects.<project>.path` in tk's local config,
// and returns which file that is: TK_STORE_ROOT's own .ticket/config.yaml when the
// override is set and ~/.ticket/config.yaml otherwise (tk's
// project.ConfigPath). Scanned line by line for the same reason as
// CentralStoreRoot; a project name is the first indent level under the
// top-level `projects:` key, its path one level deeper.
func ProjectRepoPaths() (map[string]string, string, error) {
	var cfgPath string
	if root, ok := os.LookupEnv(tkStoreRootEnv); ok {
		if !filepath.IsAbs(root) {
			return nil, "", fmt.Errorf("%s must be an absolute path, got %q", tkStoreRootEnv, root)
		}
		cfgPath = filepath.Join(root, ".ticket", "config.yaml")
	} else {
		var err error
		if cfgPath, err = homeTicketConfig(); err != nil {
			return nil, "", fmt.Errorf("tk config not found: %w", err)
		}
	}
	f, err := os.Open(cfgPath)
	if err != nil {
		return nil, "", fmt.Errorf("tk config not found: %w", err)
	}
	defer f.Close()

	paths := map[string]string{}
	inProjects, project := false, ""
	nameIndent := -1
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 {
			inProjects, project = trimmed == "projects:", ""
			continue
		}
		if !inProjects {
			continue
		}
		if nameIndent < 0 {
			nameIndent = indent
		}
		if indent <= nameIndent {
			project = ""
			if name, ok := strings.CutSuffix(trimmed, ":"); ok && indent == nameIndent {
				project = yamlScalar(name)
			}
			continue
		}
		if v, ok := strings.CutPrefix(trimmed, "path:"); ok && project != "" && paths[project] == "" {
			paths[project] = yamlScalar(v)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, "", fmt.Errorf("read %s: %w", cfgPath, err)
	}
	return paths, cfgPath, nil
}

// TicketServer is this machine's tk hosted-mode setting: the tk server its
// tickets are read from, and the file holding the bearer token for it. URL is
// empty on a machine that reads a local store.
type TicketServer struct {
	URL       string
	TokenFile string
}

// HostedTickets reads the hosted-mode setting from ~/.ticket/config.yaml, by
// tk's rules (project.HostedConfig in the ticket module, kept in step by
// hand). No `server` key means the local store, and so does TK_STORE_ROOT:
// an isolated store never reaches the production server.
//
// The server is an http(s) URL with a host, and plain http only to a loopback
// address, since the bearer token rides on every request. A `server` that
// breaks these rules is an error, never a fall-through to a local store the
// server has replaced.
func HostedTickets() (TicketServer, error) {
	if root, ok := os.LookupEnv(tkStoreRootEnv); ok {
		if !filepath.IsAbs(root) {
			return TicketServer{}, fmt.Errorf("%s must be an absolute path, got %q", tkStoreRootEnv, root)
		}
		return TicketServer{}, nil
	}
	cfgPath, err := homeTicketConfig()
	if err != nil {
		return TicketServer{}, err
	}
	keys, err := topLevelKeys(cfgPath)
	if os.IsNotExist(err) {
		return TicketServer{}, nil
	}
	if err != nil {
		return TicketServer{}, err
	}
	server := strings.TrimRight(keys["server"], "/")
	if server == "" {
		return TicketServer{}, nil
	}
	u, err := url.Parse(server)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return TicketServer{}, fmt.Errorf("server %q in %s is not an http(s) URL with a host", server, cfgPath)
	}
	if u.Scheme == "http" {
		if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
			return TicketServer{}, fmt.Errorf("server %q in %s is plain http to a non-loopback host, which would send the bearer token unencrypted: use https", server, cfgPath)
		}
	}
	tokenFile := keys["server_token_file"]
	if tokenFile == "" {
		tokenFile = filepath.Join(filepath.Dir(cfgPath), "server-token")
	}
	if !filepath.IsAbs(tokenFile) {
		return TicketServer{}, fmt.Errorf("server_token_file %q in %s must be an absolute path", tokenFile, cfgPath)
	}
	return TicketServer{URL: server, TokenFile: tokenFile}, nil
}

// Token reads the bearer token from TokenFile, refusing a file with any group
// or other permission bit, as tk does.
func (s TicketServer) Token() (string, error) {
	info, err := os.Stat(s.TokenFile)
	if err != nil {
		return "", fmt.Errorf("tk server token file: %w", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("tk server token file %s is mode %04o: it must be readable and writable by its owner alone (chmod 600)", s.TokenFile, perm)
	}
	data, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return "", fmt.Errorf("tk server token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("tk server token file %s is empty", s.TokenFile)
	}
	return token, nil
}
