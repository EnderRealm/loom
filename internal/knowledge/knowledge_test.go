package knowledge

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestParseArtifactEvidenceAndClaim(t *testing.T) {
	body := `---
id: loom-example-truth
title: Example truth title
scope: loom
type: truth
status: validated
evidence:
  - path: cmd/loom/cmd/relevant.go
    line: 42
    note: the ranker entry point
  - commit: abc123
    note: not a path, must be ignored
  - path: internal/knowledge/relevant.go
sources:
  - session: deadbeef
    project: loom
    path: should-not-leak-into-evidence.go
---

## Claim

The claim text spans this line and continues
onto a second line.

## Why it matters

This must not be captured as claim.
`
	a := parseArtifact(body, "/tmp/x.md", "loom", "truths", "validated")
	if a.ID != "loom-example-truth" {
		t.Errorf("ID = %q", a.ID)
	}
	if a.Title != "Example truth title" {
		t.Errorf("Title = %q", a.Title)
	}
	wantPaths := []string{"cmd/loom/cmd/relevant.go", "internal/knowledge/relevant.go"}
	if !reflect.DeepEqual(a.EvidencePaths, wantPaths) {
		t.Errorf("EvidencePaths = %v, want %v", a.EvidencePaths, wantPaths)
	}
	wantClaim := "The claim text spans this line and continues\nonto a second line."
	if a.Claim != wantClaim {
		t.Errorf("Claim = %q, want %q", a.Claim, wantClaim)
	}
}

func TestParseArtifactFirstNoticed(t *testing.T) {
	cases := []struct {
		name    string
		sources string
		want    string // "" means zero
	}{
		{
			name: "earliest of several wins",
			sources: `sources:
  - session: aaa
    project: loom
    date: 2026-04-08
    role: discovery
  - session: bbb
    date: 2026-01-17
  - date: 2026-06-30
    session: ccc
`,
			want: "2026-01-17",
		},
		{
			name:    "no sources block",
			sources: "",
		},
		{
			name: "undated source entry",
			sources: `sources:
  - session: aaa
    project: loom
    role: discovery
`,
		},
		{
			name: "unparseable date values",
			sources: `sources:
  - session: aaa
    date: <YYYY-MM-DD>
  - session: bbb
    date: 2026-13-45 to x
  - session: ccc
    date: 2026-
`,
		},
		{
			name: "range with a trailing end date",
			sources: `sources:
  - session: aaa
    date: 2026-03-19 to 2026-03-22
`,
			want: "2026-03-19",
		},
		{
			name: "slash-separated range",
			sources: `sources:
  - session: aaa
    date: 2026-03-09/2026-03-10
`,
			want: "2026-03-09",
		},
		{
			name: "earliest wins across ranges and single dates",
			sources: `sources:
  - session: aaa
    date: 2026-03-19 to 2026-03-22
  - session: bbb
    date: 2026-02-04
  - session: ccc
    date: 2026-01-30/2026-02-02
  - session: ddd
    date: <YYYY-MM-DD>
`,
			want: "2026-01-30",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "---\nid: loom-example\ntitle: Example\n" + tc.sources + "verified_at: 2020-01-01\n---\n\n## Claim\n\nyes\n"
			a := parseArtifact(body, "/tmp/x.md", "loom", "truths", "validated")
			if tc.want == "" {
				if !a.FirstNoticed.IsZero() {
					t.Fatalf("FirstNoticed = %v, want zero", a.FirstNoticed)
				}
				mtime := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
				a.Modified = mtime
				if !a.AgeBasis().Equal(mtime) {
					t.Errorf("AgeBasis = %v, want mtime %v", a.AgeBasis(), mtime)
				}
				return
			}
			if got := a.FirstNoticed.Format("2006-01-02"); got != tc.want {
				t.Fatalf("FirstNoticed = %q, want %q", got, tc.want)
			}
			a.Modified = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
			if !a.AgeBasis().Equal(a.FirstNoticed) {
				t.Errorf("AgeBasis = %v, want FirstNoticed %v", a.AgeBasis(), a.FirstNoticed)
			}
		})
	}
}

func TestParseArtifactNoFrontmatter(t *testing.T) {
	a := parseArtifact("just a body, no frontmatter\n", "/tmp/x.md", "loom", "truths", "validated")
	if a.ID != "" {
		t.Errorf("expected empty ID for frontmatter-less file, got %q", a.ID)
	}
}

// TestLoadOrdersByFirstNoticed confirms candidates still lead, and that within
// a status group the ordering follows AgeBasis (first-noticed date, mtime
// fallback) rather than mtime alone.
func TestLoadOrdersByFirstNoticed(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", root)

	write := func(rel, sources string, mtime time.Time) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		id := strings.TrimSuffix(filepath.Base(rel), ".md")
		body := "---\nid: " + id + "\ntitle: " + id + "\n" + sources + "---\n\n## Claim\n\nyes\n"
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	src := func(date string) string {
		return "sources:\n  - session: aaa\n    date: " + date + "\n"
	}

	// Oldest-first by mtime would be new-date, old-date, no-date; oldest-first
	// by first-noticed is old-date, new-date, no-date (mtime fallback).
	write("truths/loom/no-date.md", "", time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	write("truths/loom/old-date.md", src("2026-01-01"), time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	write("truths/loom/new-date.md", src("2026-06-01"), time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	write("_candidates/truths/loom/cand.md", src("2020-01-01"), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	arts, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var got []string
	for _, a := range arts {
		got = append(got, a.ID)
	}
	want := []string{"cand", "old-date", "new-date", "no-date"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// TestLoadOrdersByStatusRank pins candidate, validated, then any other status,
// oldest-first within each. The walk order puts a deprecated truth between two
// validated ones of inverted age: a comparator that leaves validated and
// deprecated incomparable cannot move the older truth past the deprecated row.
func TestLoadOrdersByStatusRank(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", root)

	write := func(rel, frontmatter string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		id := strings.TrimSuffix(filepath.Base(rel), ".md")
		body := "---\nid: " + id + "\ntitle: " + id + "\n" + frontmatter + "---\n\n## Claim\n\nyes\n"
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	src := func(date string) string {
		return "sources:\n  - session: aaa\n    date: " + date + "\n"
	}

	// truths/loom/ walks in file-name order: a-new, b-dep, c-old.
	write("truths/loom/a-new.md", src("2026-06-01"))
	write("truths/loom/b-dep.md", "status: deprecated\n"+src("2020-01-01"))
	write("truths/loom/c-old.md", src("2026-01-01"))
	write("_candidates/truths/loom/cand.md", src("2026-09-01"))

	arts, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var got []string
	for _, a := range arts {
		got = append(got, a.ID)
	}
	want := []string{"cand", "c-old", "a-new", "b-dep"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// TestLoadSkipsArtifactsWithoutFrontmatter confirms Load() drops files that
// parse to an empty ID (existing walkArtifacts behavior).
func TestLoadSkipsArtifactsWithoutFrontmatter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", root)

	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("truths/loom/good.md", "---\nid: loom-good\ntitle: Good\nstatus: validated\n---\n\n## Claim\n\nyes\n")
	mustWrite("truths/loom/bad.md", "no frontmatter at all\n")

	arts, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(arts) != 1 {
		t.Fatalf("got %d artifacts, want 1 (frontmatter-less skipped)", len(arts))
	}
	if arts[0].ID != "loom-good" {
		t.Errorf("ID = %q, want loom-good", arts[0].ID)
	}
}

// TestLoadSkipsArchivedCandidates: a candidate moved under
// _candidates/_archived/<type>/<scope>/ is out of the review queue while one of
// each type left in place stays in it, whatever status the archived file states.
func TestLoadSkipsArchivedCandidates(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", root)
	var want []string
	for _, plural := range []string{"decisions", "tickets", "truths"} {
		for _, tree := range []string{"", "_archived"} {
			id := "loom-" + plural + tree
			dir := filepath.Join(root, "_candidates", tree, plural, "loom")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			body := "---\nid: " + id + "\ntitle: T\nstatus: candidate\n---\n\n## Claim\n\nx\n"
			if err := os.WriteFile(filepath.Join(dir, id+"--20260815-102503.md"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if tree == "" {
				want = append(want, id)
			}
		}
	}

	arts, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range arts {
		got = append(got, a.ID)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loaded %v, want %v", got, want)
	}
}

// TestLoadReadsOnlyMarkdownUnderScopeDirs pins the walker's shape: a file at
// the root, directly under a type directory, or a non-.md file inside a scope
// is never an artifact, so a sidecar file never reads back as a truth or a
// candidate.
func TestLoadReadsOnlyMarkdownUnderScopeDirs(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", root)

	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sidecar := "{\"scope\": \"loom\"}\n"
	mustWrite("truths/loom/good.md", "---\nid: loom-good\ntitle: Good\nstatus: validated\n---\n\n## Claim\n\nyes\n")
	mustWrite("sidecar.json", sidecar)
	mustWrite("truths/sidecar.json", sidecar)
	mustWrite("truths/loom/sidecar.json", sidecar)
	mustWrite("_candidates/truths/loom/sidecar.json", sidecar)

	arts, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(arts) != 1 || arts[0].ID != "loom-good" {
		t.Fatalf("got %+v, want only loom-good", arts)
	}
}

func TestParseArtifactContradicts(t *testing.T) {
	cases := []struct {
		name    string
		field   string
		wantIDs []string
		wantBad []string
	}{
		{name: "absent"},
		{name: "empty flow list", field: "contradicts: []\n"},
		{
			name:    "flow list",
			field:   "contradicts: [loom-a, \"loom-b\"]\n",
			wantIDs: []string{"loom-a", "loom-b"},
		},
		{
			name:    "block list",
			field:   "contradicts:\n  - loom-a\n  - 'loom-b'\n",
			wantIDs: []string{"loom-a", "loom-b"},
		},
		{
			name:    "doc-override mapping",
			field:   "contradicts:\n  - file: skills/x/SKILL.md\n    claim: \"stale wording\"\n    status: stale\n",
			wantBad: []string{"file: skills/x/SKILL.md"},
		},
		{name: "null", field: "contradicts: null\n"},
		{name: "tilde", field: "contradicts: ~\n"},
		{
			name:    "bare id scalar",
			field:   "contradicts: loom-a\n",
			wantIDs: []string{"loom-a"},
		},
		{
			name:    "bare non-id scalar",
			field:   "contradicts: see the launchd truth\n",
			wantBad: []string{"see the launchd truth"},
		},
		{
			name:    "indented scalar without a dash",
			field:   "contradicts:\n  loom-a\n",
			wantBad: []string{"loom-a"},
		},
		{
			name:    "block mapping without a dash",
			field:   "contradicts:\n  file: docs/x.md\n  claim: old\n",
			wantBad: []string{"file: docs/x.md", "claim: old"},
		},
		{
			name:    "id after a mapping entry",
			field:   "contradicts:\n  - file: docs/x.md\n    status: stale\n  - loom-a\n",
			wantIDs: []string{"loom-a"},
			wantBad: []string{"file: docs/x.md"},
		},
		{
			name:    "unterminated flow list",
			field:   "contradicts: [loom-a, loom-b\n",
			wantBad: []string{"[loom-a, loom-b"},
		},
		{
			name:    "mixed block list",
			field:   "contradicts:\n  - loom-a\n  - path: x.go\n",
			wantIDs: []string{"loom-a"},
			wantBad: []string{"path: x.go"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "---\nid: loom-c\ntitle: C\nrelated: []\n" + tc.field + "verified_at: 2026-01-01\n---\n\n## Claim\n\nyes\n"
			a := parseArtifact(body, "/tmp/x.md", "loom", "truths", "candidate")
			if !reflect.DeepEqual(a.Contradicts, tc.wantIDs) {
				t.Errorf("Contradicts = %q, want %q", a.Contradicts, tc.wantIDs)
			}
			if !reflect.DeepEqual(a.badContradicts, tc.wantBad) {
				t.Errorf("badContradicts = %q, want %q", a.badContradicts, tc.wantBad)
			}
		})
	}
}

// TestLoadLinksContradictions pins both directions of a candidate →
// validated contradiction and the warnings for entries that resolve to no
// validated artifact.
func TestLoadLinksContradictions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", root)

	write := func(rel, id, status, contradicts string, date string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "---\nid: " + id + "\ntitle: " + id + "\nstatus: " + status +
			"\nsources:\n  - session: aaa\n    date: " + date + "\n" + contradicts + "---\n\n## Claim\n\nyes\n"
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// The validated side carries a doc-override mapping of its own, which is
	// not linked and must not warn.
	write("truths/loom/target.md", "loom-target", "validated",
		"contradicts:\n  - file: docs/x.md\n    claim: old\n", "2026-01-01")
	write("truths/loom/other.md", "loom-other", "validated", "contradicts: []\n", "2026-01-02")
	write("_candidates/truths/loom/flow--1.md", "loom-flow", "candidate",
		"contradicts: [loom-target]\n", "2026-02-01")
	write("_candidates/truths/loom/block--1.md", "loom-block", "candidate",
		"contradicts:\n  - loom-target\n  - loom-missing\n", "2026-02-02")
	write("_candidates/truths/loom/bad--1.md", "loom-bad", "candidate",
		"contradicts:\n  - path: skills/x.md\n    note: stale\n", "2026-02-03")
	write("_candidates/truths/loom/cand-target--1.md", "loom-cand-target", "candidate",
		"contradicts: [loom-flow]\n", "2026-02-04")
	write("_candidates/truths/loom/undashed--1.md", "loom-undashed", "candidate",
		"contradicts:\n  loom-target\n", "2026-02-07")
	// The same candidate id in two files, one naming the target twice: linked
	// once on each side.
	write("_candidates/truths/loom/dup--1.md", "loom-dup", "candidate",
		"contradicts: [loom-other, loom-other]\n", "2026-02-05")
	write("_candidates/truths/loom/dup--2.md", "loom-dup", "candidate",
		"contradicts: [loom-other]\n", "2026-02-06")

	arts, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	byID := map[string]Artifact{}
	for _, a := range arts {
		byID[a.ID] = a
	}

	if got, want := byID["loom-target"].ContradictedBy, []string{"loom-flow", "loom-block"}; !reflect.DeepEqual(got, want) {
		t.Errorf("loom-target ContradictedBy = %q, want %q", got, want)
	}
	if got := byID["loom-target"].ContradictsWarnings; got != nil {
		t.Errorf("validated artifact got warnings %q", got)
	}
	if got, want := byID["loom-other"].ContradictedBy, []string{"loom-dup"}; !reflect.DeepEqual(got, want) {
		t.Errorf("loom-other ContradictedBy = %q, want %q", got, want)
	}
	for _, a := range arts {
		if a.ID == "loom-dup" && !reflect.DeepEqual(a.Conflicts, []string{"loom-other"}) {
			t.Errorf("%s Conflicts = %q, want [loom-other]", a.Path, a.Conflicts)
		}
	}
	if got, want := byID["loom-flow"].Conflicts, []string{"loom-target"}; !reflect.DeepEqual(got, want) {
		t.Errorf("loom-flow Conflicts = %q, want %q", got, want)
	}
	if got, want := byID["loom-block"].Conflicts, []string{"loom-target"}; !reflect.DeepEqual(got, want) {
		t.Errorf("loom-block Conflicts = %q, want %q", got, want)
	}

	warns := map[string]string{
		"loom-block":       "loom-missing",
		"loom-bad":         "path: skills/x.md",
		"loom-cand-target": "loom-flow",
		"loom-undashed":    "loom-target",
	}
	for id, needle := range warns {
		w := byID[id].ContradictsWarnings
		if len(w) != 1 || !strings.Contains(w[0], needle) {
			t.Errorf("%s ContradictsWarnings = %q, want one naming %q", id, w, needle)
		}
		if id != "loom-block" && byID[id].Conflicts != nil {
			t.Errorf("%s Conflicts = %q, want none", id, byID[id].Conflicts)
		}
	}
}

// TestLoadReadsTicketCandidates: a ticket candidate is reviewed in the same list
// as truths and decisions, and filing it needs the tk type and the sessions it
// cites. Neither the archive of filed candidates nor a tickets/ tree outside
// _candidates/ is read: a ticket's validated home is tk.
func TestLoadReadsTicketCandidates(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOOM_KNOWLEDGE_ROOT", root)

	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	candidate := `---
id: ticket-create-repo-param
title: ticket_create repo parameter fails for central-store projects
scope: ticket
type: ticket
destination: ticket
ticket_type: bug
status: candidate
evidence:
  - path: mcp.go
    note: walks up for .tickets/
sources:
  - session: 91d979db-8c94-4f38-999b-90b028c5b543
    project: ticket
    date: 2026-03-25
  - session: 1bdf4151-b4d0-478b-8b95-22406f1dec91
  - ticket: loom/some-ticket-1234
---

## Problem

It walks up.
`
	mustWrite("_candidates/tickets/ticket/ticket-create-repo-param--20261007-110543.md", candidate)
	mustWrite("_candidates/_filed/tickets/ticket/ticket-old--20261007-110543.md", candidate)
	mustWrite("tickets/ticket/ticket-create-repo-param.md", candidate)

	arts, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(arts) != 1 {
		t.Fatalf("got %d artifacts, want the one ticket candidate", len(arts))
	}
	a := arts[0]
	if a.Type != "ticket" || a.Status != "candidate" || a.Scope != "ticket" {
		t.Errorf("Type/Status/Scope = %q/%q/%q, want ticket/candidate/ticket", a.Type, a.Status, a.Scope)
	}
	if a.TicketType != "bug" {
		t.Errorf("TicketType = %q, want bug", a.TicketType)
	}
	wantSessions := []string{"91d979db-8c94-4f38-999b-90b028c5b543", "1bdf4151-b4d0-478b-8b95-22406f1dec91"}
	if !reflect.DeepEqual(a.Sessions, wantSessions) {
		t.Errorf("Sessions = %v, want %v", a.Sessions, wantSessions)
	}
}

// TestParseArtifactEvidenceAndSources reads the entry shapes the store holds:
// both evidence forms, folded and quoted text, keys in any order, a quoted
// phrase followed by plain text that no YAML parser takes, and an entry that is
// text alone.
func TestParseArtifactEvidenceAndSources(t *testing.T) {
	a := parseArtifact(`---
id: loom-x
evidence:
  - path: a.go
    line: 433-434
    note: >-
      folded: onto
      one line
  - note: 'it''s first'
    path: b.go
  - commit: abc1234
    note: "Add gw", plugin v0.8.0
    quote: not a field loom reads
  - plain text
sources:
- session: s-1
  project: loom
  date: 2026-03-19 to 2026-03-22
  role: found it
    while looking elsewhere
- ticket: loom/x-0001
---
`, "/tmp/x.md", "loom", "truths", StateCandidate)
	wantEvidence := []Evidence{
		{Path: "a.go", Line: "433-434", Note: "folded: onto one line"},
		{Path: "b.go", Note: "it's first"},
		{Commit: "abc1234", Note: `"Add gw", plugin v0.8.0`},
		{Note: "plain text"},
	}
	if !slices.Equal(a.Evidence, wantEvidence) {
		t.Errorf("Evidence = %+v\nwant %+v", a.Evidence, wantEvidence)
	}
	wantSources := []Source{
		{Session: "s-1", Project: "loom", Date: "2026-03-19 to 2026-03-22", Role: "found it while looking elsewhere"},
		{Ticket: "loom/x-0001"},
	}
	if !slices.Equal(a.Sources, wantSources) {
		t.Errorf("Sources = %+v\nwant %+v", a.Sources, wantSources)
	}
}
