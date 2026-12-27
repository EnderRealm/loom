package cmd

import (
	"bytes"
	"encoding/json"
	"testing"

	"loom/internal/ticketreport"
)

// runTicketReport drives a command built exactly like the registered one.
func runTicketReport(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newTicketReportCmd()
	cmd.SetArgs(args)
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	err := cmd.Execute()
	return out.String(), err
}

func TestTicketReportPrintsTheSameJSONTwice(t *testing.T) {
	args := []string{"--db", seedCostSessions(t), "--since", "2026-07-01T00:00:00Z", "--until", "2026-08-01T10:00:00Z", "--project", "loom"}
	out, err := runTicketReport(t, args...)
	if err != nil {
		t.Fatalf("ticket-report: %v", err)
	}
	var rep ticketreport.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if rep.Since != "2026-07-01T00:00:00Z" || rep.Until != "2026-08-01T10:00:00Z" || rep.Project != "loom" {
		t.Fatalf("range echo = %q/%q/%q", rep.Since, rep.Until, rep.Project)
	}
	// until is exclusive, so the second ticket's run is out.
	if len(rep.Tickets) != 1 || rep.Tickets[0].Ticket != "loom/cost-1234" || rep.Tickets[0].Runs != 1 {
		t.Fatalf("tickets = %+v, want the first ticket's one run", rep.Tickets)
	}

	again, err := runTicketReport(t, args...)
	if err != nil {
		t.Fatalf("ticket-report: %v", err)
	}
	if again != out {
		t.Fatal("two reports over the same range differ; they are meant to be diffed")
	}
}

func TestTicketReportFiltersByProject(t *testing.T) {
	out, err := runTicketReport(t, "--db", seedCostSessions(t), "--project", "ticket")
	if err != nil {
		t.Fatalf("ticket-report: %v", err)
	}
	var rep ticketreport.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if len(rep.Tickets) != 0 {
		t.Fatalf("tickets = %+v, want none of loom's", rep.Tickets)
	}
}

func TestTicketReportRejectsABadRange(t *testing.T) {
	db := seedCostSessions(t)
	if _, err := runTicketReport(t, "--db", db, "--since", "last tuesday"); err == nil {
		t.Fatal("ticket-report accepted an unparseable --since")
	}
	if _, err := runTicketReport(t, "--db", db, "--since", "2026-08-02", "--until", "2026-08-01"); err == nil {
		t.Fatal("ticket-report accepted --since after --until")
	}
}
