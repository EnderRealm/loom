// Package passcost measures what one pass over a session history costs: the
// CPU it burns and the files it touches. It exists for the idle-pass
// benchmarks; docs/idle-cost.md records their figures.
package passcost

import (
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Report runs pass b.N times and reports, per pass, the process CPU time and
// the files opened, directories listed and paths statted. prepare runs before
// each pass, outside the measurement. The counts come from one further pass,
// since counting slows it.
func Report(b *testing.B, prepare, pass func()) {
	b.Helper()
	var cpu time.Duration
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		prepare()
		b.StartTimer()
		start := cpuTime(b)
		pass()
		cpu += cpuTime(b) - start
	}
	b.StopTimer()
	prepare()
	c := count(pass)
	b.ReportMetric(float64(cpu.Microseconds())/1000/float64(b.N), "cpu-ms/op")
	b.ReportMetric(float64(c.files), "files-opened/op")
	b.ReportMetric(float64(c.dirs), "dirs-listed/op")
	b.ReportMetric(float64(c.stats), "stats/op")
}

func cpuTime(b *testing.B) time.Duration {
	b.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		b.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

type counts struct{ files, dirs, stats int64 }

// count reads the calls off the allocation profile: package os allocates one
// file struct per descriptor it opens and one fileStat per path it stats, and
// at a rate of 1 the profile records every allocation. Opens that SQLite
// makes itself are not in it.
func count(pass func()) counts {
	rate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	before := profiled()
	pass()
	after := profiled()
	runtime.MemProfileRate = rate
	return counts{after.files - before.files, after.dirs - before.dirs, after.stats - before.stats}
}

// structMin separates the file struct from the *File pointing at it, which
// newFile allocates too.
const structMin = 64

func profiled() counts {
	// An allocation reaches the profile two collections after it is made.
	runtime.GC()
	runtime.GC()
	n, _ := runtime.MemProfile(nil, true)
	records := make([]runtime.MemProfileRecord, n+1000)
	n, _ = runtime.MemProfile(records, true)
	var c counts
	for _, r := range records[:n] {
		if r.AllocObjects == 0 || r.AllocBytes/r.AllocObjects < structMin {
			continue
		}
		// The allocating function is the first frame outside the runtime;
		// the path copy a stat or open makes belongs to package syscall.
		frames := runtime.CallersFrames(r.Stack())
		f, more := frames.Next()
		for more && strings.HasPrefix(f.Function, "runtime.") {
			f, more = frames.Next()
		}
		switch f.Function {
		case "os.newFile":
			next, _ := frames.Next()
			if next.Function == "os.openDirNolog" {
				c.dirs += r.AllocObjects
			} else {
				c.files += r.AllocObjects
			}
		case "os.statNolog", "os.lstatNolog":
			c.stats += r.AllocObjects
		}
	}
	return c
}
