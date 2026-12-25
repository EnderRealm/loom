# Session report

Two commands read the sessions in `summaries.db` for a program:

```sh
loom sessions --project loom --project ticket --since 2026-12-20 --until 2026-12-21
loom session-report --agent claude-code --session <id> --since 2026-12-20T09:00:00Z
```

`loom sessions` enumerates sessions for a set of projects and a time range.
`loom session-report` follows one of them to its tool usage, commits, delivery
and events. Each prints one JSON document. They cover what the TUI shows of a
session, so a consumer reads neither the TUI's output nor a transcript, and
they say nothing about how to draw it.

Both read what the rest of loom reads: runs are `internal/runs`' executions
(`docs/execution-records.md`), commits and ticket markers the ones
`synthesis-input` joins on, projects the ones `project-state` attributes to.
They run on the host whose `~/.loom/role` is `server`, the one that has a
`summaries.db`. The code is `internal/sessionreport`.

## Outcomes

| `state` | Meaning | `sessions` / `session` | Exit |
| --- | --- | --- | --- |
| `ok` | Answered. | the sessions / the session | 0 |
| `empty` | `sessions` only: the store was read and nothing matches. | `[]` | 0 |
| `not_found` | `session-report` only: the store holds no such session. It may not have been folded yet; see [Partial coverage](#partial-coverage). | `null` | 1 |
| `unavailable` | The question could not be answered. `reason` says why. | `null` | 1 |

`reason` is null except when unavailable, where it is `{code, detail}`:

| `code` | Meaning |
| --- | --- |
| `store_missing` | No `summaries.db` at the path: not the server, or never summarized. |
| `store_outdated` | A schema older than 12. `loom summarize --rebuild` refolds it. |
| `store_unreadable` | The file is there and could not be read as a summary database. |
| `projects_unreadable` | tk's project configuration could not be read, so no session can be attributed. One checkout that fails is `coverage.checkouts_failed` instead. |

The document is all of stdout. When the exit status is 1, stderr carries one
line, which is `reason.detail` for an unavailable document. A request loom
refuses (an unparseable time, an empty range, a limit out of bounds, a cursor it
did not issue, a missing `--session`) prints no document at all.

## Selection

**Project** is the tk project name, the first half of `project/id`. `--project`
repeats; without it every session is listed. A session is selected for a project
when either holds:

- its checkout resolves to the project, by the rule `project-state` uses
  (`docs/project-state.md`). This is the session's `project`;
- one of its `tickets` is the project's: a run or a commit marker ties it to one.

The second is there because a checkout that no longer exists often resolves to
nothing. Weft's attempts run in worktrees and routed lenses in throwaway
directories, and both are removed when they finish. Such a session has
`project: null` and is found through its run. It also means a session run in one
project's checkout for another's ticket is listed for both, so per-project counts
can add to more than the total.

`projects` has one entry per requested project or, when none was requested, per
project any session would be selected for. `sessions` counts the project's sessions at any time and
`sessions_in_range` those in the range. Zero for `sessions` means loom knows no
session of that name, which is how a misspelled project reads; zero for
`sessions_in_range` alone means nothing happened then.

On a machine that reads tk through a server, tk's rules end in the directory's
name and there is no local store to check it against. There a `project` can be a
name tk has no tickets for, and a removed checkout reads as its directory's name
instead of null.

**Range** is `[since, until)`, each bound a `YYYY-MM-DD` date (local midnight) or
an RFC 3339 time, and either may be left out. A session belongs to it when its
interval overlaps it: it ended at or after `since` and started before `until`. A
session that started the day before and ran into the range is in it. This is a
timeline's rule and not `cost-report`'s, which selects a run by when it was
invoked, so the two over one range do not hold the same sessions. A session with
one time known is placed at that time.

**Dispatched sessions are listed too**: Claude subagents, Codex and Cursor
children, each with its `parent`. A parent's `turns`, `tool_calls` and `tokens`
are its own and do not include its children's, so summing over every row counts
each once. Summing `duration_ms` does not give elapsed time: a child runs inside
its parent. To count the sessions someone started, take the rows with
`parent: null`. A session dispatched across runtimes through a process, as a
routed lens is, records no parent; its run names it.

## A session

| Field | Meaning |
| --- | --- |
| `agent`, `session_id` | Identity, together. The pair `run-report` prints as a `transcript`, stable across rebuilds. |
| `parent` | `{agent, session_id}` of the session that dispatched it; null when none is recorded. |
| `project`, `cwd` | The project its checkout resolves to, null for none, and the checkout. |
| `start`, `end` | First and last times the transcript carries. |
| `duration_ms` | `end` minus `start`; null when either is. |
| `title` | The title the runtime recorded. Most Claude and Codex sessions have none. |
| `model` | The session's model. A session that switched has the others on its turn events. |
| `turns`, `tool_calls`, `errors`, `compacted` | Counts from the transcript. Errors include stop-hook signals. |
| `tokens` | `{input, output, cache_read}`; null when the runtime recorded no usage. Codex counts cache reads inside `input` and Claude does not. |
| `runs` | [Runs](#runs-and-tickets) it is recorded under. |
| `tickets` | [Tickets](#runs-and-tickets) it is tied to. |
| `commits` | [Commits](#delivery) it landed. |
| `transcript_delivery` | [Where its transcript stands](#delivery). |

There is no status field. Loom records no end of session: `end` is the last
record seen, and a session still going has one too. What loom knows of how work
ended is the `outcome` of the run it is recorded under.

## Runs and tickets

`runs` has one entry per execution whose transcript is this session: `run_id`,
`ticket` as the run states it, `origin` (`record` or `transcript`),
`execution_id`, `kind`, `stage`, `stage_occurrence`, `lens`, `round`, `attempt`,
`started_at`, `ended_at`, `outcome`, `transcript_basis` and `unresolved`. The
values are `run-report`'s; what a record did not carry is null. `execution_id`
and `kind` are null for a run that names the session itself and has no execution
that does. `ticket` is null for a run no `run` record declares: only its
executions name it, and they carry no ticket. `run-report` answers for it too,
and an uninstrumented `/work` invocation in the same session is then listed
beside it as a run of its own.

- **A retry is two attempts**: two executions with the same `stage` and
  `stage_occurrence` and the next `attempt`, normally two sessions with one entry
  each.
- **`[]` means loom has no association.** It is never filled in from the project
  or from a run overlapping the session in time.
- **`transcript_basis`** says how the execution came by the session: `declared`
  by a record, `transcript` from the transcripts themselves, or `invocation`,
  loom's match of a record that named no session to the one `/work` invocation of
  its ticket and runtime that spans its start.
- **`unresolved: true`** is an execution the run lists and could not place. With
  `origin: record` and a declared basis the run is certain and its place in the
  tree is not. With a `transcript` basis the run itself is in doubt: the parent
  session holds several, and the execution is listed under each. Do not show it
  as belonging to any one of them.

`tickets` is every qualified `project/id` the session is tied to, each with its
`basis`: `run`, `commit` for a `[project/id]` marker on a commit it landed, or
both. A marker or a run naming a bare id is not a reference, since nothing says
which project's it is, and neither is the ticket of a run in doubt as above.

## Delivery

**Of the transcript.** `transcript_delivery` is what the TUI's session list
shows, read from this host's files when the command runs:

- `received`: the copy the summary was folded from, with `bytes` and
  `modified_at`.
- `staged`: the shipper's copy on this host, with `bytes`, `shipped_bytes` and
  `pending_bytes`.
- `summary_current`: whether the summary covers the bytes received. False until
  the next sweep after more arrive, and null when there is no copy to compare.
- `summarized_at`: when it was folded.

Each copy has a `state`: `present`, `absent`, `unreadable` with an `error`, or
`unknown` when the summary names no file under this host's received tree. The
figures are null unless they were read. `staged` is `absent` for a session
captured on another machine. Its pending bytes are on that machine and not
visible here, which is not the same as none.

**Of the work.** `commits` is what the session landed: `hash`, `subject`,
`branch`, `committed_at` and the qualified `ticket` its marker names, or null. `committed_at` is when the command that made it started, and null when the
transcript does not say. The summarizer stores the start of the session there in
that case, so a commit stored at exactly that instant is read as untimed. A
Claude subagent's commit is listed on its parent, as everywhere in loom, so the
subagent's own list is empty. `branch` is null for a commit made quietly. A
commit is known from the command's output, so one made outside the session, or
whose output the transcript did not keep, is missing.

## Session report

`session` is the row above, unchanged. `tool_usage` has one entry per tool kind:
`calls`, `errors`, `timed_calls` and `total_ms`, null when no call was timed.
Both cover the whole session whatever the range.

`events` is what happened in it, in time order. `--since` and `--until` select
them as they do sessions: an event whose interval overlaps the range. Each has:

| Field | Meaning |
| --- | --- |
| `id` | `<type>:<n>`, or `commit:<hash>`; unique in the session and the same on every read. A new loom that parses the runtime's records differently can renumber on a rebuild. |
| `type` | `turn`, `tool_call`, `subagent`, `error`, `commit` or `compaction`. |
| `at` | When it began, or happened; a commit's is its `committed_at`. Null when the transcript does not say. |
| `duration_ms` | Null when not measured. |
| `turn_idx` | The turn it belongs to; null for a commit or a compaction. |

and an object under its type's name, which a compaction does not have:

| Type | Object |
| --- | --- |
| `turn` | `model`, `effort`, `stop_reason`, `completion_status`, `tokens` |
| `tool_call` | `call_id`, `kind`, `name`, `key_arg`, `exit_code`, `is_error`, `child` |
| `subagent` | `call_id` of the dispatching call, `agent_type`, `child` |
| `error` | `source`, such as `tool_error`, `api_error` or `stop_hook` |
| `commit` | as in `commits` |

`child` is the `{agent, session_id}` a dispatch ran as; pass it to
`session-report`. Null means its transcript was not received or not identified.

One occurrence can be several events. A failed call is a `tool_call` with
`is_error` and usually an `error`, a commit follows the `tool_call` that made it,
and a dispatch is both a `tool_call` and a `subagent`. Count one type at a time.

Neither command prints message text, an error's message or a tool's result.
Titles, commit subjects and `key_arg` (a command, a path, a query, cut by the
parser) are printed as the transcript states them, unredacted:
`docs/transcript-trust-and-redaction.md`.

## Unknown is not zero

Null is unknown everywhere in these documents, and 0 a value the store holds.
`tokens: null` is a runtime that records no usage, as Cursor. One stored zero is
weaker than it looks: a Claude or Codex call whose result never arrived has
`duration_ms: 0`.

**Cost is not here.** A session's cost is not one figure: a session holds
several runs, runs are priced at the rates in force when they started, and
`run-report` and `cost-report` own that arithmetic. Join to them, and keep their
own distinction: `cost_usd` null with the cause in `pricing_warnings` is an
unknown cost, `0` a priced zero. A session with no run has no cost figure in
loom, which is also unknown and not zero.

## Partial coverage

`coverage` says what the answer leaves out:

- `last_sweep_at`: when the summarizer last completed a pass over the received
  transcripts; null if it never did, or if `last_sweep_error` says it could not
  be read. **A transcript received since then, or one the summarizer failed to
  parse, has no row and is counted nowhere in the document.** The summarizer
  normally passes every few seconds, so an old time means it is not running.
  Whether transcripts are reaching this host at all is `loom status --json`'s
  `sync`.
- `untimed` (`sessions`): sessions of the selected projects with no time at all.
  A bounded range leaves them out, and an unbounded one lists them last.
- `unattributed` (`sessions`): sessions in the range with `project: null`,
  whatever was selected. Some may be a selected project's with nothing left to
  say so. Those listed through a ticket are counted here too.
- `checkouts_failed`: checkouts whose project tk refused to resolve, of every
  session in the store for `sessions` and of the one session for
  `session-report`, with the first failure in `checkout_error`. Their sessions
  have `project: null`, so while it is above zero a project with no sessions may
  be the one that failed.
- `untimed_events` (`session-report`): as `untimed`, for the session's events.

How complete one run's evidence is, is `run-report`'s `telemetry`.

## Pages and limits

`--limit` is 200 by default and at most 1000. Sessions come oldest first by
`start`, events by `at`, unknown times last, ties broken the same way every time.
`total` (`total_events`) counts the whole selection. Pass `next_cursor` back as
`--cursor` with the same other flags, until it is null. A cursor marks a place
in the order and not an offset, so sessions that arrive while paging neither
repeat nor hide others. It is opaque, and refused by a list other than its own.

There is no limit on the range. Every call reads every run and resolves every
distinct checkout, whatever the range or page, so expect seconds and not
milliseconds on a store of ten thousand sessions; a consumer that polls should
cache.

## Correlating with the existing reports

- **`run-report`**: pass a `runs[].run_id` to `loom run-report --run`. An
  execution there names its session as `transcript`, which is `agent` and
  `session_id` here, and carries the same `execution_id`.
- **`cost-report`**: a row is one `/work` invocation, and has `agent`,
  `session_id` and `invoked_at` but no run id. `invoked_at` is cut to whole
  seconds. For a run with `origin: transcript`, the row is the one whose
  `invoked_at` is the run's `started_at` cut to the second. A run with
  `origin: record` starts some time into its invocation, so its row is the
  session's latest with `invoked_at` at or before `started_at`. Several recorded
  runs can share one row, which then covers them all; use `run-report` for one
  run's cost.
- **`transcript:<agent>:<session>:<turn>`** is the run id of an invocation no
  record claims. `<turn>` is the invoking turn: event `turn:<turn>` in that
  session's report.
- **`loom status --json`** describes components and sync on this host, not
  sessions. It shares no identity with these documents.

## Example

```sh
loom sessions --project weft --since 2026-12-20T09:00:00Z --until 2026-12-20T10:00:00Z
```

A retried Weft stage, its second session cut to the fields that differ:

```json
{
  "state": "ok",
  "reason": null,
  "since": "2026-12-20T09:00:00Z",
  "until": "2026-12-20T10:00:00Z",
  "projects": [{"project": "weft", "sessions": 1632, "sessions_in_range": 2}],
  "sessions": [
    {
      "agent": "claude-code",
      "session_id": "2b7d4c1e-8f3a-4e5b-9d6c-1a2b3c4d5e6f",
      "parent": null,
      "project": null,
      "cwd": "/Users/me/.shuttle/weft/worktrees/weft-47327fe5/weft-add-zoo-ce48",
      "start": "2026-12-20T09:10:00Z",
      "end": "2026-12-20T09:14:10Z",
      "duration_ms": 250000,
      "title": null,
      "model": "claude-opus-5",
      "turns": 1,
      "tool_calls": 31,
      "errors": 2,
      "compacted": false,
      "tokens": {"input": 4002, "output": 5484, "cache_read": 830644},
      "runs": [
        {
          "run_id": "0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31",
          "ticket": "weft/add-zoo-ce48",
          "origin": "record",
          "execution_id": "stage-work-1-1",
          "kind": "stage",
          "stage": "work",
          "stage_occurrence": 1,
          "lens": null,
          "round": null,
          "attempt": 1,
          "started_at": "2026-12-20T09:10:00Z",
          "ended_at": "2026-12-20T09:14:10Z",
          "outcome": "failed",
          "transcript_basis": "declared",
          "unresolved": false
        }
      ],
      "tickets": [{"id": "weft/add-zoo-ce48", "basis": ["run"]}],
      "commits": [],
      "transcript_delivery": {
        "received": {"state": "present", "bytes": 144299, "modified_at": "2026-12-20T09:14:12Z", "error": null},
        "staged": {"state": "present", "bytes": 144299, "shipped_bytes": 144299, "pending_bytes": 0, "error": null},
        "summary_current": true,
        "summarized_at": "2026-12-20T09:14:15Z"
      }
    },
    {"session_id": "3c8e5d2f-9a4b-4f6c-8e7d-2b3c4d5e6f7a", "runs": [{"execution_id": "stage-work-1-2", "attempt": 2, "outcome": "completed"}]}
  ],
  "total": 2,
  "next_cursor": null,
  "coverage": {"last_sweep_at": "2026-12-20T11:02:41Z", "last_sweep_error": null, "checkouts_failed": 0, "checkout_error": null, "untimed": 0, "unattributed": 9}
}
```
