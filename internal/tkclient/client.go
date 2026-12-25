// Package tkclient reads tickets from a tk server's HTTP API, for a machine in
// tk's hosted mode, which holds no local ticket store. ReadSnapshot is the read
// that serves both kinds of machine. The package reads and never writes: loom's
// ticket writes go through the tk CLI, which has its own hosted mode. The
// contract is docs/api.md in the ticket repo, whose own client is internal to
// that module.
package tkclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/EnderRealm/ticket/v8/pkg/ticket"

	"loom/internal/config"
)

// timeout bounds one request, so a server that accepts and never answers reads
// as unavailable. It is the TUI's refresh interval: a longer one would let the
// refreshes of a hung server pile up.
const timeout = 15 * time.Second

// kindNotFound is the API's error kind for a ticket that does not exist.
const kindNotFound = "not_found"

// Client calls one tk server with this machine's bearer token, which goes in
// the Authorization header alone: never in a URL or an error.
type Client struct {
	server string
	token  string
	http   *http.Client
}

// New is a client of the server the machine's hosted-mode setting names.
func New(s config.TicketServer) (*Client, error) {
	token, err := s.Token()
	if err != nil {
		return nil, err
	}
	return &Client{server: s.URL, token: token, http: &http.Client{Timeout: timeout}}, nil
}

// Graph is one reading of every ticket on the server. IDs, parents and deps
// are as the server's snapshot holds them, epics carry their derived status,
// and Complete and Diagnostics say what the server could not read.
type Graph struct {
	Tickets     []*ticket.Ticket
	Complete    bool
	Namespaces  []string
	Diagnostics []string
}

// Graph reads the whole graph. The tickets carry bodies and notes only when
// full is set; without it the answer is a fraction of the size.
func (c *Client) Graph(full bool) (*Graph, error) {
	path := "/api/graph"
	if full {
		path += "?full=true"
	}
	var out struct {
		Complete    bool     `json:"complete"`
		Namespaces  []string `json:"namespaces"`
		Diagnostics []string `json:"diagnostics"`
		Tickets     []row    `json:"tickets"`
	}
	if err := c.do(http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	g := &Graph{Complete: out.Complete, Namespaces: out.Namespaces, Diagnostics: out.Diagnostics}
	for _, r := range out.Tickets {
		g.Tickets = append(g.Tickets, r.ticket())
	}
	return g, nil
}

// Show reads one ticket with its body. An ID no ticket has is the server's own
// "ticket not found" error; a server that cannot answer is an error naming the
// server.
func (c *Client) Show(id string) (*ticket.Ticket, error) {
	var r row
	if err := c.do(http.MethodPost, "/api/ticket_show", map[string]any{"id": id}, &r); err != nil {
		return nil, err
	}
	return r.ticket(), nil
}

func (c *Client) do(method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.server+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("tk server %s is unreachable: %w", c.server, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("tk server %s is unreachable: read the answer to %s %s: %w", c.server, method, path, err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
			Kind  string `json:"kind"`
		}
		// tk names a kind in every refusal, so an answer without one is a
		// proxy's, as Caddy's 502 is while the server is down.
		if json.Unmarshal(data, &e) != nil || e.Kind == "" {
			return fmt.Errorf("tk server %s is unavailable: %s %s answered %s", c.server, method, path, resp.Status)
		}
		if e.Kind == kindNotFound {
			return errors.New(e.Error)
		}
		if resp.StatusCode >= http.StatusInternalServerError {
			return fmt.Errorf("tk server %s is unavailable: %s", c.server, e.Error)
		}
		return fmt.Errorf("tk server %s refused %s %s: %s", c.server, method, path, e.Error)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("tk server %s: decode the answer to %s %s: %w", c.server, method, path, err)
	}
	return nil
}

// row is a ticket as the server returns it, narrowed to what loom reads. The
// body sections and notes are present in a full row and in ticket_show's.
type row struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Status      string   `json:"status"`
	Type        string   `json:"type"`
	Priority    int      `json:"priority"`
	Parent      string   `json:"parent"`
	Deps        []string `json:"deps"`
	Created     string   `json:"created"`
	Closed      string   `json:"closed"`
	Description string   `json:"description"`
	Design      string   `json:"design"`
	Acceptance  string   `json:"acceptance_criteria"`
	TestResults string   `json:"test_results"`
	Notes       []struct {
		Text string `json:"text"`
	} `json:"notes"`
}

// ticket rebuilds the ticket the library reads from a local store. The body is
// put back together from its sections, headings included, so ranking and
// search see the text a local read gives them.
func (r row) ticket() *ticket.Ticket {
	t := &ticket.Ticket{
		ID:       r.ID,
		Title:    r.Title,
		Status:   ticket.Status(r.Status),
		Type:     ticket.TicketType(r.Type),
		Priority: r.Priority,
		Parent:   r.Parent,
		Deps:     r.Deps,
	}
	// A date the ticket's file does not record is absent, and stays zero.
	t.Created, _ = time.Parse(time.RFC3339, r.Created)
	t.Completed, _ = time.Parse(time.RFC3339, r.Closed)
	for _, s := range []struct{ heading, text string }{
		{"", r.Description},
		{"Design", r.Design},
		{"Acceptance Criteria", r.Acceptance},
		{"Test Results", r.TestResults},
	} {
		if s.text != "" {
			t.Body = ticket.UpdateSection(t.Body, s.heading, s.text)
		}
	}
	for _, n := range r.Notes {
		t.Notes = append(t.Notes, ticket.Note{Text: n.Text})
	}
	return t
}
