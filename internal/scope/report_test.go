package scope

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"loom/internal/config"
	"loom/internal/parse/summary"
	"loom/internal/summaries"
)

// addSession folds one session into summaries.db the way the summarizer does.
func addSession(t *testing.T, agent summary.Agent, sessionID, gitRemote, cwdRaw string, turns int) {
	t.Helper()
	st, err := summaries.Open(filepath.Join(config.Home(), "summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sum := &summary.SessionSummary{SessionID: sessionID, Agent: agent}
	for i := range turns {
		sum.Turns = append(sum.Turns, summary.Turn{Idx: i})
	}
	src := summaries.SourceInfo{Path: "/received/" + sessionID + ".jsonl", GitRemote: gitRemote, CwdRaw: cwdRaw}
	if err := st.WriteSummary(context.Background(), sum, src); err != nil {
		t.Fatal(err)
	}
}

// A scope with no directory appears with the counted sessions that resolve to it.
func TestStatusCountsPendingAndOnboardedScopes(t *testing.T) {
	newStore(t, "loom", "idle")
	addSession(t, summary.AgentClaude, "a", loomRemote, "", MinTurns)
	addSession(t, summary.AgentClaude, "b", loomRemote, "", MinTurns)
	addSession(t, summary.AgentClaude, "pending", warpRemote, "", MinTurns)
	addSession(t, summary.AgentClaude, "nowhere", "", "", MinTurns)
	// Not counted: a stub, and a session of another agent.
	addSession(t, summary.AgentClaude, "stub", warpRemote, "", MinTurns-1)
	addSession(t, summary.AgentCodex, "codex", warpRemote, "", MinTurns)

	rep, err := Status()
	if err != nil {
		t.Fatalf("scope status: %v", err)
	}
	want := []Stat{
		{Name: "idle", Onboarded: true},
		{Name: "loom", Onboarded: true, Sessions: 2},
		{Name: "warp", Sessions: 1},
	}
	if !reflect.DeepEqual(rep.Scopes, want) {
		t.Fatalf("scopes = %+v, want %+v", rep.Scopes, want)
	}
	if rep.Unresolved != 1 {
		t.Fatalf("unresolved = %d, want 1 (the session with no remote and no marker)", rep.Unresolved)
	}
	if rep.Sessions != 4 {
		t.Fatalf("sessions = %d, want 4", rep.Sessions)
	}
	if !rep.TruthsDirExists {
		t.Fatal("truths dir reported absent on a store the scopes above came out of")
	}
}

// A pending scope two repos derive — weft's per-run bare `origin`, from any
// project — is named before it is onboarded. An onboarded scope holding two
// remotes appears too; one repo reached over ssh and https is one normalized
// remote and does not.
func TestStatusNamesScopesFiledUnderMoreThanOneRemote(t *testing.T) {
	newStore(t, "loom", "tools")
	addSession(t, summary.AgentClaude, "ssh", "git@github.com:enderrealm/loom.git", "", MinTurns)
	addSession(t, summary.AgentClaude, "https", "https://github.com/enderrealm/loom", "", MinTurns)
	addSession(t, summary.AgentClaude, "a", "https://github.com/a/tools.git", "", MinTurns)
	addSession(t, summary.AgentClaude, "b", "https://github.com/b/tools.git", "", MinTurns)
	addSession(t, summary.AgentClaude, "weft-1", "/var/folders/x/weft-pipeline-1/origin", "", MinTurns)
	addSession(t, summary.AgentClaude, "weft-2", "/var/folders/x/weft-pipeline-2/origin", "", MinTurns)
	// A pending scope's remote is the derivation's own key, userinfo stripped.
	addSession(t, summary.AgentClaude, "cred", "https://u:secret@github.com/c/apps.git", "", MinTurns)
	addSession(t, summary.AgentClaude, "plain", "https://github.com/d/apps", "", MinTurns)
	// A marker resolution carries no remote and joins no set.
	addSession(t, summary.AgentClaude, "marked", "https://github.com/c/tools.git", newCheckout(t, "loom\n"), MinTurns)

	rep, err := Status()
	if err != nil {
		t.Fatalf("scope status: %v", err)
	}
	want := []Collision{
		{Name: "apps", Remotes: []string{"github.com/c/apps", "github.com/d/apps"}},
		{Name: "origin", Remotes: []string{"/var/folders/x/weft-pipeline-1/origin", "/var/folders/x/weft-pipeline-2/origin"}},
		{Name: "tools", Remotes: []string{"github.com/a/tools", "github.com/b/tools"}},
	}
	if !reflect.DeepEqual(rep.Collisions, want) {
		t.Fatalf("collisions = %+v, want %+v", rep.Collisions, want)
	}
}

// A host with no summaries.db is refused rather than reported as an empty
// tally: the DB lives only on the host, so on a client zero sessions per scope
// would be a number with nothing behind it. `loom status` prints the error
// under the section's header through its existing path.
func TestStatusRequiresSummaryStore(t *testing.T) {
	newStore(t, "loom")

	_, err := Status()
	want := "summaries.db not found at " + filepath.Join(config.Home(), "summaries.db") + " — run `loom summarize`"
	if err == nil || err.Error() != want {
		t.Fatalf("scope status err = %v, want %q", err, want)
	}
}

// A host with a summaries.db and no store is an empty report rather than an
// error: `loom status` runs on hosts that summarize and hold no knowledge.
func TestStatusDegradesWithoutAKnowledgeStore(t *testing.T) {
	newStore(t)
	st, err := summaries.Open(filepath.Join(config.Home(), "summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	rep, err := Status()
	if err != nil {
		t.Fatalf("scope status: %v", err)
	}
	if len(rep.Scopes) != 0 || rep.Sessions != 0 || rep.Unresolved != 0 {
		t.Fatalf("report = %+v, want an empty tally", rep)
	}
	// The fact `loom status` reports the absence from, established here rather
	// than re-stat'd there, where it could drift from the read above.
	if rep.TruthsDirExists {
		t.Fatal("truths dir reported present on a host with no store")
	}
}
