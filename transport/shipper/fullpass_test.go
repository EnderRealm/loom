package shipper

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/config"
	"loom/transport/cursor"
	"loom/transport/internal/notify"
	"loom/transport/internal/source"
	"loom/transport/internal/staging"
)

// While the receiver is down a tick still counts what is pending without
// reading what it knows is shipped, and the records held back land exactly
// once on the first tick it is back.
func TestOutageHoldsAndDeliversOnce(t *testing.T) {
	fx := newIdleFixture(t)
	fx.tick(t, "done captured=4 capture-failed=0 shipped=4 skipped=0 failed=0 pending=0")
	fx.seal(t)
	fx.recv.down = true
	appendFile(t, fx.busy, claudeLine(busyClaude, "two"))
	fx.tick(t, "done captured=1 capture-failed=0 ship-skipped pending=1")
	appendFile(t, fx.busy, claudeLine(busyClaude, "three"))
	fx.tick(t, "done captured=1 capture-failed=0 ship-skipped pending=1")
	fx.recv.down = false
	fx.tick(t, "done captured=0 capture-failed=0 shipped=1 skipped=3 failed=0 pending=0")
	want := claudeLine(busyClaude, "one") + claudeLine(busyClaude, "two") + claudeLine(busyClaude, "three")
	if got := fx.recv.sessions[busyClaude]; got != want {
		t.Errorf("landed %q, want %q", got, want)
	}
}

// A restart, or the periodic full pass, starts from nothing seen: records
// written while the shipper was stopped are caught up exactly once, and what
// was already shipped is not sent again.
func TestRestartCatchesUpOnce(t *testing.T) {
	fx := newIdleFixture(t)
	fx.tick(t, "done captured=4 capture-failed=0 shipped=4 skipped=0 failed=0 pending=0")
	appendFile(t, fx.busy, claudeLine(busyClaude, "two"))
	appendFile(t, fx.agent, claudeLine(idleClaude, "sub two"))
	forgetSeen()
	fx.tick(t, "done captured=2 capture-failed=0 shipped=2 skipped=2 failed=0 pending=0")
	fx.tick(t, "done captured=0 capture-failed=0 shipped=0 skipped=4 failed=0 pending=0")
	if got, want := fx.recv.sessions[busyClaude], claudeLine(busyClaude, "one")+claudeLine(busyClaude, "two"); got != want {
		t.Errorf("busy landed %q, want %q", got, want)
	}
	if got, want := fx.recv.sessions[idleAgent], claudeLine(idleClaude, "sub")+claudeLine(idleClaude, "sub two"); got != want {
		t.Errorf("subagent landed %q, want %q", got, want)
	}
}

// What changes behind the shipper's memory is seen on the next full pass: a
// ship cursor rewound by hand is resynced from the receiver, not re-sent.
func TestFullPassSeesChangesBehindMemory(t *testing.T) {
	fx := newIdleFixture(t)
	fx.tick(t, "done captured=4 capture-failed=0 shipped=4 skipped=0 failed=0 pending=0")
	if err := cursor.Write(cursor.KindShip, source.ClaudeAgent, idleClaude, 0); err != nil {
		t.Fatal(err)
	}
	fx.tick(t, "done captured=0 capture-failed=0 shipped=0 skipped=4 failed=0 pending=0")
	forgetSeen()
	fx.tick(t, "done captured=0 capture-failed=0 shipped=0 skipped=3 failed=0 pending=0")
	if !strings.Contains(fx.logs.String(), "resync agent=claude-code project="+idleProject+" session="+idleClaude) {
		t.Errorf("no resync for the rewound cursor:\n%s", fx.logs)
	}
	fx.tick(t, "done captured=0 capture-failed=0 shipped=0 skipped=4 failed=0 pending=0")
	if got, want := fx.recv.sessions[idleClaude], claudeLine(idleClaude, "one"); got != want {
		t.Errorf("landed %q, want %q", got, want)
	}
}

// The count a tick leaves in the notify state is the one loom status measures
// from disk: transcripts sharing a key and a cursor that cannot be read stay
// pending tick after tick, and what the tick remembers as shipped is not.
func TestTickPendingMatchesDisk(t *testing.T) {
	fx := newIdleFixture(t)
	fx.tick(t, "done captured=4 capture-failed=0 shipped=4 skipped=0 failed=0 pending=0")
	if err := staging.Append(source.ClaudeAgent, "-elsewhere", "", idleClaude, []byte(claudeLine(idleClaude, "copy"))); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0 file")
	}
	appendFile(t, fx.busy, claudeLine(busyClaude, "two"))
	if err := os.Chmod(filepath.Join(config.TransportDir(), "cursors", "ship", source.ClaudeAgent, busyClaude+".cursor"), 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		fx.logs.Reset()
		Once()
		state, err := notify.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		disk, err := pendingSessions(nil)
		if err == nil {
			t.Fatal("disk measure read every cursor, sealed ones included")
		}
		want := map[string]bool{
			notify.SessionKey(source.ClaudeAgent, idleClaude): true,
			notify.SessionKey(source.ClaudeAgent, busyClaude): true,
		}
		if !maps.Equal(state.PendingSessions, want) || !maps.Equal(disk, want) {
			t.Fatalf("tick pending %v, disk pending %v, want %v\n%s", state.PendingSessions, disk, want, fx.logs)
		}
	}
}

// Claude Code can write a subagent's sidecar after the transcript's bytes
// were captured; the session's version covers the sidecar, so the next tick
// stages it even though the transcript has not changed.
func TestLateSidecarIsStaged(t *testing.T) {
	fx := newIdleFixture(t)
	fx.tick(t, "done captured=4 capture-failed=0 shipped=4 skipped=0 failed=0 pending=0")
	writeFile(t, fx.sidecar, `{"agentType":"reviewer","toolUseId":"toolu_A","description":"Contract lens"}`)
	fx.tick(t, "done captured=0 capture-failed=0 shipped=0 skipped=4 failed=0 pending=0")
	sub, err := staging.ReadSubagent(source.ClaudeAgent, idleProject, idleClaude, idleAgent)
	if err != nil || sub.Description != "Contract lens" {
		t.Errorf("staged sidecar = %+v, %v; want the late description", sub, err)
	}
}
