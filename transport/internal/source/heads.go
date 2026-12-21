package source

import (
	"sync"
	"time"
)

// head is what a listing parses off the start of a transcript, and off the
// sidecar beside it, kept under the StatVersion of both at the time.
type head struct {
	version  string
	cwd      string
	start    time.Time
	imported bool
	subagent Subagent
}

// heads keeps each transcript's head so a listing does not reopen and reparse
// a file whose stat has not moved. A head read with an error is never kept, so
// the next listing reads it again. loom status lists adapters concurrently,
// hence the lock.
var heads = struct {
	sync.Mutex
	entries map[string]head
}{entries: map[string]head{}}

// knownHead returns the head kept for path when it was read at version.
func knownHead(path, version string) (head, bool) {
	if version == "" {
		return head{}, false
	}
	heads.Lock()
	defer heads.Unlock()
	h, ok := heads.entries[path]
	return h, ok && h.version == version
}

func keepHead(path string, h head) {
	if h.version == "" {
		return
	}
	heads.Lock()
	heads.entries[path] = h
	heads.Unlock()
}

// ForgetHeads drops every kept head: the next listing reads each transcript
// afresh, and one that has gone from disk is no longer held.
func ForgetHeads() {
	heads.Lock()
	clear(heads.entries)
	heads.Unlock()
}
