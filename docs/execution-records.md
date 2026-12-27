# Execution records

One `/work` run is more than one transcript. The orchestrating session
dispatches Claude subagents, those dispatch Codex children, the security lens
is routed through `codex-lens.sh` into a throwaway directory, and a Weft run
drives the whole thing through work and review stages, retrying a stage that
fails. Each of those is its own session file, shipped and summarized on its
own, and nothing in the transcripts says which run it belongs to: two runs in
one session, or two runs of the same ticket at the same time, look alike from
the outside. A summary built by project or by time attributes the wrong work
to the wrong invocation, or drops it.

The producer knows. This is the contract by which it says so, out of band,
the way `docs/attribution-stamps.md` records a throwaway cwd's checkout.

## The contract

Version 1. A producer appends one JSON object per line to
`$LOOM_HOME/executions.jsonl` (`~/.loom/executions.jsonl` by default), at or
before the event it describes. Every record carries `"v": 1` and a `"kind"`.
Two kinds exist.

### `run`

One `/work` invocation, or one Weft run. Emitted when the run starts, and
again when it ends.

| Field | Meaning |
| --- | --- |
| `run_id` | Producer-generated, unique per invocation — a UUID. Two invocations in one session get two ids. Required. |
| `ticket` | Qualified ticket id, `project/slug`. |
| `runtime` | `claude-code`, `codex-cli`, `cursor-cli`, `antigravity-cli` or `weft`. |
| `agent`, `session_id` | The originating transcript, identified the way loom ships it: the agent name and the session id in the file name. Optional for `weft`, which has no transcript of its own. |
| `producer` | Who wrote the record and at what version, e.g. `warp/work@1.4.0`. |
| `started_at`, `ended_at` | RFC 3339. `ended_at` is absent while the run is in progress. |
| `outcome` | `completed`, `failed` or `stopped`. Absent while the run is in progress. |
| `reporting_cutoff` | RFC 3339, optional. The moment after which nothing more is attributed to the run. |
| `root_transcript` | Optional; the one value is `none`. The run's root execution has no transcript by construction, as opposed to having lost one — see below. |
| `recorded_at` | RFC 3339. When the producer wrote the record. |

`root_transcript: "none"` is for a producer whose root is not an agent
session: Weft's root is a synthetic execution standing for the run itself,
driven by a harness process with no transcript. Only the producer that owns
the run's root may set it, and only when no transcript for that root exists
or ever will; weft writes it on its start and end `run` records. A `/work`
render never sets it — its root is the orchestrating session, and a missing
one is lost evidence. Any other value is rejected with `invalid_value`.

### `execution`

One unit of execution attributable to a run. Emitted when the execution
starts, and again when it ends.

| Field | Meaning |
| --- | --- |
| `execution_id` | Unique across all runs. Required. |
| `run_id` | The run this execution belongs to. Required. |
| `parent_execution_id` | The execution that created this one. Absent on the run's root execution and nowhere else. |
| `execution_kind` | `root` (the run's own session), `subagent` (a dispatched agent), `lens` (a review lens), `stage` (a Weft stage attempt), `command` (a process with no transcript, such as a test gate) or `human` (one human interaction with the run — see below). |
| `agent`, `session_id` | The transcript this execution *is*, when it has one. A `command` has none; a `human` must not carry one. |
| `dispatch_id` | The parent's tool call that created this execution — Claude's `tool_use_id`, Codex's `call_id`, Cursor's `toolCallId`. Optional. |
| `stage`, `stage_occurrence` | For a `stage`: which stage (`work`, `review`) and which pass through it, counting from 1. |
| `lens`, `round` | For a `lens`: which lens and which review round, counting from 1. |
| `attempt` | Which try this is at the same stage occurrence or lens round, counting from 1. A retry is a new execution with the next attempt. |
| `started_at`, `ended_at`, `outcome`, `producer`, `recorded_at` | As for `run`. |

### `human` executions

A human interaction that reaches the run outside any transcript — a hosted
answer to a parked question travels client → host → answer file → a fresh
agent's prompt, and no session records it as a person's turn — is declared by
the producer that observed it, as one `execution` record per interaction:

| Field | Value |
| --- | --- |
| `execution_id`, `run_id` | As for any execution. Required. |
| `parent_execution_id` | The run's root execution id. Required. |
| `execution_kind` | `human`. |
| `started_at`, `ended_at` | RFC 3339: when the interaction was asked for and when the person answered. |
| `outcome` | `completed`. Without it the execution reads as still pending, as any execution does. |
| `producer`, `recorded_at` | As for `run`. |
| `agent`, `session_id` | Forbidden. A `human` execution has no transcript. |

The record can be written once, after the answer, carrying every field.
`loom run-report` counts each `human` execution as one `human_interactions`
in the parent and total scopes, beside the root transcript's own human turns,
and the descendant scope stays at zero. It adds no turns, tokens or cost, and
its missing transcript is no telemetry gap. Like a `command`, it counts as an
execution and its span adds to execution time.

A `human` record carrying `agent` or `session_id`, or merging into a row that
holds a transcript, or leaving the row with no `parent_execution_id`, is
rejected with `invalid_value` naming the field (`agent`, `session_id`,
`execution_kind` or `parent_execution_id`) and nothing is stored. One whose
parent is in the run but is not its root is stored and listed unresolved with
an `invalid_parent` diagnostic; one whose parent is not yet declared is
unresolved as any execution is. Neither is counted, and the run-report names
it as a gap.

## Ids and merging

Every id is a single string. The importer trusts nothing about its shape
beyond non-empty: a UUID, a tool call id, a producer's own scheme all work,
and only equality matters. The `run_id` has to reach every producer that
contributes to the run — a lens router and a Weft stage both write it — and
how it travels between them is theirs to arrange; loom joins on the ids
alone.

A record may be emitted more than once for the same id: once at start, once
at the end. The importer merges by id. A later record's non-empty field
replaces the row's value for that field; an absent or empty field leaves it
alone. So the terminal `run` record need carry only `run_id`, `ended_at`,
`outcome` and whatever else changed, and a late child that names a run
already imported attaches to it. Replaying the whole file is idempotent:
importing it twice, or after a restart, creates no second row and no second
edge.

An `execution_id` belongs to the run that first declared it. A later record
naming it under another `run_id` is rejected with an `identity_conflict`
diagnostic and the original execution is preserved, fields and run alike;
nothing from the rejected record is merged.

Nothing in a record may be a transcript body or a credential. A record is
metadata about an execution, not its content.

## What loom does with it

The shipper lists the file as one session under the agent `loom-executions`,
with the host name as its project and `executions` as its session id, and
ships it through the same capture → staging → receiver path as a transcript.
It lands at `received/loom-executions/<host>/executions.jsonl`. The file is
read by byte offset like any source, so it is append-only: truncating it, as
`attribution.jsonl` permits, desynchronizes the cursor.

`loom summarize` folds every shipped registry into `runs` and `executions`
in `summaries.db` (schema 8), skipping a file whose size and mtime are
unchanged, and `internal/runs` reads the tree back: `Load(run_id)` for one
run, `List(since, until)` for a range. A run known only from transcripts —
history nobody instrumented — is still recognized from its `/work`
invocation and reported with the origin `transcript`, its children drawn
only from evidence the transcripts carry (the parent's subagent rows, a
Codex session naming its parent thread). A Codex session whose parent thread
holds more than one recognized run is listed unresolved under each of them
with an `ambiguous_parent` diagnostic rather than placed by time. A session
with a `run` record is not re-recognized: the record wins.

A `run` record that names no `agent`/`session_id` — the Codex render cannot
reach its own session id from a shell — is joined by loom to the session
whose recognized `/work` invocation names the run's ticket, in the run's
runtime, and spans the run's start; the root takes the same transcript when
its record named none. An invocation typed with the bare `id` names the
ticket a run states as `project/id`. The join is reported as `transcript_basis:
invocation`, beside `declared` for a record that named its transcript and
`transcript` for a run recognized from one, and a session so joined is
claimed like a declared one. More than one candidate invocation is an
`ambiguous_join` diagnostic and no join. With no join, the run-report names
the root's missing transcript as a telemetry gap rather than reporting
`complete`.

A `run` record declaring `root_transcript: "none"` is not joined: loom
reports `transcript_basis: none`, meters the root as zero parent usage rather
than as unknown, and totals parent plus descendants, so the total's tokens
and cost are the descendants'. The declaration removes only the root's gap;
a pending execution, an unfolded session or any other missing evidence still
leaves the run `partial`. A transcript the run or root record names outranks
the declaration and is metered as `declared`. Without the field, a root with
no transcript is a gap as above.

`loom run-report --run <id>` is the read surface over that tree: one JSON
document with the run's tree, unresolved executions and diagnostics as
`internal/runs` reads them, and parent-only, descendant and total metrics
metered from each execution's transcript — every transcript counted once,
outcome taken from the record alone, and whatever the evidence does not cover
(a session not folded, an execution still pending, a dispatch with no usage or no measured duration)
named as a telemetry gap rather than reported as zero. It takes a declared
`run_id` or a synthesized `transcript:<agent>:<session>:<turn>` id.

For a declared run, the root's parent-only span starts at the turn in progress
at the run's `started_at` — the invocation turn or a later one, such as the
reply that resumes a stopped run — else at the first turn whose `started_at` is
at or after it. A turn with no recorded end is in progress until the next one
begins. A `reporting_cutoff` stops the span at the last turn whose `started_at`
is at or before the cutoff.

Declared runs sharing one invocation are ordered by `started_at`, then
`run_id`, and no parent turn counts in two of them. A run's span also stops
before the first turn starting at or after the next run's `started_at`, which
bounds a run with no cutoff, and a turn in progress at a run's start is left
out when an earlier run counts it. A run left with no turn of its own reports
its parent usage as unavailable, with a telemetry gap. So does a run whose
record carries no `started_at`, which cannot be placed among the others.

Historical transcript-recognized runs keep their invocation-to-session-end
bound. The report states the selected start in `telemetry.root_span` and the
complete bound in `time.root_span`, beside `time.wall_basis`; descendant
transcripts keep their own process-bounded spans.

A declared Claude run's native Agent dispatches write no records; each
subagents row its root's `/work` invocation dispatched is attached under the
root as a `subagent` execution `<run_id>:subagent:<seq>`, carrying the
dispatching tool_use id as `dispatch_id`, unless a record already declares
the same `dispatch_id` or transcript. `loom summarize` folds each subagent
transcript as a session of its own — `claude-code`/`agent-<agentId>`, the
file's stem, naming its parent session and dispatch — and the execution's
`transcript` names it, so it is metered turn by turn from that session. The
row's own usage columns measure the same tokens and are read only for a
dispatch whose transcript never shipped. A dispatch whose transcript starts
after the run's `reporting_cutoff` — the `/work` summarizer — is listed with
its own metrics, `counted: false` and `excluded:
started_after_reporting_cutoff`, and added to no scope; that is not a gap.

A dispatch attached from the root's transcript — a subagents row, a Codex or
Cursor child session — belongs to one of the declared runs sharing the
invocation, and counts in no other:

- A run whose own records declare the dispatch, by `dispatch_id` or
  transcript, has it.
- Otherwise it goes by the dispatch's start, or its dispatching turn's start
  when it has none: to the last run whose `started_at` is at or before that
  time, or to the first run when none is. The dispatching turn alone does not
  decide, since a stopped run and the run resuming it can share one.
- A dispatch made before the next run's `started_at`, but in the turn in
  progress then, belongs to that next run when the turn counts there.
- A nested dispatch no run declares follows the one it hangs under.

The other runs list it with its own metrics, `counted: false` and `excluded:
attributed_to_sharing_run`, and no gap. The run it belongs to still applies its
own `reporting_cutoff` to a subagents row, so a stopped run's summarizer counts
in neither. A dispatch whose time is unknown, or whose sharing runs all lack a
`started_at`, counts in none of them, and each names it as a telemetry gap.

**Rejected records.** A record with an unknown `v`, an unknown `kind`, a
missing required id, a value outside an enum, a timestamp that is not RFC
3339, or a `human` execution breaking its shape is skipped and a diagnostic
written to `execution_diagnostics` with the codes `unsupported_version`,
`unsupported_kind`, `missing_id`, `invalid_value` or, for a line that is not
JSON, `malformed_json`. An `execution` record reusing an `execution_id` under
a different `run_id` is skipped with `identity_conflict`, whose detail names
the run that holds it. A diagnostic carries the source path, the 1-based line
number, the ids and kinds the record named and the field at fault — never a
field's value and never the record.

**Unresolved associations.** An execution naming a `run_id` no `run` record
declared, or a `parent_execution_id` no `execution` in the same run declared,
is stored and queryable — it appears under the run's `unresolved` list rather
than in the tree — and a diagnostic names it: `unresolved_run` or
`unresolved_parent`. A parent belongs to the child's run: an execution
declared under another `run_id` does not resolve it. The record that resolves
it can arrive later, from any file; the diagnostics are recomputed on every
import and clear once it does. A parentless execution the run cannot take as
its root — a second `root`, or a parentless execution of another kind — is
likewise listed unresolved, with an `unresolved_root` diagnostic the reader
adds when it builds the tree, and so is a `human` execution whose parent is
another execution of the run than its root, with `invalid_parent`. An
execution naming itself as parent is skipped with `invalid_value`; executions
whose `parent_execution_id` chain returns to them are each listed unresolved
as their own top, with a `cyclic_parent` diagnostic, so the tree never holds
a back-reference.

## Example

One Claude `/work` run under Weft: the orchestrating session, a subagent it
dispatched, a Codex child that subagent spawned, the routed security lens,
Weft's stage attempts — the work stage failing once before it completes, the
review stage stopped — a command gate with no transcript, and a human
answering a question the run parked, which Weft declares. The `run`
record appears twice, at the start and at the end. This block is
`internal/runs/testdata/executions.jsonl` verbatim; the tests import it from
here, so it cannot drift from what the importer accepts.

```json
{"v":1,"kind":"run","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","ticket":"loom/persist-execution-identities-2149","runtime":"claude-code","agent":"claude-code","session_id":"195f819e-1e11-4e08-8c16-a340f512f892","producer":"warp/work@1.4.0","started_at":"2026-09-10T17:02:11Z","recorded_at":"2026-09-10T17:02:11Z"}
{"v":1,"kind":"execution","execution_id":"root-195f819e","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","execution_kind":"root","agent":"claude-code","session_id":"195f819e-1e11-4e08-8c16-a340f512f892","producer":"warp/work@1.4.0","started_at":"2026-09-10T17:02:11Z","recorded_at":"2026-09-10T17:02:11Z"}
{"v":1,"kind":"execution","execution_id":"agent-a0e0c89b977fd6273","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","parent_execution_id":"root-195f819e","execution_kind":"subagent","agent":"claude-code","session_id":"agent-a0e0c89b977fd6273","dispatch_id":"toolu_015BC3bRz7V19vyVDAMXf5FX","producer":"warp/work@1.4.0","started_at":"2026-09-10T17:05:40Z","ended_at":"2026-09-10T17:09:02Z","outcome":"completed","recorded_at":"2026-09-10T17:09:02Z"}
{"v":1,"kind":"execution","execution_id":"codex-01a0029b","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","parent_execution_id":"agent-a0e0c89b977fd6273","execution_kind":"subagent","agent":"codex-cli","session_id":"01a0029b-b39f-7802-8b5f-56ffe644403b","dispatch_id":"call_7Hq2mK","producer":"warp/work@1.4.0","started_at":"2026-09-10T17:06:00Z","ended_at":"2026-09-10T17:08:30Z","outcome":"completed","recorded_at":"2026-09-10T17:08:30Z"}
{"v":1,"kind":"execution","execution_id":"lens-security-r1-a1","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","parent_execution_id":"root-195f819e","execution_kind":"lens","agent":"codex-cli","session_id":"01a0029c-4d61-7f0e-a2b3-9c7d5e1f2a44","dispatch_id":"toolu_01Wq9LensSecurityR1","lens":"security","round":1,"attempt":1,"producer":"warp/codex-lens.sh@1.4.0","started_at":"2026-09-10T17:12:00Z","ended_at":"2026-09-10T17:15:20Z","outcome":"completed","recorded_at":"2026-09-10T17:15:20Z"}
{"v":1,"kind":"execution","execution_id":"stage-work-1-1","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","parent_execution_id":"root-195f819e","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"2b7d4c1e-8f3a-4e5b-9d6c-1a2b3c4d5e6f","producer":"weft@0.3.0","started_at":"2026-09-10T17:20:00Z","ended_at":"2026-09-10T17:24:10Z","outcome":"failed","recorded_at":"2026-09-10T17:24:10Z"}
{"v":1,"kind":"execution","execution_id":"stage-work-1-2","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","parent_execution_id":"root-195f819e","execution_kind":"stage","stage":"work","stage_occurrence":1,"attempt":2,"agent":"claude-code","session_id":"3c8e5d2f-9a4b-4f6c-8e7d-2b3c4d5e6f7a","producer":"weft@0.3.0","started_at":"2026-09-10T17:25:00Z","ended_at":"2026-09-10T17:33:40Z","outcome":"completed","recorded_at":"2026-09-10T17:33:40Z"}
{"v":1,"kind":"execution","execution_id":"stage-review-1-1","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","parent_execution_id":"root-195f819e","execution_kind":"stage","stage":"review","stage_occurrence":1,"attempt":1,"agent":"claude-code","session_id":"4d9f6e3a-0b5c-4a7d-9f8e-3c4d5e6f7a8b","producer":"weft@0.3.0","started_at":"2026-09-10T17:34:00Z","ended_at":"2026-09-10T17:36:00Z","outcome":"stopped","recorded_at":"2026-09-10T17:36:00Z"}
{"v":1,"kind":"execution","execution_id":"cmd-go-test-1","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","parent_execution_id":"stage-work-1-2","execution_kind":"command","producer":"weft@0.3.0","started_at":"2026-09-10T17:33:41Z","ended_at":"2026-09-10T17:33:58Z","outcome":"completed","recorded_at":"2026-09-10T17:33:58Z"}
{"v":1,"kind":"execution","execution_id":"human-1","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","parent_execution_id":"root-195f819e","execution_kind":"human","producer":"weft@0.3.0","started_at":"2026-09-10T17:36:10Z","ended_at":"2026-09-10T17:38:45Z","outcome":"completed","recorded_at":"2026-09-10T17:38:45Z"}
{"v":1,"kind":"run","run_id":"0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31","ended_at":"2026-09-10T17:40:00Z","outcome":"completed","reporting_cutoff":"2026-09-10T17:40:00Z","producer":"warp/work@1.4.0","recorded_at":"2026-09-10T17:40:00Z"}
```

## Writing a record

Any producer can. The write is best effort and must not be able to fail the
run it is describing:

```sh
LOOM_DIR="${LOOM_HOME:-$HOME/.loom}"
if mkdir -p "$LOOM_DIR" 2>/dev/null; then
  printf '{"v":1,"kind":"run","run_id":"%s","ticket":"%s","runtime":"claude-code","agent":"claude-code","session_id":"%s","producer":"warp/work@%s","started_at":"%s","recorded_at":"%s"}\n' \
    "$RUN_ID" "$TICKET" "$SESSION_ID" "$WORK_VERSION" "$NOW" "$NOW" \
    >> "$LOOM_DIR/executions.jsonl" 2>/dev/null || true
fi
```

Values with a `"` or a backslash in them would need escaping; ids and ticket
names carry neither, and a record loom cannot parse is skipped with a
diagnostic rather than fatal.

### Registry destination and hostname changes

The shipper keeps the registry's first project in
`transport/executions-project`. A hostname change does not move that stream:
source and ship cursors continue to describe the same staging and receiver file.
An upgrade adopts a single existing staging destination. Multiple destinations
or a staging/source-offset mismatch stop registry capture and shipping with a
reconciliation error. Other transcript streams continue independently.

`loom shipper health` reads current staging, flags duplicate cursor keys and
out-of-range offsets as pending, and reports captured execution bytes beyond the
acknowledged ship offset.

For an existing split, preserve access to the current receiver files and run:

```
loom shipper reconcile-executions <original-project> <received-root>
loom shipper once
```

Run with the fixed shipper deployed; stop an older daemon before repairing.
`received-root` is the receiver's local storage directory (or a current complete
snapshot containing every affected project), not a single transcript. The command
holds the shipper lock, requires receiver bytes and its `.offset` to match the
acknowledged source prefix, verifies every staged fragment against the captured
source, and refuses an alternate destination that already received records.
It saves source, receiver, offsets, and staging bytes under
`transport/executions-reconcile-*` before restoring the canonical staging file
and removing the preserved fragments from active staging. Source, receiver and
both cursors stay unchanged; normal shipping delivers the missing suffix.

A partial repair fails closed while staging remains split; rerunning the same
command completes it. Keep its printed backup directory until the receiver and
run report have been checked. A mismatched receiver, changed source, or already
populated alternate destination requires investigation, not a cursor reset.
