package shipper

import (
	"maps"
	"sync"
	"time"

	"loom/transport/internal/source"
)

// fullPassInterval is how long a daemon trusts what it has seen before it
// reads every session again. A pass that skips a session on memory cannot
// see a change made behind it, such as a cursor rewound by hand or a pass
// from loom shipper once in another process; the full pass picks that up and
// drops what it held for files that have gone. A restart starts with nothing
// seen, so its first pass is a full one.
const fullPassInterval = 10 * time.Minute

// stagedSession is what a session looked like when it last captured
// successfully. Project and Cwd can come from a parent's sidecar or the
// attribution registry, outside the session's own Version, so they are
// compared too.
type stagedSession struct {
	version, path, project, cwd string
	// snapshot marks a session captured by ReadSnapshot, which a full pass
	// leaves alone: reading a Cursor store opens it, and opening a WAL
	// store writes its -shm even read-only, while its staging journal
	// carries its own state and has no cursor to rewind.
	snapshot bool
}

// seen is what earlier passes of this process found. staged lets an unchanged
// session skip capture; shipped maps a staging path to the StatVersion at
// which its ship cursor was last read equal to its size. Only successes are
// recorded, so anything that failed is tried again on the next pass.
var seen = struct {
	sync.Mutex
	staged  map[string]stagedSession
	shipped map[string]string
}{staged: map[string]stagedSession{}, shipped: map[string]string{}}

// alreadyStaged reports whether the session under key captured successfully
// as it stands. An empty version is unknown and never matches.
func alreadyStaged(key string, s stagedSession) bool {
	seen.Lock()
	defer seen.Unlock()
	return s.version != "" && seen.staged[key] == s
}

func markStaged(key string, s stagedSession) {
	seen.Lock()
	seen.staged[key] = s
	seen.Unlock()
}

// forgetSeen makes the next pass a full one.
func forgetSeen() {
	seen.Lock()
	maps.DeleteFunc(seen.staged, func(_ string, s stagedSession) bool { return !s.snapshot })
	clear(seen.shipped)
	seen.Unlock()
	source.ForgetHeads()
}
