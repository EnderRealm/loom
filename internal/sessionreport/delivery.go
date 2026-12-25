package sessionreport

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/config"
	"loom/transport/cursor"
)

// File states of a transcript copy.
const (
	FilePresent    = "present"
	FileAbsent     = "absent"
	FileUnreadable = "unreadable"
	// FileUnknown: the summary names no file under this loom's received tree,
	// so there is nowhere to look.
	FileUnknown = "unknown"
)

// Delivery is where the session's transcript stands on this host, as the TUI's
// session list shows it: the received copy, the staged one and how much of it
// is still to ship, and whether the summary covers the received bytes.
type Delivery struct {
	Received Received `json:"received"`
	Staged   Staged   `json:"staged"`
	// SummaryCurrent is null when the received copy could not be compared.
	SummaryCurrent *bool      `json:"summary_current"`
	SummarizedAt   *time.Time `json:"summarized_at"`
}

type Received struct {
	State      string     `json:"state"`
	Bytes      *int64     `json:"bytes"`
	ModifiedAt *time.Time `json:"modified_at"`
	Error      *string    `json:"error"`
}

type Staged struct {
	State        string  `json:"state"`
	Bytes        *int64  `json:"bytes"`
	ShippedBytes *int64  `json:"shipped_bytes"`
	PendingBytes *int64  `json:"pending_bytes"`
	Error        *string `json:"error"`
}

// source is the received file a summary was folded from, as it stood then.
type source struct {
	path         string
	size         int64
	mtime        time.Time
	summarizedAt time.Time
}

func readDelivery(src source) Delivery {
	d := Delivery{
		Received:     Received{State: FileUnknown},
		Staged:       Staged{State: FileUnknown},
		SummarizedAt: timePtr(src.summarizedAt),
	}
	if src.path == "" {
		return d
	}
	state, info, msg := statFile(src.path)
	d.Received = Received{State: state, Error: msg}
	if info != nil {
		size, mtime := info.Size(), info.ModTime().UTC()
		d.Received.Bytes, d.Received.ModifiedAt = &size, &mtime
		// A parent's recorded mtime is its newest subagent's, so it may be
		// later than its own file's.
		current := size == src.size && !mtime.After(src.mtime)
		d.SummaryCurrent = &current
	}

	// The staging tree mirrors the received one.
	rel, err := filepath.Rel(filepath.Join(config.Home(), "received"), src.path)
	if err != nil || !filepath.IsLocal(rel) {
		return d
	}
	state, info, msg = statFile(filepath.Join(config.TransportDir(), "staging", rel))
	d.Staged = Staged{State: state, Error: msg}
	if info == nil {
		return d
	}
	size := info.Size()
	d.Staged.Bytes = &size
	agent, _, _ := strings.Cut(rel, string(filepath.Separator))
	shipped, err := cursor.Read(cursor.KindShip, agent, cursorKey(rel))
	if err != nil {
		d.Staged.State, d.Staged.Error = FileUnreadable, strPtr(err.Error())
		return d
	}
	pending := max(size-shipped, 0)
	d.Staged.ShippedBytes, d.Staged.PendingBytes = &shipped, &pending
	return d
}

// cursorKey is the shipper's cursor key for a transcript path: its session id,
// under its parent's for a file in <parent>/subagents/.
func cursorKey(rel string) string {
	id := strings.TrimSuffix(filepath.Base(rel), ".jsonl")
	if dir := filepath.Dir(rel); filepath.Base(dir) == "subagents" {
		return filepath.Base(filepath.Dir(dir)) + "." + id
	}
	return id
}

func statFile(path string) (state string, info fs.FileInfo, msg *string) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return FileAbsent, nil, nil
	case err != nil:
		return FileUnreadable, nil, strPtr(err.Error())
	}
	return FilePresent, info, nil
}
