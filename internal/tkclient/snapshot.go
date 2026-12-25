package tkclient

import (
	"github.com/EnderRealm/ticket/v8/pkg/ticket"

	"loom/internal/config"
)

// Snapshot is one reading of every ticket in every namespace, from the local
// central store or, on a machine in tk's hosted mode, from its tk server.
// Complete is false while tk could not account for every ticket, and
// Diagnostics says why. Namespaces is every namespace read in full.
type Snapshot struct {
	Tickets     []*ticket.Ticket
	Complete    bool
	Namespaces  []string
	Diagnostics []string

	Skips  []ticket.FileSkip // a local reading's, which Diagnostics renders
	Hosted bool
}

// ReadSnapshot reads every namespace once. Tickets read from a tk server carry
// their bodies and notes only when full is set; a local reading always has them.
func ReadSnapshot(full bool) (*Snapshot, error) {
	server, err := config.HostedTickets()
	if err != nil {
		return nil, err
	}
	if server.URL != "" {
		client, err := New(server)
		if err != nil {
			return nil, err
		}
		g, err := client.Graph(full)
		if err != nil {
			return nil, err
		}
		return &Snapshot{
			Tickets:     g.Tickets,
			Complete:    g.Complete,
			Namespaces:  g.Namespaces,
			Diagnostics: g.Diagnostics,
			Hosted:      true,
		}, nil
	}
	dir, err := config.CentralTicketsDir()
	if err != nil {
		return nil, err
	}
	snap, err := ticket.NewMultiStore(dir).Snapshot()
	if err != nil {
		return nil, err
	}
	return &Snapshot{
		Tickets:     snap.Tickets,
		Complete:    snap.Complete,
		Namespaces:  snap.Namespaces(),
		Diagnostics: snap.Diagnostics(),
		Skips:       snap.Skips,
	}, nil
}
