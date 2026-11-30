package shipper

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"loom/transport/internal/source"
	"loom/transport/internal/staging"
	"loom/transport/internal/wire"
)

// ServerURLEnv names the receiver's base URL for Hook, which runs where no
// config.json exists: a cloud session's VM.
const ServerURLEnv = "LOOM_SERVER_URL"

// hookResyncs bounds the 409 round trips one invocation makes. A send from 0
// to a receiver that already holds a prefix is refused once with the resume
// point; a second refusal means the transcript grew or another invocation
// shipped in between, and the next Stop picks it up.
const hookResyncs = 2

// stopHookInput is the part of Claude Code's Stop hook payload Hook reads.
type stopHookInput struct {
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
}

// Hook ships the Claude Code transcript a Stop hook names on stdin, straight
// from the transcript with no staging or cursors: a cloud session can resume
// on a fresh VM with its transcript restored and none of the local state, so
// every invocation sends from offset 0 and lets the receiver's 409 name where
// to resume. It sends no bearer token; on the cloud path the VM's egress
// proxy attaches one.
func Hook(stdin io.Reader) error {
	var in stopHookInput
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		return fmt.Errorf("parse hook input: %w", err)
	}
	if in.TranscriptPath == "" {
		return errors.New("hook input carries no transcript_path")
	}
	cfg, err := hookConfig()
	if err != nil {
		return err
	}
	return shipTranscript(cfg, in.TranscriptPath, in.Cwd)
}

// hookConfig holds LOOM_SERVER_URL to the transport rule LoadConfig applies
// to server_url, with no plaintext opt-out.
func hookConfig() (*Config, error) {
	raw := os.Getenv(ServerURLEnv)
	if raw == "" {
		return nil, fmt.Errorf("%s is not set", ServerURLEnv)
	}
	u, err := url.Parse(raw)
	if err != nil {
		// Not wrapped, for the reason LoadConfig gives.
		return nil, fmt.Errorf("%s: %w: not a valid URL; want https://host[:port]", ServerURLEnv, ErrTransportRefused)
	}
	if err := checkTransport(u, false); err != nil {
		return nil, fmt.Errorf("%s: %w", ServerURLEnv, err)
	}
	return &Config{ServerURL: raw}, nil
}

// shipTranscript sends path's complete lines from offset 0, then from the
// receiver's ExpectedFrom when it already holds a prefix. Project and session
// are named as the Claude adapter names them: the projects-dir slug and the
// file stem.
func shipTranscript(cfg *Config, path, cwd string) error {
	e := staging.Entry{
		Agent:     source.ClaudeAgent,
		Project:   filepath.Base(filepath.Dir(path)),
		SessionID: strings.TrimSuffix(filepath.Base(path), ".jsonl"),
	}
	var identity *wire.ProjectIdentity
	if cwd != "" {
		identity = &wire.ProjectIdentity{
			GitRemote: resolveGitRemote(cwd),
			Cwd:       cwd,
			RootSlug:  e.Project,
		}
	}
	from := int64(0)
	for attempt := 0; ; attempt++ {
		lines, to, err := source.ReadDelta(path, from)
		if err != nil {
			return fmt.Errorf("read transcript: %w", err)
		}
		if len(lines) == 0 {
			log.Printf("hook agent=%s project=%s session=%s nothing to ship from %d", e.Agent, e.Project, e.SessionID, from)
			return nil
		}
		req := wire.IngestRequest{
			Agent:           e.Agent,
			Project:         e.Project,
			SessionID:       e.SessionID,
			FromOffset:      from,
			ToOffset:        to,
			Lines:           lines,
			ProjectIdentity: identity,
		}
		accepted, err := postIngestWithRetry(cfg, req, e)
		var resyncErr *wire.ResyncError
		if errors.As(err, &resyncErr) && attempt < hookResyncs {
			log.Printf("resync agent=%s project=%s session=%s offset=%d→%d (server expects %d: %s)",
				e.Agent, e.Project, e.SessionID, from, resyncErr.ExpectedFrom, resyncErr.ExpectedFrom, resyncErr.Detail)
			from = resyncErr.ExpectedFrom
			continue
		}
		if err != nil {
			return fmt.Errorf("ship agent=%s project=%s session=%s class=%s offset=%d→%d: %w",
				e.Agent, e.Project, e.SessionID, classify(err), from, to, err)
		}
		log.Printf("ship agent=%s project=%s session=%s offset=%d→%d lines=%d",
			e.Agent, e.Project, e.SessionID, from, accepted, len(lines))
		return nil
	}
}
