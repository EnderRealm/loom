package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/escapes"
	"loom/internal/parse/summary"
	"loom/internal/summaries"
	"loom/internal/synthesis"
	"loom/internal/tktest"
)

// TestHostedRelevantTicket ranks the same ticket read locally and through a tk
// server from a machine with no store, then requires an outage in each of its
// forms to read differently from a ticket that does not exist.
func TestHostedRelevantTicket(t *testing.T) {
	store := tktest.NewStore(t)
	knowledgeRoot := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", knowledgeRoot)
	// One truth per signal: cited by the ticket's parent in another project,
	// naming a file only the ticket's Design section names, and sharing words
	// with a section heading and the description.
	for id, body := range map[string]string{
		"by-citation": "scope: loom\n---\n\n## Claim\n\nFiled under platform-0002.\n",
		"by-path":     "scope: loom\nevidence:\n  - path: cmd/loom-leaf-0007.go\n---\n\n## Claim\n\nUnrelated words.\n",
		"by-keyword":  "scope: loom\n---\n\n## Claim\n\nEvery acceptance matters.\n",
	} {
		path := filepath.Join(knowledgeRoot, "truths", "loom", id+".md")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		doc := "---\nid: " + id + "\ntitle: Truth\ntype: truth\nstatus: validated\n" + body
		if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const id = "loom/leaf-0007"
	want, err := runRelevant(t, id)
	if err != nil {
		t.Fatalf("local: %v", err)
	}
	for _, signal := range []string{"by-citation", "by-path", "by-keyword"} {
		if !strings.Contains(want, signal) {
			t.Fatalf("local ranking lacks %s:\n%s", signal, want)
		}
	}

	url, stop := store.Serve(t)
	store.UseHosted(t, url, "")
	if got, err := runRelevant(t, id); err != nil || got != want {
		t.Errorf("hosted ranking = %v\n%s\nlocal:\n%s", err, got, want)
	}
	// The bare ID exists in two projects; the qualified one names one of them.
	if out, err := runRelevant(t, "warp/shared-0005"); err != nil || !strings.HasPrefix(out, "# Relevant knowledge for warp/shared-0005\n") {
		t.Errorf("warp/shared-0005: %v\n%s", err, out)
	}

	_, err = runRelevant(t, "loom/nope-0000")
	if err == nil || !strings.Contains(err.Error(), "ticket not found") || strings.Contains(err.Error(), "tk server") {
		t.Errorf("missing ticket: err = %v, want it reported as not found", err)
	}

	outage := func(name, wantText string) {
		t.Helper()
		_, err := runRelevant(t, id)
		if err == nil || !strings.Contains(err.Error(), wantText) || strings.Contains(err.Error(), "not found") {
			t.Errorf("%s: err = %v, want %q and nothing about a missing ticket", name, err, wantText)
		}
	}
	for _, c := range []struct {
		name, body, want string
		status           int
	}{
		{"proxy 502 with no body", "", "is unavailable", http.StatusBadGateway},
		{"store unreadable", `{"error":"read the ticket graph: permission denied","kind":"unavailable"}`, "is unavailable", http.StatusServiceUnavailable},
		{"404 from something that is not tk", "<html>404</html>", "is unavailable", http.StatusNotFound},
		{"token refused", `{"error":"no configured client","kind":"unauthenticated"}`, "refused", http.StatusUnauthorized},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		store.UseHosted(t, srv.URL, "")
		outage(c.name, c.want)
		srv.Close()
	}
	store.UseHosted(t, url, "")
	stop()
	outage("server down", "is unreachable")
}

// TestHostedSynthesisAndEscapes runs synthesis-input and escapes, which read
// tickets through the tk CLI, over one store: locally, then with the CLI in
// hosted mode on a machine with no store. Project attribution and the done
// bugs selected must not differ.
func TestHostedSynthesisAndEscapes(t *testing.T) {
	store := tktest.NewStore(t)
	home := t.TempDir()
	t.Setenv("LOOM_HOME", home)

	// A loom commit that a done bug's fix later rewrites, so escapes has an
	// attribution to make.
	loomRepo := store.Repos["loom"]
	commit := func(content, subject string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(loomRepo, "a.go"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		tktest.Git(t, loomRepo, "add", "a.go")
		tktest.Git(t, loomRepo, "commit", "-q", "-m", subject)
		return tktest.Git(t, loomRepo, "rev-parse", "HEAD")
	}
	introduced := commit("package a\n\nvar wrong = 1\n", "[loom/half-0004] Add a")
	commit("package a\n\nvar right = 2\n", "[loom/shared-0005] Fix a")

	st, err := summaries.Open(filepath.Join(home, "summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// One session per checkout, each found by a different resolution rule, and
	// one in a subdirectory of loom's.
	sub := filepath.Join(loomRepo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for id, s := range map[string]struct{ cwd, hash, subject string }{
		"loom-author": {loomRepo, introduced[:7], "[loom/half-0004] Add a"},
		"loom-sub":    {sub, "aaaaaaa", "Tidy"},
		"warp-work":   {store.Repos["warp"], "bbbbbbb", "Tidy"},
		"forge-work":  {store.Repos["forge"], "ccccccc", "Tidy"},
		"elsewhere":   {t.TempDir(), "ddddddd", "Tidy"},
	} {
		sum := &summary.SessionSummary{SessionID: id, Agent: summary.AgentClaude, StartTime: now.Add(-time.Hour), EndTime: now,
			ToolCalls: []summary.ToolCall{{Kind: summary.KindBash, StartedAt: now.Add(-time.Hour), ResultSummary: "[main " + s.hash + "] " + s.subject}}}
		if err := st.WriteSummary(context.Background(), sum, summaries.SourceInfo{Path: "/tmp/" + id + ".jsonl", CwdRaw: s.cwd}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	type result struct {
		synthesis map[string]string // project → its input, window aside
		sessions  map[string]string // project → its unticketed sessions
		escapes   string            // the per-bug JSONL
		report    string
	}
	read := func() result {
		t.Helper()
		r := result{synthesis: map[string]string{}, sessions: map[string]string{}}
		for _, project := range []string{"loom", "warp", "forge"} {
			out, stderr, err := runSynthesisInput(t, "--project", project, "--since", "1d")
			if err != nil {
				t.Fatalf("synthesis-input %s: %v\n%s", project, err, stderr)
			}
			var in synthesis.Input
			if err := json.Unmarshal([]byte(out), &in); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, s := range in.UnticketedSessions {
				ids = append(ids, s.SessionID)
			}
			slices.Sort(ids)
			r.sessions[project] = strings.Join(ids, ",")
			in.Since, in.Until = time.Time{}, time.Time{}
			data, err := json.MarshalIndent(in, "", " ")
			if err != nil {
				t.Fatal(err)
			}
			r.synthesis[project] = string(data)
		}
		jsonl := filepath.Join(home, "escapes.jsonl")
		cmd := newEscapesCmd()
		cmd.SetArgs(nil)
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("escapes: %v\n%s", err, errOut.String())
		}
		data, err := os.ReadFile(jsonl)
		if err != nil {
			t.Fatal(err)
		}
		r.escapes, r.report = string(data), out.String()
		return r
	}

	local := read()
	url, stop := store.Serve(t)
	store.UseHosted(t, url, "")
	hosted := read()

	for project, want := range map[string]string{"loom": "loom-sub", "warp": "warp-work", "forge": "forge-work"} {
		if local.sessions[project] != want || hosted.sessions[project] != want {
			t.Errorf("%s unticketed sessions: hosted %q, local %q, want %q", project, hosted.sessions[project], local.sessions[project], want)
		}
		if hosted.synthesis[project] != local.synthesis[project] {
			t.Errorf("%s synthesis input differs\nhosted: %s\nlocal: %s", project, hosted.synthesis[project], local.synthesis[project])
		}
	}
	if hosted.escapes != local.escapes || hosted.report != local.report {
		t.Errorf("escapes differ\nhosted: %s%s\nlocal: %s%s", hosted.escapes, hosted.report, local.escapes, local.report)
	}
	var bugs []string
	for _, line := range strings.Split(strings.TrimSpace(hosted.escapes), "\n") {
		var rec escapes.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		bugs = append(bugs, rec.Ticket)
		if rec.Ticket == "loom/shared-0005" && (rec.Class != escapes.ClassSingle || rec.Introducing[0].Session == nil) {
			t.Errorf("%s = %+v, want it blamed on the loom session's commit", rec.Ticket, rec)
		}
	}
	if want := "forge/shipped-0009 loom/shared-0005 warp/crash-0006"; strings.Join(bugs, " ") != want {
		t.Errorf("done bugs = %v, want %s", bugs, want)
	}

	// With the server gone both fail, naming it, rather than reading a history
	// with no tickets.
	stop()
	if _, stderr, err := runSynthesisInput(t, "--project", "loom", "--since", "1d"); err == nil || !strings.Contains(stderr, "unreachable") {
		t.Errorf("synthesis-input with the server down: err = %v, stderr = %s", err, stderr)
	}
	if _, err := escapes.LoadStore(); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Errorf("escapes with the server down: err = %v", err)
	}
}
