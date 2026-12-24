package tui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnderRealm/ticket/v8/pkg/ticket"

	"loom/internal/summaries"
	"loom/internal/tktest"
)

// ticketFacts is what a view can say about one ticket.
type ticketFacts struct {
	Title, Status, Type, Parent, Deps string
	Priority                          int
	Created, Completed                time.Time
}

func factsByID(tickets []*ticket.Ticket) map[string]ticketFacts {
	out := map[string]ticketFacts{}
	for _, t := range tickets {
		out[t.ID] = ticketFacts{
			Title: t.Title, Status: string(t.Status), Type: string(t.Type), Parent: t.Parent,
			Deps: strings.Join(t.Deps, " "), Priority: t.Priority,
			Created: t.Created.UTC(), Completed: t.Completed.UTC(),
		}
	}
	return out
}

func summaryIDs(s *TicketSummary) []string {
	var ids []string
	for _, t := range s.OpenTop {
		ids = append(ids, t.ID)
	}
	return ids
}

// receiveSessions puts one received session of each checkout under LOOM_HOME,
// which is what makes it a project of the dashboard.
func receiveSessions(t *testing.T, repos map[string]string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("LOOM_HOME", home)
	for name, dir := range repos {
		slug := filepath.Join(home, "received", "claude-code", "-"+name)
		if err := os.MkdirAll(slug, 0o755); err != nil {
			t.Fatal(err)
		}
		for file, body := range map[string]string{"s.jsonl": "x\n", "s.meta.json": `{"cwd":"` + dir + `"}`} {
			if err := os.WriteFile(filepath.Join(slug, file), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func loadByPath(t *testing.T) map[string]Project {
	t.Helper()
	projects, err := LoadProjects()
	if err != nil {
		t.Fatalf("LoadProjects: %v", err)
	}
	out := map[string]Project{}
	for _, p := range projects {
		out[p.Path] = p
	}
	return out
}

func activityText(ta TicketActivity) string {
	var m activityModel
	m.setSize(160, 80)
	m.setData(&summaries.ActivityView{Available: true, Since: ta.Since}, ta)
	return stripANSI(m.view())
}

// TestHostedTicketContext reads one cross-project store twice, from the
// machine holding it and through a tk server from a machine holding none, and
// requires the same tickets, project rollups and activity. It then takes the
// server and the store's completeness away and requires each view to say so.
func TestHostedTicketContext(t *testing.T) {
	store := tktest.NewStore(t)
	receiveSessions(t, store.Repos)
	since := time.Now().Add(-24 * time.Hour)

	reference := mustSnapshot(t)
	referenceProjects := loadByPath(t)
	url, stop := store.Serve(t)

	home := store.UseHosted(t, url, "")
	if entries, err := os.ReadDir(filepath.Join(home, ".ticket")); err != nil || len(entries) != 2 {
		t.Fatalf("hosted ~/.ticket = %v, %v, want the config and the token alone", entries, err)
	}
	hosted := mustSnapshot(t)

	t.Run("graph", func(t *testing.T) {
		want, got := factsByID(reference.Tickets), factsByID(hosted.Tickets)
		if len(want) != 12 || !reflect.DeepEqual(got, want) {
			t.Errorf("hosted tickets differ from the reference graph\nhosted: %+v\nlocal:  %+v", got, want)
		}
		if !hosted.Complete || !slices.Equal(hosted.Namespaces, reference.Namespaces) {
			t.Errorf("Complete=%v Namespaces=%v, want a complete read of %v", hosted.Complete, hosted.Namespaces, reference.Namespaces)
		}
		// The identities the comparison rests on, spelled out: one bare ID in
		// two projects is two tickets, and references cross projects.
		for id, want := range map[string]ticketFacts{
			"loom/shared-0005":    {Status: "done"},
			"warp/shared-0005":    {Status: "ready", Parent: "warp/platform-0002"},
			"loom/leaf-0007":      {Status: "ready", Parent: "warp/platform-0002", Deps: "warp/shared-0005 loom/shared-0005"},
			"_root/unified-0001":  {Status: "open"},
			"forge/finished-0003": {Status: "done"},
		} {
			f := got[id]
			if f.Status != want.Status || f.Parent != want.Parent || (want.Deps != "" && f.Deps != want.Deps) {
				t.Errorf("%s = %+v, want status %q parent %q deps %q", id, f, want.Status, want.Parent, want.Deps)
			}
		}
	})

	t.Run("views", func(t *testing.T) {
		if got, want := ticketActivityFrom(hosted, since), ticketActivityFrom(reference, since); !reflect.DeepEqual(got, want) {
			t.Errorf("hosted activity = %+v\nlocal = %+v", got, want)
		}
		projects := loadByPath(t)
		for name, dir := range store.Repos {
			p, ref := projects[dir], referenceProjects[dir]
			got, want := p.Tickets, ref.Tickets
			if got == nil || want == nil || p.TicketsErr != nil {
				t.Errorf("%s: hosted %+v (err %v), local %+v, want both resolved", name, got, p.TicketsErr, want)
				continue
			}
			if got.ProjectName != name || want.ProjectName != name || got.Dir != "" || !got.Complete {
				t.Errorf("%s: hosted summary is %q at %q complete=%v", name, got.ProjectName, got.Dir, got.Complete)
			}
			if got.Total != want.Total || !reflect.DeepEqual(got.Status, want.Status) || !reflect.DeepEqual(got.Type, want.Type) ||
				!reflect.DeepEqual(got.Priority, want.Priority) || !slices.Equal(summaryIDs(got), summaryIDs(want)) {
				t.Errorf("%s: hosted summary = %+v\nlocal = %+v", name, got, want)
			}
		}
	})

	t.Run("stale central root is not read", func(t *testing.T) {
		stale := t.TempDir()
		dir := filepath.Join(stale, "tickets", "loom")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stale-0001.md"), []byte("---\nid: stale-0001\nstatus: open\ntype: bug\npriority: 0\n---\n# Stale\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		store.UseHosted(t, url, "central_root: "+stale+"\n")
		if got := factsByID(mustSnapshot(t).Tickets); !reflect.DeepEqual(got, factsByID(reference.Tickets)) {
			t.Errorf("tickets = %+v, want the server's alone", got)
		}
	})

	t.Run("filing", func(t *testing.T) {
		// The duplicate check ranks titles, bodies and notes, so it has to see
		// the bodies the listing rows leave out.
		a := Artifact{ID: "cand", Scope: "loom", Title: "leaf-0007.go", TicketType: "bug", Body: "Seen again."}
		store.UseLocal(t)
		want, err := checkTicketDuplicates(a)
		if err != nil {
			t.Fatal(err)
		}
		store.UseHosted(t, url, "")
		got, err := checkTicketDuplicates(a)
		if err != nil || len(want.matches) == 0 || !reflect.DeepEqual(got, want) {
			t.Fatalf("hosted duplicates = %+v, %v\nlocal = %+v", got, err, want)
		}
		id, err := createTicket(a)
		if err != nil {
			t.Fatal(err)
		}
		if err := noteTicket(a, "warp/shared-0005"); err != nil {
			t.Fatal(err)
		}
		snap, err := readTicketSnapshot(true)
		if err != nil {
			t.Fatal(err)
		}
		if filed, ok := snap.Get(id); !ok || filed.Title != a.Title || !strings.Contains(filed.Body, "Seen again.") {
			t.Errorf("filed ticket %s = %+v, want it on the server", id, filed)
		}
		if noted, _ := snap.Get("warp/shared-0005"); len(noted.Notes) != 1 || !strings.Contains(noted.Notes[0].Text, "Seen again.") {
			t.Errorf("noted ticket = %+v, want the candidate's note", noted)
		}
	})

	t.Run("incomplete", func(t *testing.T) {
		store.Break(t, "forge")
		projects := loadByPath(t)
		loom := projects[store.Repos["loom"]]
		if loom.Tickets == nil || loom.Tickets.Complete || !strings.Contains(strings.Join(loom.Tickets.Diagnostics, "\n"), "broken-9999.md") {
			t.Fatalf("loom summary = %+v, want it incomplete, naming the file", loom.Tickets)
		}
		if view := stripANSI(newDetailModel(&loom, 160, 40).view()); !strings.Contains(view, "incomplete: ") || !strings.Contains(view, "broken-9999.md") {
			t.Errorf("detail does not show the incomplete read:\n%s", view)
		}
		ta := LoadTicketActivity(24 * time.Hour)
		if !ta.Available || ta.Complete || !strings.Contains(activityText(ta), "broken-9999.md") {
			t.Errorf("activity does not show the incomplete read: %+v", ta)
		}
		// A quiet window, and a project with no ticket read, are not known to
		// be either.
		ta.Created, ta.Closed = nil, nil
		if view := activityText(ta); strings.Contains(view, "no activity") || !strings.Contains(view, "broken-9999.md") {
			t.Errorf("activity calls an incomplete window quiet:\n%s", view)
		}
		snap := mustSnapshot(t)
		snap.Tickets = nil
		empty := Project{Name: "loom", Path: store.Repos["loom"], Tickets: ticketSummaryFrom(snap, store.Repos["loom"])}
		if row := stripANSI(dashboardModel{width: 200}.renderRow(empty, false)); !strings.Contains(row, "incomplete") {
			t.Errorf("dashboard row = %q, want the unread tickets shown as incomplete", row)
		}
	})

	unavailable := func(t *testing.T, reason string) {
		t.Helper()
		for path, p := range loadByPath(t) {
			if p.Tickets != nil || p.TicketsErr == nil {
				t.Fatalf("%s: Tickets=%+v TicketsErr=%v, want the outage", path, p.Tickets, p.TicketsErr)
			}
			if row := stripANSI(dashboardModel{width: 200}.renderRow(p, false)); !strings.Contains(row, "unavailable") {
				t.Errorf("dashboard row = %q, want the tickets unavailable", row)
			}
			view := stripANSI(newDetailModel(&p, 160, 40).view())
			if !strings.Contains(view, "tickets unavailable: "+reason) || strings.Contains(view, "no tickets found") {
				t.Errorf("detail does not show the outage:\n%s", view)
			}
			if strings.Contains(p.TicketsErr.Error(), "tktest-token") {
				t.Errorf("the error carries the token: %v", p.TicketsErr)
			}
		}
		ta := LoadTicketActivity(24 * time.Hour)
		view := activityText(ta)
		if ta.Available || !strings.Contains(view, "tk store unavailable") || strings.Contains(view, "no activity") {
			t.Errorf("activity does not show the outage:\n%s", view)
		}
		if _, err := checkTicketDuplicates(Artifact{Scope: "loom", Title: "Ticket"}); err == nil {
			t.Error("the duplicate check passed with no server to ask")
		}
	}
	t.Run("proxy 502", func(t *testing.T) {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer proxy.Close()
		store.UseHosted(t, proxy.URL, "")
		unavailable(t, "tk server")
	})
	t.Run("server down", func(t *testing.T) {
		stop()
		unavailable(t, "tk server")
	})
	// The local checkout gone before `server` is set: not hosted, and not a
	// store with no tickets either.
	t.Run("local store gone", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		if err := os.MkdirAll(filepath.Join(home, ".ticket"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".ticket", "config.yaml"), []byte("central_root: "+filepath.Join(home, "gone")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		unavailable(t, "tk central store unavailable")
	})
}
