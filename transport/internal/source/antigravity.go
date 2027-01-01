package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// AntigravityAgent is the Adapter.Agent() value for the Antigravity CLI
// (agy), and the key of its entry in warp's harnesses.json.
const AntigravityAgent = "antigravity-cli"

// antigravityFormat is the sessions format agyparse reads. An entry naming
// any other format is skipped rather than shipped as something the
// summarizer would misread.
const antigravityFormat = "antigravity-brain-jsonl"

// antigravityTranscript is a conversation's transcript below its directory
// in the sessions dir. transcript.jsonl beside it string-encodes tool
// arguments, and chunks/ holds copies of both.
var antigravityTranscript = filepath.Join(".system_generated", "logs", "transcript_full.jsonl")

// antigravityIndex is agy's conversation index, beside the sessions dir. Its
// workspace_uris column is the only record of a conversation's working
// directory: the transcript carries none.
const antigravityIndex = "conversation_summaries.db"

type antigravityAdapter struct{}

func (antigravityAdapter) Agent() string { return AntigravityAgent }

// List returns one Session per conversation transcript under the sessions
// dir warp's harnesses.json names for antigravity-cli. With no such entry it
// returns nothing and logs why; there is no default path to fall back on. A
// conversation the index has no workspace for yet is left for a later tick,
// since the project it stages under is derived from that workspace.
func (antigravityAdapter) List() ([]Session, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir, skip, err := antigravitySessionsDir(home)
	if err != nil {
		return nil, err
	}
	if skip != "" {
		logAntigravitySkip(skip)
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	index := filepath.Join(filepath.Dir(dir), antigravityIndex)
	if _, err := os.Stat(index); errors.Is(err, os.ErrNotExist) {
		logAntigravitySkip(index + " does not exist, so no conversation has a working directory")
		return nil, nil
	}
	workspaces, err := readAntigravityWorkspaces(index)
	if err != nil {
		return nil, fmt.Errorf("antigravity %s: %w", index, err)
	}
	logAntigravitySkip("")
	var sessions []Session
	var failures []error
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !looksLikeUUID(id) {
			continue
		}
		path := filepath.Join(dir, id, antigravityTranscript)
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		cwd, err := antigravityCwd(workspaces[id])
		if err != nil {
			failures = append(failures, fmt.Errorf("antigravity %s: %w", id, err))
			continue
		}
		if cwd == "" {
			continue
		}
		sessions = append(sessions, Session{
			Project:   encodeProjectPath(cwd),
			SessionID: id,
			Path:      path,
			Cwd:       cwd,
		})
	}
	return sessions, errors.Join(failures...)
}

// antigravitySessionsDir reads the antigravity-cli sessions dir from
// ~/.warp/harnesses.json. A non-empty skip says why there is none to read; an
// error is a file that exists and cannot be read.
func antigravitySessionsDir(home string) (dir, skip string, err error) {
	path := filepath.Join(home, ".warp", "harnesses.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", path + " does not exist", nil
	}
	if err != nil {
		return "", "", err
	}
	var doc struct {
		Harnesses map[string]struct {
			Sessions *struct {
				Dir    string `json:"dir"`
				Format string `json:"format"`
			} `json:"sessions"`
		} `json:"harnesses"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", "", fmt.Errorf("parse %s: %w", path, err)
	}
	h, ok := doc.Harnesses[AntigravityAgent]
	if !ok {
		return "", "no " + AntigravityAgent + " entry in " + path, nil
	}
	if h.Sessions == nil || h.Sessions.Dir == "" {
		return "", "the " + AntigravityAgent + " entry in " + path + " names no sessions dir", nil
	}
	if h.Sessions.Format != antigravityFormat {
		return "", fmt.Sprintf("the %s entry in %s has sessions format %q, not %q", AntigravityAgent, path, h.Sessions.Format, antigravityFormat), nil
	}
	dir = h.Sessions.Dir
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		dir = filepath.Join(home, dir[1:])
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Sprintf("the %s sessions dir %q in %s is not absolute", AntigravityAgent, h.Sessions.Dir, path), nil
	}
	return dir, "", nil
}

// antigravitySkipLogged is the skip reason last logged. The shipper lists
// every tick and most machines have no agy, so a reason is logged when it
// changes rather than on every tick.
var antigravitySkipLogged struct {
	sync.Mutex
	reason string
}

// logAntigravitySkip logs reason once while it stays the reason; "" marks the
// adapter as listing again, so a later skip is logged afresh.
func logAntigravitySkip(reason string) {
	antigravitySkipLogged.Lock()
	defer antigravitySkipLogged.Unlock()
	if reason == antigravitySkipLogged.reason {
		return
	}
	antigravitySkipLogged.reason = reason
	if reason != "" {
		log.Printf("skip stage=list agent=%s reason=%q", AntigravityAgent, reason)
	}
}

// readAntigravityWorkspaces maps each conversation id in agy's index to its
// workspace_uris value. Opened read-only: agy owns the file, and a lock it
// holds is waited on rather than failing the read at once.
func readAntigravityWorkspaces(path string) (map[string]string, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(2000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, "SELECT conversation_id, workspace_uris FROM conversation_summaries")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, uris string
		if err := rows.Scan(&id, &uris); err != nil {
			return nil, err
		}
		out[id] = uris
	}
	return out, rows.Err()
}

// antigravityCwd is the path of the first file:// URI in a workspace_uris
// value, "" when the conversation has none yet.
func antigravityCwd(uris string) (string, error) {
	if uris == "" {
		return "", nil
	}
	var list []string
	if err := json.Unmarshal([]byte(uris), &list); err != nil {
		return "", fmt.Errorf("parse workspace_uris: %w", err)
	}
	if len(list) == 0 {
		return "", nil
	}
	u, err := url.Parse(list[0])
	if err != nil {
		return "", fmt.Errorf("parse workspace uri: %w", err)
	}
	if u.Scheme != "file" || !filepath.IsAbs(u.Path) {
		return "", fmt.Errorf("workspace uri is not an absolute file:// path")
	}
	return u.Path, nil
}
