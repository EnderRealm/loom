# Antigravity CLI (agy) session records

loom captures, ships and summarizes Antigravity CLI sessions under the agent
and runtime name `antigravity-cli`, the key warp's `~/.warp/harnesses.json`
gives the harness. The format consumed is the one warp's
`docs/harness-antigravity.md` records for **agy 1.5.25** ("Session
transcripts"); the parser's fixture is that doc's retained run, copied into
`internal/parse/agyparse/testdata/`.

## Capture

`transport/internal/source/antigravity.go` lists sessions from the directory
`harnesses["antigravity-cli"].sessions.dir` names in `~/.warp/harnesses.json`
(a leading `~/` is the shipper's home), when that entry's `format` is
`antigravity-brain-jsonl`. It has no default path. With no harnesses file, no
entry, no sessions dir, another format or a relative dir, it lists nothing and
logs one line, again only when the reason changes:

```
skip stage=list agent=antigravity-cli reason="/Users/steve/.warp/harnesses.json does not exist"
```

A missing sessions dir is agy never having run, and is silent like the other
agents.

Each conversation is `<dir>/<conversation_id>/.system_generated/logs/transcript_full.jsonl`.
The conversation id, the directory name, is the session id. The file is
append-only JSONL, so it ships by byte offset like a Claude or Codex
transcript. Not read: `transcript.jsonl` (the same steps with every tool
argument re-encoded as a JSON string), `chunks/` (copies of both files), and
the protobuf store in `conversations/<id>.db`.

**Working directory.** The transcript carries none. agy keeps a SQLite index
beside the sessions dir, `<dir>/../conversation_summaries.db`, whose
`conversation_summaries` table has one row per conversation with
`workspace_uris`, a JSON array of `file://` URIs. The first URI's path is the
session's cwd, and so its project. That table is not in warp's doc; it was read
on the Studio (agy 1.5.25), where every conversation in the sessions dir had a
row with one workspace URI. The index is opened read-only. A conversation with
no row, or an empty array, is not listed until one appears, since the project
it stages under is derived from the cwd. A missing index logs a skip; a
`workspace_uris` value that is not a JSON array of absolute `file://` paths is
a capture failure for that session.

## Summary mapping

`internal/parse/agyparse` folds the transcript, one JSON object per step:

| Step `type` | Becomes |
| --- | --- |
| `USER_INPUT` | A new turn. The user message is the text inside `<USER_REQUEST>`, without the `<ADDITIONAL_METADATA>` and `<USER_SETTINGS_CHANGE>` blocks agy appends; the whole content when the wrapper is absent. |
| `PLANNER_RESPONSE` | One model call in the current turn: `model`, `input_tokens`, `cache_read_tokens` and `output_tokens` add to the turn and the session; `content` appends to the assistant text; `thinking` sets reasoning present and its length; each of `tool_calls` is a tool call. |
| `GENERIC` | The result of the oldest tool call still waiting for one: `content` is its output, and `status: ERROR` or an `error` field marks it failed and adds a `tool_error` error carrying `error`. |

- **Model**: the session's is the first `PLANNER_RESPONSE` model, as agy
  resolved it (`gemini-4-neon-low`, never the `--model` base name). A turn
  whose calls name more than one model is marked mixed.
- **Tool calls** have no id in the transcript; loom names each
  `<step_index>.<position>`. Kinds: `run_command` bash; `read_file`,
  `view_file`, `list_dir` read; `write_file`, `write_to_file` write;
  `replace_file_content`, `multi_replace_file_content` edit; `grep_search`
  grep; `find_by_name` glob; `read_url_content` web fetch; `search_web` web
  search; `call_mcp_tool` mcp; anything else other. The key argument is
  `CommandLine` or `Path`, the only argument names observed, else the raw
  arguments cut to 200 characters; a `Path` on a read, write or edit is a
  touched file. Durations are unavailable: a step's `created_at` is not the
  call's start or end.
- **Timing**: session and turn bounds are the steps' `created_at`.
- **Unknown records**: a malformed line, an unrecognized step type, a
  `PLANNER_RESPONSE` missing a usage field (`usage_unavailable`), a model step
  before any user input, a `GENERIC` step with no call waiting, and a call
  whose result never arrived.

## Usage

The transcript reports input, cache-read and output tokens per model call, and
loom records exactly those. Thinking tokens and totals are not in the JSONL
(agy reports them only in the print stream and the protobuf store), and there
is no cache-write counter: in a session with known usage those stay zero, which
here means unreported.

A `PLANNER_RESPONSE` missing any of the three fields makes the whole session's
usage unavailable, since a sum that leaves a call out is not a measured total:
`usage_known` is 0 and every token column on the session and its turns is
NULL, cache-write included. An explicit zero is a measured zero and is stored
as 0.

The run report treats `antigravity-cli` under `unknown` cache semantics: the
transcript does not say whether `input_tokens` includes the cache read, so a
turn with cache reads is not priced, and `internal/pricing/rates.json` carries
no Gemini rates in any case. Cost is null with a pricing warning naming why.

## Executions

An execution record whose `runtime` is `antigravity-cli` is accepted, and one
naming `agent: antigravity-cli` with the conversation id as `session_id` joins
the folded session ([Execution records](execution-records.md)).

## Knowledge extraction

`extractors/transcript.py` recognizes an agy transcript by its step records
and recasts the steps as the user, assistant, `tool_use` and `tool_result`
records `preprocess()` reads, with `source_runtime` `antigravity-cli`; a
`run_command` becomes a `Bash` call so commit lines in its output cite
tickets. All agy text reaches a model through `preprocess()` and its
redaction, as Claude and Cursor text does ([Transcript trust and
redaction](transcript-trust-and-redaction.md)).
