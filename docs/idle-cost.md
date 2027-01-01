# Idle cost of the shipper and summarizer

The shipper ticks every few seconds and the summarizer sweeps as often, so
what one pass costs when nothing has changed is most of what either costs over
a day. This records that cost before and after the change that made both
remember what they have already seen
(`loom/shipper-summarizer-repeatedly-f379`).

## What the passes do now

A pass still visits every session, but decides from `stat` alone whether one
needs reading:

- **Capture.** The Claude Code and Codex listings keep each transcript's
  parsed head (its cwd, a rollout's start time and import flag) and a
  subagent's sidecar metadata under the size and mtime of both files
  (`source.StatVersion`, following symlinks), and set it as the session's
  `Version`. Capture skips a session whose version, path, project and cwd
  match its last successful capture, the check Cursor snapshot sessions
  already had. A read that failed is never remembered, so it is retried.
- **Ship.** A staged transcript found fully shipped (ship cursor equal to its
  size) is remembered under its version and skipped while the version holds:
  no cursor, sidecar or contents read. Sidecars are read only for a
  transcript with something to ship. The pending count the tick saves is
  taken in the same walk, by the same rule `loom status` uses, which still
  measures from disk. Transcripts sharing a key are never remembered.
- **Summarize.** The size-and-mtime check, subagent mtimes included, runs
  before anything is opened. A session whose row the database reported
  current, or an import copy already purged, is remembered with the folds the
  store already kept, so later sweeps neither open its files nor query its
  row.
- **Full pass.** Every 10 minutes, and on every start, the shipper drops what
  it remembers about Claude and Codex sessions and staging, and the watch
  summarizer drops what it remembers about rows it found current. The next
  pass reads everything, so a change made behind the memory (a cursor edited
  by hand, `loom shipper once` in another process, a row rewritten by
  another process) is seen within 10 minutes, and memory held for files that
  have gone is released.

What the memory cannot see between full passes: a file rewritten in place to
the same size with the same mtime, and any edit to a cursor, staged file or
database row that does not go through the running process. Cursor snapshot
sessions keep their memory across full passes, as before this change, since
re-reading every store opens it and writes its `-shm`. Folds the summarizer
made itself are kept too, because two files resolving to one row are told
apart by them alone.

## What `loom status` reads

`loom status` is a new process each time and holds none of that memory. It
takes its counts from disk: the head of every Claude Code and Codex
transcript, every source and ship cursor, and the metadata of every Cursor
store. Claude Code projects are listed concurrently, since with no remembered
heads that listing is the longest part of the reading.

A Cursor session's contents it mostly does not read. Every successful capture
records, in a `.capture.json` beside the staged journal, the version of the
source it covered and the `source.StatVersion` of the journal it left. While
both hold, nothing is pending and neither is opened. With no record, a
malformed one or either version moved, the store is read and compared with the
journal in full, as capture would. Only capture writes the record, so a session
staged by an earlier release gets one on the first pass after the daemon
starts. A record that could not be written is logged and tried again on the
next tick, and the capture stands.

The record cannot see a store rewritten in place to the same size with the
same mtime. The running daemon's capture cannot either.

On the Studio on 2027-01-01, over one frozen copy of its state (292 Cursor
stores, 2,080 Claude Code transcripts, about 16,600 staged files), a build with
Go 1.26, as releases are, took 2.60 to 2.70 s before and 0.64 to 0.89 s after,
five runs each at a load average of 7 on 16 cores, with every count equal.

## Method

Each stage runs as a Go benchmark over a generated history in temporary
`HOME` and `LOOM_HOME` directories, shaped like a long-lived server's:

| Stage | Corpus |
|---|---|
| Capture | 15,000 source transcripts already captured: 4,400 Claude Code sessions, 6,600 subagent transcripts (with sidecars) under 900 of them, 4,000 Codex rollouts. Each Claude session and rollout has a 22 KB head before its cwd, the median measured on the live tree. |
| Ship | The same 15,000 transcripts staged with their sidecars and ship cursors at their sizes; the source trees are empty, so the tick's capture does nothing. One `Once()` per pass against a loopback receiver stub. |
| Summarize | 9,000 received sessions (4,700 Claude Code, 4,300 Codex) and 7,000 subagent transcripts, folded by an earlier process; each pass is a sweep by a store opened after that fold. |

`idle` changes nothing between passes; `one-changing` appends a line to one
transcript before each. `cpu-ms/op` is the process's user and system CPU per
pass from `getrusage`. Files opened, directories listed and paths statted
come from one further pass with the allocation profile recording every
allocation (`internal/passcost`); SQLite's own file access is not in them.

```sh
go test ./transport/shipper -run '^$' -bench 'Capture|Ship' -benchtime 20x -timeout 30m
go test ./internal/summarize -run '^$' -bench Summarize -benchtime 20x -timeout 30m
```

The "before" column is the same benchmarks run on commit `82a9fd7`, with
`internal/passcost/` and both packages' `idle_test.go` and
`idle_bench_test.go` copied in. Add
`-cpuprofile` and a single `-bench` stage for the profiles.

Machine: Apple M4 Max, 16 cores, macOS (Darwin 27.2), Go 1.27.1, APFS. The
host was running other agents throughout; the one-minute load average was
13 to 30 during the runs, so the CPU figures carry that noise. The file
counts are exact and do not.

## Results

20 passes each, 2026-12-21.

| Stage | Pass | CPU ms before | CPU ms after | Files opened before | after | Dirs listed before | after | Stats before | after |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| Capture | idle | 2,061 | 127 | 58,200 | 0 | 933 | 933 | 903 | 22,503 |
| Capture | one changing | 2,129 | 133 | 58,208 | 11 | 933 | 933 | 908 | 22,508 |
| Ship | idle | 2,897 | 116 | 88,204 | 4 | 1,811 | 906 | 15,006 | 15,006 |
| Ship | one changing | 2,823 | 110 | 88,205 | 9 | 1,811 | 906 | 15,008 | 15,009 |
| Summarize | idle | 731 | 138 | 13,300 | 0 | 1,804 | 1,804 | 16,008 | 16,008 |
| Summarize | one changing | 695 | 133 | 13,301 | 2 | 1,804 | 1,804 | 16,008 | 16,008 |

The four files a shipper tick still opens are its config, its lock, and the
notify state it reads and writes. A changed session's fold costs what it did before; only the sessions
around it got cheaper.

## Where the CPU went

Before, 92% (capture), 96% (ship) and 76% (summarize) of profile samples were
in system calls: opening, reading and closing small files, once or more per
session per pass. By function, as a share of each stage's samples:

- **Capture** (`captureAdapters`): listing Claude Code sessions 34%, of which
  reading each transcript's head for its cwd 22% and each subagent sidecar
  9%; listing Codex rollouts and parsing each head 10%; reading every source
  cursor 24%; opening every source to find no new bytes 18%; re-reading every
  staged subagent sidecar to compare it 13%.
- **Ship** (`Once`): `staging.List`, run twice per tick (ship pass and pending
  count), 54%, nearly all reading every identity sidecar (34%) and subagent
  sidecar (15%); reading every ship cursor, also twice, 31%; opening every
  staged file to find nothing to ship 14%.
- **Summarize** (the idle sweeps): reading every identity sidecar 37%;
  opening every Codex rollout to check for an import copy 21%; one SQLite
  row lookup per session 18%; listing and statting subagent transcripts 12%.

After, an idle pass is a `stat` per transcript and sidecar plus the
directory listings needed to find them. In the capture profile `StatVersion`
is 64% of the pass; in the ship profile `staging.List`'s directory reads are
60% and `StatVersion` 39%. The summarizer's remaining
cost is the walk and `newestSubagentMtime` (45% of the sweep), which still
lists each session's
`subagents/` directory so a growing subagent transcript keeps counting
toward its parent's currency.

## In production, before

On the installed release (Studio, 2026-12-21, five-second intervals, about
14,800 staged and 8,900 received sessions, 2,231 Claude Code and Codex source
transcripts), `ps` showed the shipper using 41 CPU-seconds and the summarizer
15 in one 60-second window: 69% and 24% of a core. No production figure for
the new code is recorded here.
