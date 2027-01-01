# Loom

Loom captures agent session transcripts, ships them to a central receiver, folds them into a normalized summary database, keeps a store of durable knowledge, and answers queries over both through an interactive TUI and JSON commands. It does not extract knowledge from sessions. See `docs/overview.md` for the project philosophy.

## Status

| Subsystem    | State      | What it does                                                       |
| ------------ | ---------- | ------------------------------------------------------------------ |
| `transport`  | v1, usable | Ships agent session JSONL files to a central receiver              |
| `summarizer` | v1, usable | Folds received sessions into `~/.loom/summaries.db` (sqlite)       |
| `knowledge`  | v1, usable | Reads and writes the durable knowledge store                       |
| `tui`        | v1, usable | Interactive dashboard for projects, sessions, and knowledge        |
| `loom` CLI   | v1, usable | Unified entry point (`tui`, `summarize`, `install`, `status`, ...) |

**Agents supported:** Claude Code (sessions at `~/.claude/projects/<sanitized-cwd>/<uuid>.jsonl`) and Codex CLI (rollouts at `~/.codex/sessions/**/rollout-<ts>-<uuid>.jsonl`). Cursor CLI SQLite sessions at `~/.cursor/chats/<workspace-hash>/<uuid>/store.db` and their children are captured and summarized too. See [Cursor summary mappings and coverage](docs/cursor-session-records.md). Antigravity CLI (agy) transcripts at `<sessions dir>/<conversation-id>/.system_generated/logs/transcript_full.jsonl` are captured when warp's `~/.warp/harnesses.json` names that sessions dir. See [Antigravity CLI session records](docs/antigravity-session-records.md).

The durable knowledge store at `~/.loom/knowledge/` is its own git repo; see its `SCHEMA.md`. `LOOM_KNOWLEDGE_ROOT` in the environment names a different one. The TUI browses it and is where a candidate is promoted, filed as a ticket or rejected ([`docs/candidate-review.md`](./docs/candidate-review.md)); `loom knowledge list`, `show`, `duplicates` and `review` offer the same to another program as JSON ([`docs/knowledge-review.md`](./docs/knowledge-review.md)); and `loom relevant` ranks its validated artifacts against a ticket. Every write goes through one Go entry point that commits what it wrote and pushes the commit; see [`docs/knowledge-store-writes.md`](./docs/knowledge-store-writes.md). A project has a scope directory in the store; how a session resolves to one, and how to onboard a project that has none, is in [`docs/knowledge-scopes.md`](./docs/knowledge-scopes.md). Where transcript text flows and what a consumer may trust it for are in [`docs/transcript-trust-and-redaction.md`](./docs/transcript-trust-and-redaction.md).

## Prerequisites

- macOS (the shipper uses launchd; Linux support is not planned until there is a real reason)
- Go 1.22 or newer (1.26 tested)

## Repo layout

```
loom/
  go.mod                               # module "loom"
  install.sh                           # transitional forwarder over `loom install`
  cmd/loom/                            # the only binary; cobra-based subcommand surface
  internal/
    config/                            # loom-wide config (Home, config.json schema)
    launchd/                           # plist generation + bootout/bootstrap helpers
    knowledge/                         # knowledge store reads, ranking, review rules, and its one write path
    parse/                             # session-transcript parsers + sqlite store
    scope/                             # which knowledge scope a session belongs to
    sessionreport/                     # the sessions and session-report documents
    summarize/                         # received → summaries.db sweep
    tkclient/                          # ticket reads, from the central store or a tk server
    tktest/                            # test fixture: a cross-project tk store and a real tk server
    tui/                               # interactive dashboard
  transport/
    shipper/                           # client logic (capture, ship, daemon)
    receiver/                          # server logic (HTTP ingest)
    internal/                          # wire, cursor, source, staging, notify
  docs/                                # design and contract docs
```

Everything is driven by the unified `loom` binary.

### Install (any machine, no toolchain)

Download the latest release tarball for your OS/arch from [GitHub Releases](https://github.com/EnderRealm/loom/releases/latest) and extract `loom` to `~/.local/bin/loom`:

```sh
OS=$(uname -s | tr '[:upper:]' '[:lower:]')          # darwin | linux
ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')   # amd64 | arm64
VER=$(curl -fsSL https://api.github.com/repos/EnderRealm/loom/releases/latest | grep -m1 '"tag_name"' | cut -d'"' -f4 | sed 's/^v//')
mkdir -p ~/.local/bin
curl -fsSL "https://github.com/EnderRealm/loom/releases/download/v${VER}/loom_${VER}_${OS}_${ARCH}.tar.gz" | tar -xzf - -C ~/.local/bin loom
```

Then install the launchd agents you want and the updater that keeps the binary on the latest release:

```sh
loom install server     # or remote / receiver / summarizer / shipper
loom install updater     # downloads + installs each new release; see Auto-update
```

### Develop

Build the binary locally to run unreleased changes — this is independent of the installed/daemon binary:

```sh
git clone git@github.com:EnderRealm/loom.git
cd loom
go build -o ./loom ./cmd/loom    # or: make dev
./loom <command>
```

### Install launchd agents

```sh
loom install server             # receiver + summarizer; records role=server
loom install remote             # shipper (client side); records role=remote
loom install receiver           # receiver only
loom install summarizer         # summarizer only
loom install shipper            # shipper only (no role change)
loom install updater            # keep the binary on the latest release — see Auto-update
loom uninstall                  # remove all loom launchd agents
loom status                     # show state of all installed components
loom ui                         # open the dashboard (alias: loom tui)
loom ui --run <id>              # open on one run's detail; w lists recent runs
```

The `server` and `remote` profiles also record the machine's role under `$LOOM_HOME/role`. `loom dev` and `loom status` scope their health rollup to the daemons that role expects, so a `remote` machine running only the shipper no longer reports "degraded" for the receiver/summarizer it was never meant to run. Installing individual components (`receiver`, `summarizer`, `shipper`, `updater`) leaves the role untouched.

`install.sh` is preserved as a thin forwarder for muscle memory: each `--install-X` flag does `go build -o $LOOM_BIN_DIR/loom ./cmd/loom` then `loom install X`. Either entry point works; new docs prefer the `loom` binary directly.

State lives under `$LOOM_HOME` (default `~/.loom`); the binary lives at `~/.local/bin/loom`, the path the launchd plists pin and the updater installs new releases over.

```sh
LOOM_BIN_DIR=/usr/local/bin ./install.sh --install-shipper
LOOM_HOME=/srv/loom         loom install receiver
```

> If `~/.local/bin` isn't in your `$PATH`, add it to your shell rc file. launchd runs the binary by absolute path regardless, so this is purely for interactive use.

### Auto-update

The `loom updater` daemon polls EnderRealm/loom's latest GitHub Release on an interval. When a newer release than the running binary ships, it downloads the platform tarball, verifies its `checksums.txt` entry, installs the extracted binary over `~/.local/bin/loom`, and kickstarts every loom agent (itself last). No git checkout and no Go toolchain are needed on the host — the installed binary is always a published semver release.

```sh
loom install updater
tail -f ~/.loom/updater.log
```

Default: 5-minute poll. Override via plist environment:

| env var                          | default            | purpose       |
| -------------------------------- | ------------------ | ------------- |
| `LOOM_UPDATER_INTERVAL_MINUTES`  | `5`                | poll cadence  |

The reusable pattern (Go binary on launchd that updates itself) is documented in [`docs/auto-update-pattern.md`](./docs/auto-update-pattern.md); loom runs its artifact-fetch variant.

### Boot-time daemons (headless hosts)

`loom install` writes LaunchAgents, which launchd runs only inside a login session. A host that boots with nobody logged in (no auto-login, FileVault off) never starts them. System mode installs the shipper and updater as boot-time LaunchDaemons that run as a named unprivileged user instead:

```sh
sudo ~engine/.local/bin/loom install --system --user engine shipper
sudo ~engine/.local/bin/loom install --system --user engine updater
loom status                       # reports both from the system domain
sudo ~engine/.local/bin/loom uninstall --system   # removes both daemons and the sudoers grant
```

- **As root, for one user.** `--system` refuses unless run as root, requires `--user`, refuses root as that user, and accepts only `shipper` and `updater`. The plists land in `/Library/LaunchDaemons` (root:wheel 0644) with `UserName`, `HOME`, `LOOM_HOME` and `LOOM_LAUNCHD_DOMAIN=system` baked in, so config, state and logs are the user's (`~engine/.loom` unless `LOOM_HOME` is passed through sudo), never root's. Missing state and log paths are created owned by that user.
- **The binary must be the user's.** The updater runs as that user and replaces the binary in place, so install refuses a binary (or a directory holding it) the user does not own. Run the user's own copy under sudo, as above.
- **Restart via a narrow sudoers grant.** A LaunchDaemon can only be restarted by root, so install writes `/etc/sudoers.d/loom` (root:wheel 0440, checked with `visudo -cf` before it is moved into place) granting the user `NOPASSWD` for exactly four command lines — `/bin/launchctl bootout system/<label>` and `/bin/launchctl bootstrap system /Library/LaunchDaemons/<label>.plist` for `com.loom.shipper` and `com.loom.updater` — and nothing else. After installing a release the updater restarts each daemon with `sudo -n` and those exact argv, then checks it came back on the new binary. Root never fetches from the network: the download and install run as the user. A root updater, or a root restart helper, would have put network-fetched code or a privileged entry point in root's hands; the grant does neither.
- **Plists are not rewritten by the updater.** In system mode the updater restarts the daemons from their existing plists (it cannot write `/Library`). A release that changes a plist's shape takes effect when `loom install --system` is re-run.

### /work compliance report

`loom work-report` measures how the `/work` runs in `summaries.db` actually behaved: for each one it reports whether the review fan-out was dispatched, how many review rounds ran, how many lens verdicts reported contaminated context, how many acceptance criteria the contract lens left unverified, how long passed between the run's first and last ticket edit, and whether the run committed. It is the baseline a change to the skill gets measured against instead of argued about.

```sh
loom work-report --since 2026-08-01 > before.json
loom work-report --since 2026-08-01 --until 2026-09-01 | jq .totals
```

- **A run is one `/work` invocation**, not one session: a session that invoked `/work` three times holds three runs, each spanning from its invocation turn to the turn before the next one. Invocations are recognized from transcript content — the command tags at the start of a Claude prompt; on Codex the expanded `<skill>` block naming `work`, with the typed invocation and its ticket id trailing it, or the older typed `#work <ticket>` its earlier rollouts recorded — rather than from a marker a run has to write, so history nobody instrumented is covered. The anchoring is deliberate: a summarizer session quotes the whole skill body, tags included, and a lens session is handed that body mid-turn; a substring match would count every one of those as a run.
- **Runtimes are distinguished** because the fan-out's shape is. Claude dispatches lens subagents and leaves subagent tool rows behind — named `Task` by one client and `Agent` by another, so they are matched on the normalized tool kind; Codex and Cursor inline the passes and leave only a `codex-lens.sh --lens` call or the verdict blocks themselves. Reading Codex against Claude's shape would report every Codex run as non-compliant by construction. Cursor journals are ingested through the same invocation and lens-response model.
- **Weak evidence is discounted, but the report does not resist forgery.** A fenced block counts as a verdict only when it names one of the three lenses and, when it parsed whole, a `satisfied`/`findings` verdict — so a quoted verdict template or a junk block is neither a metric nor a dispatch. Inlined passes stand as dispatch evidence only across distinct lenses, contract and quality among them, which one verdict re-quoted by the merge cannot produce; and a lens router call counts only when the command matches, script plus `--lens`, *and* the call's recorded output carries a lens verdict, so echoing the invocation does not count as making it. The residual limitation is plain: on Codex and Cursor the inlined passes exist only as assistant-authored verdict blocks, so a run that fabricated two well-formed verdicts plus a commitment line would read as compliant. The report grades honest runs and detects skipped work; it does not withstand deliberate self-forgery.
- **A Claude lens verdict arrives one of two ways**, and both are read: asynchronously, as a task notification on a later turn, or synchronously, as the dispatching call's own tool result. A stored tool result is cut at 800 characters and on a contract verdict the cut usually lands inside `criteria[]`, so `criteria_unverified` is null on most synchronous runs — null means "no contract verdict parsed whole", never "zero unverified". A partial criteria list would under-report, which is worse than reporting nothing. `review_iterations` is null on the same principle: it counts the rounds the run's own fan-out commitment lines named, so a run whose fan-out is on the record only as tool calls reports null rather than a self-contradictory zero rounds.
- **`open_to_done_ms` is the span from the run's first ticket edit to its last**, measured from the earliest and latest timestamps rather than the first and last row, since tool rows are sequenced as recorded and can run out of order. It is not a proven `open`→`done` transition: the report sees that `ticket_edit` was called, never which status the call set. It is null when the run made fewer than two ticket edits — one edit is a point, not a span — and on Codex it can be unmeasurable outright: an MCP call recorded only at call-end is stored under the tool name `mcp`, carrying no name to match.
- **Unknown is never compliant.** A run whose runtime the parser cannot name, whose commitment line names a round it cannot count, whose invocation is followed by nothing, or whose signals conflict is classified `unknown`. The other classifications are `compliant` (a fan-out with this runtime's evidence behind it), `skipped_fanout` (a commit landed with no fan-out at all) and `incomplete` (no commit and no fan-out — blocked at the contract gate or abandoned, which is not a compliance failure).
- **JSON only, and diff-stable.** Runs are ordered by invocation time then session id — a stable sort, so runs that tie (two in one session, or two carrying no invocation timestamp) hold their agent/session/turn order — and the document carries no generation timestamp, so two reports over the same range are byte-identical and a before/after diff shows only what changed. `--since` is inclusive, `--until` exclusive; both take `YYYY-MM-DD` (local midnight) or RFC3339. `--db` overrides the database read.
- **A missing or pre-v4 `summaries.db` is an error**, not an empty report: "no runs" is the number being measured, and a zero meaning "nothing to read" reads exactly like a zero meaning "nobody ran `/work`".

### Per-/work-run cost report

`loom cost-report` measures what each `/work` run in `summaries.db` cost: turns, input/output/cache tokens and the dollars they price to, tool calls broken down by kind, subagents dispatched, how long they ran and what they cost, whether the run committed, and two measures of elapsed time. It is the evidence behind "tickets feel slower than they did", which cannot otherwise be confirmed or refuted.

```sh
loom cost-report --since 2026-08-01 > before.json
loom cost-report --since 2026-08-01 | jq '[.runs[].wall_clock_ms | values] | add / length'
```

- **A run is one `/work` invocation**, recognized and bounded exactly as `work-report` does it: from the invocation turn to the turn before the next invocation in the same session, else to the session's end. Session duration cannot stand in for ticket cost — a third of the sessions that commit a ticket commit two or more, one of them 22 — so attributing a whole session to a ticket over-counts by up to an order of magnitude. Cost is an intra-session span.
- **Two measures of time, on purpose.** `wall_clock_ms` runs from the invocation to the run's commit and is what is actually felt, idle included: every minute the human was asleep, in a meeting or reading the diff. `active_ms` sums the span's turn wall clock and its tool durations, so it is immune to that idle but is not the thing on the calendar. The gap between the two is itself the signal — it separates "the agent got slower" from "I was slower to respond". The two terms of `active_ms` overlap by construction (a tool call runs inside its turn's wall clock), which makes it an upper bound on attention rather than a disjoint sum.
- **Null means unmeasurable, never zero.** A run that never committed reports `wall_clock_ms` as null rather than running its span to the session end, so an abandoned run cannot inflate the trend; so does a run whose invocation or whose commit carries no usable timestamp, one whose commit timestamp precedes its invocation, and one whose only ticket-named commit landed after the next invocation — `committed` stays true there, but the commit belongs to a later run and cannot time this one. `subagent_duration_ms` is null when no dispatch in the span carried a duration — a background dispatch's span often cannot be resolved, and "not measured" must not read as "returned instantly". The counts beside them (`turns`, `tool_calls`, `subagents`) are still reported for a run that never committed: it cost what it cost.
- **Every recognized run is reported**, including the ones `work-report` classifies `unknown`. Cost is not a compliance grade, and dropping the runs that are hardest to classify would bias the trend toward the easy ones.
- **Each run says under what conditions it ran.** `models`, `efforts` and `cli_versions` are every distinct value the span's turns carried, in the order first seen — taken per turn, not per session, so a run whose model or effort changed mid-span lists both, in the order it happened — and are null when no turn in the span recorded the field, never an empty list. `errors` counts the error rows whose turn falls inside the span, so a session holding three runs attributes each error to at most one of them. `human_interactions` counts the turns in the span where the human acted: the stored user message, with any leading `<system-reminder>` blocks stripped, is non-empty and does not start with a harness envelope — a slash-command tag (`<command-name>`, `<command-message>`; the `/work` invocation itself does not count), a `<task-notification>`, local command output (`<local-command-stdout>`, `<local-command-caveat>`, `<bash-stdout>`, `<bash-stderr>`), Codex's expanded `<skill>` body, or Codex's `<recommended_plugins>`/`<environment_context>` preamble. Tool results never open a turn and Claude's injected skill body is dropped as a meta record, so neither reaches the rule. `<bash-input>` counts: the human ran a `!` command. The rule is one function, applied to Claude and Codex turns alike. The per-turn columns arrived in schema 6.
- **Each run is priced, from a table in the repo.** Transcripts carry tokens, never cost, so `cost_usd` is computed: the run's own turns, each at its turn's model and speed, at the rate in force at the run's invocation — `internal/pricing/rates.json` is keyed by model and effective date, so re-running the report over an old window does not reprice history. `cache_read_tokens` and `cache_creation_tokens` are priced at their own rates, not the input rate; a cache write is split by TTL, the share the transcript labelled 1-hour at the 1h write rate and the rest (5-minute or unlabelled) at the 5-minute rate, the API's default. A turn recorded at `speed: fast` prices input and output at the model's fast rates, with the cache multipliers stacked on the fast input rate. `subagent_cost_usd` is a separate figure: each dispatch in the span priced from its own transcript's usage split and model, never from the parent's blended count. Cost is null, never a default or zero, whenever anything in it could not be priced — a model the table does not carry, an invocation before the model's first effective date, a turn whose model was not recorded, a turn or dispatch whose records disagree on model or speed, fast mode on a model with no fast rate, or a dispatch with no shipped transcript — and `pricing_warnings` then names every cause (`unpriced model "codex-auto-review" at 2026-09-15`, `subagent 2 (reviewer): no transcript`); it is null when nothing went unpriced. Each turn is priced under its runtime's cache accounting: Claude records input exclusive of the cache buckets, so every bucket prices at its own rate; Codex records cached input as a subset of input, so the cache read is taken back out of the input before the two price at the list and cached-input rates, and a read larger than its input is a broken record (`turn 3: cache read exceeds input`) rather than a discount. Cursor journals document no cache convention, so a Cursor turn prices only when it carries no cache tokens at all and otherwise reports `cache accounting semantics unknown for cursor-cli` — and the journals Cursor CLI writes today carry no billing counters, so a Cursor run reports `token_usage_unavailable` and a null cost whatever its model. A span with nothing to price costs 0, not null. The table records its `source` and the `checked` date the rates were last read against it, and an entry may carry its own where it came from a different vendor page; the rates are assumed to have held since each entry's effective date, so when a vendor page changes, add an entry with the new effective date and update `checked` — the figures a reader gets are only as current as that date. Which Codex and Cursor identities the table covers, and which it deliberately does not, is in [Model pricing coverage](docs/pricing.md); every figure is an estimate at published API rates, not what a subscription invoiced. The pricing columns (per-turn cache-creation tokens and speed, per-dispatch usage) arrived in schema 7, so the report refuses an older `summaries.db` until `loom summarize --rebuild`.
- **JSON only, and diff-stable**, on `work-report`'s terms: the same ordering, the same `--since`/`--until`/`--db` flags, and no generation timestamp, so two reports over the same range are byte-identical and a before/after diff shows only what changed.

### Per-run report

`loom run-report --run <id>` measures everything attributable to one run — the parent's own span and every execution under it (subagents, routed lenses, Weft stage attempts, commands), nested and retried alike — where `cost-report` meters the parent span and the subagent rows it can see. It is one JSON document per run, for the CLI and for a UI, and is the read surface over the execution tree `internal/runs` assembles (`docs/execution-records.md`).

```sh
loom run-report --run 0f4c3a6e-2d1b-4b7e-9c8a-5e2f1d0a9b31 | jq .metrics.total
loom run-report --run transcript:claude-code:<session>:0 | jq '.telemetry.gaps'
```

- **Three scopes, each transcript counted once.** `metrics.parent` is the root's parent-only span — for a declared run it starts at the turn in progress at the record's `started_at`, else the first turn beginning at or after it (`telemetry.root_span: started_at`, or `invocation` when that is the invocation turn), and ends at the earlier of its `reporting_cutoff` and the start of the next declared run in the same invocation (`time.root_span`). A turn counts in one run only: the turn in progress stays with an earlier run that already counts it, and a run left with no turn of its own reports its parent usage as unavailable and names a gap. Historical runs remain invocation-anchored, and a root with no recognized invocation uses the whole session (`session`). `metrics.descendants` is every other execution, deduplicated by session; `metrics.total` is recomputed over the counted set. An execution naming a session another already counted — a stage recorded against the root's own transcript — is listed with `counted: false` and `counted_by` naming the one that did. A dispatch read off the root's transcript counts in at most one of the declared runs sharing an invocation: the run whose own records declare it, else the last one started by the time the dispatch began (one made in a resumed run's opening turn, before its record was written, goes with that turn). The other runs list it with `counted: false` and `excluded: attributed_to_sharing_run`, which is not a gap. Each scope carries turns, tool calls by kind and how many errored, tool time, tokens, failures, the models, efforts and CLI versions in force with how many turns carried each, execution time with how many executions were timed, and cost. Human interactions are the root's by construction — a descendant's user messages are the dispatching agent's prompts — so `descendants` reports 0 and `total` equals `parent`.
- **Tokens stay per runtime.** Claude records input exclusive of the cache buckets; Codex records cached input as a subset of input. `tokens_by_runtime` keeps each runtime's buckets under a `cache_semantics` label (`cache_separate`, `cache_read_included_in_input`) and each runtime's `total` is summed under its own semantics, so `total_tokens` never counts a Codex cache read twice — and cost is priced under the same label, the Codex read taken out of the input before either is priced. Cursor journals expose context occupancy without billing counters: their bucket uses `unknown` cache semantics and NULL counters/cost, and a scope containing unavailable usage has NULL total tokens. A Cursor session that did record counters prices only while it carries no cache tokens, since `unknown` names exactly the convention that would be needed to price one. See [Cursor measurement coverage](docs/cursor-session-records.md).
- **Failures apart from hook signals.** `failures` classes the error rows by source — `tool` (`tool_error`, `exec_error`, `patch_error`), `api` (`api_error`), `process` (`turn_aborted`), and `other` listed by source; `hook_signals` counts `stop_hook` rows separately, since a hook telling the agent to continue is not a failure.
- **Four measures of time, named.** `time.wall_ms` is one span, the run's `started_at` to its `ended_at` (`wall_basis`), or to `last_observed_at` for a run still going. `execution_time_ms` sums every counted execution's own span, so parallel children add where the wall does not. `tool_time_ms` sums tool durations over every counted execution. `legacy_active_ms` is the parent span's alone — the same figure `cost-report` reports as `active_ms` for the run — and carries `legacy_active_ms_semantics` beside it: its terms overlap, and it is an upper bound on attention rather than exclusive activity. The descendants' and total sums are under `metrics.descendants.legacy_active_ms` and `metrics.total.legacy_active_ms`.
- **Outcome is the record's; completeness is separate.** `run.outcome` is what the run record said (`completed`, `failed`, `stopped`), `running` when it declared a start and nothing has closed it, `unknown` when no record says — never inferred from telemetry. `telemetry.state` is `complete` only when every execution has ended and every one naming a transcript has that session in the database; otherwise `partial`, with `gaps` naming each cause — a session not folded, an execution still pending, a historical dispatch with no usage or no measured duration, an unresolved execution left uncounted. Partial coverage is named, never reported as zero usage. A terminal record arriving after a start-only one flips the outcome without changing usage.
- **Breakdowns and the tree.** `executions` lists every node depth-first, root first, then the unresolved ones (`placement`), each with its own span's metrics and duration; `stages` groups stage attempts by `(stage, occurrence)` with a `retries` count; `lenses` joins the lens execution records with the transcript's lens attempts on `(lens, round, attempt)`, listing an attempt from either side alone, each with an `attribution` — `execution` where a record joined, `transcript` where only the transcript paired a response (a native subagent lens writes no record), `unknown` where neither stands behind it; `attempts` is the flat retry view. `tree`, `unresolved` and `diagnostics` are the run as `internal/runs` reads it, with every empty list rendered `[]`.
- **A missing rate leaves the metrics standing.** Cost is priced as `cost-report` prices it, at the rates in `internal/pricing/rates.json` in force at the run's start; a model the table does not carry ([coverage](docs/pricing.md)) leaves `cost_usd` null, `pricing.available` false and the cause in `pricing_warnings`, and every other figure is still reported. Each scope is priced on its own — a Claude parent at Claude's rates and semantics, a Codex descendant at OpenAI's — and the total is their sum, or null when any scope in it is. `pricing` names the table's currency, source and checked date. An unknown run id is an error (`run not found: <id>`); a `summaries.db` older than schema 9 is refused until `loom summarize --rebuild`.

### Per-ticket rework report

`loom ticket-report` adds the runs in `summaries.db` up by ticket, across every agent: how many runs each ticket took, on which agents and to which outcomes, how many review rounds and human interactions they cost, and when the first started and the last ended. It answers what the reports above cannot without reading run after run — which tickets cost the most rework.

```sh
loom ticket-report --since 2026-08-01 > before.json
loom ticket-report --since 2026-08-01 --project loom | jq '.totals.tickets_by_review_rounds[:10]'
```

- **A run is what `run-report` calls one**: a declared `/work` or Weft run, or a `/work` invocation recognized from its transcript. `runs_by_agent` keys it by runtime (`claude-code`, `codex-cli`, `cursor-cli`, `antigravity-cli`, `weft`, or `unknown` when it states none) and `runs_by_outcome` by `run-report`'s outcome: `completed`, `failed`, `stopped`, `running` or `unknown`. A run is counted under the ticket it states. A start that was refused writes no run record, so refusals are not counted.
- **A ticket stated without its project** (`/work foo-1234`) is listed under its qualified id, `loom/foo-1234`, when exactly one qualified id stated by any run in the database ends in it, whether or not that run is in the range, and `--project` then keeps or drops it as that ticket. When none does, or tickets in two projects do, its project is unknown: it keeps a row of its own under the id as typed, and `--project` omits it, whichever project is named. Text around an id is not parsed: `/work resume loom/foo-1234` is listed as typed, and is no qualified id for a bare one to match.
- **Review rounds are `work-report`'s `review_iterations`** for the `/work` invocation a run is joined to. A Weft run has no invocation; its figure is the highest pass through its review stage. `total` counts each invocation once: a run stopped for an answer and resumed in the same session is several runs in one invocation, each of which reads that invocation's rounds, and adding them per run would multiply them. Where a resumed run numbers its rounds from 1 again, the invocation's highest round is still the figure, so `total` can be low there. A run on another ticket than its invocation's has no figure.
- **Human interactions are `run-report`'s** parent-scope figure, summed over the runs whose own transcript could be read.
- **Null means unmeasurable, never zero.** `runs_measured` beside each sum says how many of the ticket's runs it covers, so a partial sum does not read as a whole one. `first_started_at` and `last_ended_at` are null when no run has one; a run still going has no end, so `last_ended_at` is the latest end so far while `runs_by_outcome.running` is above zero.
- **Runs naming no ticket are under `no_ticket`**, tallied the same way and listed in `run_list`. They are in `totals`, and since they cannot be placed in a project either, `--project` keeps them. A run known only from its executions has no start, so it is listed only when neither `--since` nor `--until` is given.
- **`totals` ranks tickets** by runs and by review rounds, ties in ticket-id order. A ticket with no measured rounds is absent from the second ranking.
- **Friction is not reported**, because only Claude sessions write friction rows today and a count here would read as one across agents.
- **JSON only, and diff-stable**, on `work-report`'s terms: the same `--since`/`--until`/`--db` flags, applied to when a run started, and no generation timestamp. A missing `summaries.db`, or one older than schema 12, is an error.

### Sessions and their events

`loom sessions` lists the sessions of a set of tk projects over a time range, each with its identity, start and end, summary figures, the runs and tickets it is recorded under, the commits it landed and where its transcript stands. `loom session-report` follows one session to its tool usage and its time-ordered events. Both print one JSON document for a program to read; `docs/session-report.md` is the contract.

```sh
loom sessions --project loom --project ticket --since 2026-12-20 | jq '.sessions[] | {agent, session_id, start, end}'
loom session-report --agent claude-code --session <id> | jq .tool_usage
```

- **Nothing found and not answered are different.** `state` is `ok`, `empty`, `not_found` or `unavailable` with a reason code, and only the first two exit 0.
- **A session belongs to the range it overlaps**, where `cost-report` takes a run by when it was invoked.
- **No association is an empty list.** A session is tied to a run by an execution record or by the transcripts' own evidence, never by project or by time alone, and one a run could not place says so.
- **Cost stays in `run-report` and `cost-report`**; the contract gives the joins.

### Full tool output

`loom tool-output` finds tool calls by what they printed, where `summaries.db` keeps only the first 800 characters of each result. It reads the received transcripts themselves — Claude Code with its subagent transcripts, Codex CLI, Cursor CLI — through the same parsers the summarizer folds them with.

```sh
loom tool-output --since 2026-11-01 --until 2026-11-08 --match 'teardown:|kern\.procargs2' --command 'go test' --json
```

- **One JSON array** of `{agent, session_id, ticket, started_at, key_arg, output}` for every call started in `[--since, --until)` whose whole output matches `--match` (a Go regexp) and whose key argument contains `--command`, ordered by start. A window with nothing in it prints `[]` and exits 0. Without `--json` each match is a header line followed by its output.
- **`ticket` is null unless one run places the call.** Tickets come from the runs in `summaries.db` (`internal/runs`): a subagent or lens session takes its run's ticket, and a call in a run's root session takes the ticket of the run whose span holds its start. No `summaries.db`, no run, or runs that disagree all mean null.
- **Unreadable input is named, never skipped.** Each transcript, directory or `summaries.db` that cannot be read is one `{"path", "error"}` JSON line on stderr, and stderr carries nothing else; the rest are still read and printed, and the command exits 1, so a partial answer is never taken for a complete one.
- **Read-only.** Nothing under `$LOOM_HOME` is written. `summaries.db` is always opened immutable, so SQLite reads the main file alone and never creates or touches `-wal`/`-shm`, whatever the summarizer is doing. The accepted cost: runs still only in the uncheckpointed `-wal` are not seen, so their calls carry a null ticket until the summarizer checkpoints; a checkpoint landing mid-read can also fail the read (reported) or misattribute a ticket. A transcript last modified before `--since` is not opened, since it cannot hold a later call.

### Bug escape attribution

`loom escapes` attributes every done bug in the tk store to the agent sessions whose commits introduced it, and prints the share of loom commits that introduced a bug per (agent, model, cli_version), with precision against the hand-labelled fixture beneath.

```sh
loom escapes
jq -c 'select(.class == "unattributable") | {ticket, reason}' ~/.loom/escapes.jsonl
```

- **SZZ over the fix.** A bug's fix commits are those on the registered repo's HEAD whose subject carries its `[<id>]` marker. The lines they deleted or modified are blamed at each fix's parent with whitespace ignored on both sides; generated paths (`tests/golden/`) are skipped, as are lines written by the bug's own fix commits.
- **One class per bug.** `single` (one introducing commit), `multi` (several, credit 1/n each), or `unattributable` with a reason: no fix commit found, an add-only fix (no culprit is guessed), a git failure while blaming (written to stderr; the run continues), or no introducing commit in loom's `commits` table, which is where a human commit lands too. A blamed hash is joined to a loom commit only in the same repo, by origin remote (normalized, so SSH and HTTPS forms match) or cwd, so short-hash collisions across repos never cross-attribute.
- **The rate is introducing commits over commits.** `commits` counts every distinct loom commit in the slice reachable from HEAD in a registered repo, `introducing` how many of them introduced at least one attributed bug, and `rate` is their ratio. `credit` is the fractional sum beside it: 1 per single bug, 1/n per commit of a multi bug, so a commit that introduced several bugs counts once in `introducing` and several times in `credit`.
- **Precision is printed with the rates.** The hand-labelled fixture (`internal/escapes/testdata/labels.jsonl`) is embedded in the binary; the precision line (`precision on fixture blame-stage singles`) scores the fixture bugs the blame stage classes `single`, before the loom join, against their labelled introducing commits, the same measure `TestPrecisionAgainstFixture` holds at 60% or better.
- **Per-bug JSONL.** Every done bug is written once to `$LOOM_HOME/escapes.jsonl` (`--out` overrides) with its fix commits, blamed commits and line counts, and the matched session with its `/work` runs, so a wrong attribution can be debugged from the file. `--db` overrides the database read; one older than schema 8 is refused.

---

### Where ticket context comes from

The TUI, `loom dev`, `loom relevant` and the knowledge review commands read tickets from the tk central store on this machine (`central_root` in `~/.ticket/config.yaml`), or, on a machine in tk's hosted mode, from its tk server. `loom synthesis-input`, `loom project-state` and `loom escapes` read them through the `tk` CLI, which has to be a version with hosted mode; no tk release through v8.15.0 has it.

```yaml
# ~/.ticket/config.yaml
server: https://tk.enderrealm.com
server_token_file: /Users/you/.ticket/server-token   # the default
projects:
    loom:
        path: /Users/you/code/loom
```

- **The setting is tk's own**, read by tk's rules: an `https` URL, or `http` to a loopback IP only, and a token file with no group or other permission bit. Without `server` nothing changes. With it, a `central_root` still in the file is never read, and a `server` or token loom cannot use is an error rather than a way back to the local store. `TK_STORE_ROOT` always means the local store it names.
- **Reads only.** Loom calls `GET /api/graph` and `POST /api/ticket_show`. Filing a ticket candidate runs the `tk` CLI. A checkout resolves to its project on this machine: the registered path, then the origin remote's name, then the directory name.
- **An outage is not an empty project.** While the server, or a local store, cannot be read, the dashboard's TICKETS column reads `unavailable`, a project's detail gives the reason, the activity view says `tk store unavailable` and `loom dev` prints the reason under ready tickets. A store tk could read only in part is shown as `incomplete`, with tk's diagnostics in the detail and activity views.
- **`loom relevant` tells the two failures apart.** An ID no ticket has fails with `ticket not found: …`; a server that cannot answer fails with `tk server <url> is unreachable` or `is unavailable`.

---

# Transport

A lightweight agent-session shipper. The client (`loom shipper daemon`) walks agent session files, ships byte-delta batches to the server (`loom receiver`) over HTTPS (see [Terminate TLS](#3-terminate-tls-in-front-of-the-receiver)), and persists per-session cursors so subsequent runs are incremental and idempotent. The shipper runs as a long-lived KeepAlive daemon with an in-process ticker (driven by `interval_minutes` in config); it does not rely on launchd's `StartInterval`, which dasd coalesces aggressively on modern macOS.

**Agents supported:** Cursor CLI (the received `cursor-store-v1` journals, with children as separate sessions), Claude Code (sessions at `~/.claude/projects/<sanitized-cwd>/<uuid>.jsonl`, plus the transcripts of the subagents that session dispatched, anywhere under `~/.claude/projects/<sanitized-cwd>/<uuid>/subagents/` — directly in it for a plain dispatch, one level deeper under `workflows/<wf_id>/` for a workflow one, whose `journal.jsonl` is the workflow's own bookkeeping and is not a transcript) Codex CLI (rollouts at `~/.codex/sessions/<yyyy>/<mm>/<dd>/rollout-<ts>-<uuid>.jsonl`) and Antigravity CLI (`<sessions dir>/<conversation-id>/.system_generated/logs/transcript_full.jsonl`, where the sessions dir is the `antigravity-cli` entry's in `~/.warp/harnesses.json`; with no entry agy is skipped with a logged reason, never read from a default path — see [`docs/antigravity-session-records.md`](./docs/antigravity-session-records.md)).

A host can also ship a JSON-lines metric sample log, named by `host_metrics_log` in its `config.json`; capture follows it across newsyslog rotation, the summarizer folds it into `host_samples`, and `loom samples` serves it by host and time range. See [`docs/host-metrics.md`](./docs/host-metrics.md).

A session run from a throwaway working directory — a review lens started in an empty `mktemp -d` so the reviewed repo cannot instruct its reviewer — reports that directory as its cwd, which would make every run its own project and leave it with no knowledge scope. Its launcher stamps the checkout it is about in `~/.loom/attribution.jsonl` and the Codex adapter resolves identity through it; the producer contract is [`docs/attribution-stamps.md`](./docs/attribution-stamps.md).

A hosted Claude session reaches the shipper through a spool. Under `weft-worker --agent-user` claude runs as `weftagentN`, whose 0700 home the operator's shipper cannot read, so the worker copies that user's transcripts into `$LOOM_HOME/spool/claude/projects/`, a mirror of `~/.claude/projects`: `<project>/<session>.jsonl` and `<project>/<session>/subagents/**`. They ship under `claude-code` through the same listing as the operator's own tree, and a machine with no hosted runs has no spool and no error. The copier's side of the contract:

- The spool is operator-only.
- Each file lands by write-to-temp then rename, never truncated in place, because capture reads it by byte offset. The temp name must not end in `.jsonl`, or it lists as a session.
- Only regular files land in it.

Capture runs as the operator and follows symlinks, so the listing holds that last rule itself. It skips a spool entry that is not a regular file or a directory, at every level and for `.meta.json` sidecars too, and a name the receiver would refuse; each skip logs a `skip stage=list` line, and a refused sidecar costs only its metadata. Cursors key on agent and session alone, so a key that is already listed is skipped the same way: the operator's own tree is listed first and keeps it. A hosted worktree may be gone by capture time, in which case `git_remote` resolves empty and the session groups by `cwd`. [`docs/transcript-trust-and-redaction.md`](./docs/transcript-trust-and-redaction.md) covers what an agent can claim through these files.

## State locations

```
~/.loom/
  config.json                                  # client: server URL, auth token, interval
  transport/
    cursors/source/<agent>/<key>.cursor        # client: next byte read from source
    cursors/ship/<agent>/<key>.cursor          # client: next byte shipped to receiver
    staging/<agent>/<project>/<uuid>.jsonl     # client: bytes captured locally
    staging/<agent>/<project>/<uuid>.meta.json # client: per-session project identity
    staging/cursor-cli/<project>/<uuid>.capture.json
                                               # client: what the staged Cursor journal covers
    staging/<agent>/<project>/<parent>/subagents/
      <agent-id>.jsonl                         # client: subagent bytes captured locally
      <agent-id>.subagent.json                 # client: dispatch metadata (parent, agent type, tool use id)
  attribution.jsonl                            # producers: throwaway work root → checkout
    shipper.lock                               # client: flock, one shipper at a time
    shipper.log                                # client: launchd stdout/stderr capture
  spool/claude/projects/                       # worker: hosted agents' transcripts, mirroring ~/.claude/projects
  received/                                    # server: default storage root
    <agent>/
      <sanitized-project>/
        <uuid>.jsonl                           # appended-to session file
        <uuid>.offset                          # next expected byte (idempotency)
        <uuid>.meta.json                       # project identity (git remote, raw cwd)
        <parent>/subagents/
          <agent-id>.jsonl                     # subagent transcript, with its own .offset/.meta.json
          <agent-id>.subagent.json             # dispatch metadata (parent, agent type, tool use id)
  summaries.db                                 # server: normalized summary database
  summarizer.log                               # server: summarizer launchd capture
  knowledge/                                   # durable knowledge store (separate git repo)
  knowledge-git.log                            # knowledge-store commits that could not be recorded or pushed
  drafts/                                      # TUI edits in progress, and those the store refused
```

State lives per-user per-machine. Override the root with `LOOM_HOME=/some/path`.

`<agent>` is `claude-code`, `codex-cli`, `cursor-cli`, or `antigravity-cli`. The two-stage shipper captures from the agent's source directory into local `staging/`, then ships staging deltas to the receiver — so the agent can clean up its own session files without losing data. Cursor's mutable SQLite records become a lossless journal in staging; the other transcript sources retain their JSONL byte framing.

A subagent transcript travels under the session that dispatched it: it stages at `staging/<agent>/<project>/<parent>/subagents/`, lands at `received/<agent>/<project>/<parent>/subagents/`, and carries a `.subagent.json` sidecar with what the agent recorded about the dispatch. Its cursor key `<key>` is `<parent>.<agent-id>`; for a transcript nested below `subagents/`, `<agent-id>` is its path under that directory joined with `.` (`workflows.wf_5daf2eee-720.agent-a0e0`), so it stays a single path component and two dispatches under one parent can never share a staging file or a cursor. A top-level session's `<key>` is its `<uuid>`.

### Project identity

Each session carries an authoritative project identity captured at the shipper:

- **`git_remote`** — `git -C <cwd> remote get-url origin` at capture time, normalized (SSH and HTTPS variants of the same origin collapse). Canonical when present.
- **`cwd`** — the raw, unsanitized working directory the agent reported. Authoritative fallback when there's no git remote.
- **`root_slug`** — the legacy sanitized path used as the on-disk storage directory, kept for backward compatibility.

Identity travels in `wire.IngestRequest.ProjectIdentity` (optional; pre-identity clients omit it), is persisted by the receiver as a `<session>.meta.json` sidecar next to the JSONL, and is folded into `summaries.db` (`sessions.git_remote`, `sessions.cwd_raw`). The TUI groups projects by `git_remote`, then `cwd`, then `root_slug` — so the same repo shipped from two laptops with different sanitized paths rolls up into one project, and basename collisions like `code/loom` vs `other/loom` stay separate.

## Server setup

The server can be any Mac reachable from the client(s). It can be the same machine as the client for experimentation.

### 1. Generate and export a shared bearer token

```sh
export LOOM_RECEIVER_TOKEN="$(openssl rand -hex 32)"
```

On first `loom install receiver`, this value is persisted to `~/.loom/receiver-token` (mode 0600), so later installs and the auto-updater's re-bootstrap don't need it re-exported. If you skip the export, an interactive install prompts for the token; a non-interactive install with no env var and no token file errors instead.

The same value goes into the client's `~/.loom/config.json` on each shipping machine.

### 2. Install the receiver agent

```sh
loom install receiver
```

This:
1. Resolves the bearer token (`LOOM_RECEIVER_TOKEN` → `~/.loom/receiver-token` → interactive prompt) and persists it to `~/.loom/receiver-token` (0600)
2. Creates `$LOOM_HOME/received/`
3. Writes `~/Library/LaunchAgents/com.loom.receiver.plist` with `KeepAlive=true` (restarts on exit), `RunAtLoad=true` (starts immediately), and `LOOM_HOME` baked into `EnvironmentVariables`. The token is read from `~/.loom/receiver-token` at runtime, not the plist, so it's not exposed via the plist or `launchctl print`
4. Validates the plist with `plutil -lint`
5. Boots out any prior instance, bootstraps the new one, and waits for launchd to run a process for it — `kickstart`ing once if none appears, and failing the install by label if none comes up
6. Polls `/healthz` on the receiver's local bind (`http://127.0.0.1:8765/healthz` by default) for up to 10s to confirm it came up

The plist runs the loom binary at the absolute path of whichever `loom` was on `$PATH` at install time. Rebuild to the same path and the next respawn picks up new code.

### 3. Terminate TLS in front of the receiver

The receiver serves plain HTTP and does not terminate TLS itself. Shippers carry verbatim transcripts and the bearer token, and they refuse a non-loopback `server_url` that is not `https://`, so a server reached from another machine runs a TLS terminator in front of a receiver bound to loopback. Do not open port 8765.

The receiver binds `127.0.0.1:8765` by default, so the plaintext port is reachable only from the server itself and nothing needs setting. A receiver installed without `receiver_addr` has no `--addr` in its plist and takes that default each time it starts, so an older install moves to loopback once it restarts on a release that carries it.

To listen elsewhere, set `receiver_addr` in the server's `$LOOM_HOME/config.json`, then reinstall the receiver. An address off loopback, such as `:8765` (all interfaces), leaves the plaintext port reachable beside the terminator:

```json
{
  "receiver_addr": "127.0.0.1:9000"
}
```

```sh
loom install receiver
```

`receiver_addr` becomes the plist's `--addr`, so the updater's re-bootstrap keeps it. It needs a fixed numeric port.

Then point a terminator at it. Either of these works:

```sh
# Tailscale: HTTPS on the tailnet, with a certificate Tailscale provisions.
# server_url = https://<machine>.<tailnet>.ts.net
tailscale serve --bg --https=443 127.0.0.1:8765
```

```
# Caddy: a public name, certificate managed by Caddy.
# server_url = https://loom.example.com
loom.example.com {
	reverse_proxy 127.0.0.1:8765
}
```

Any terminator will do if it meets these requirements:

- It forwards `/healthz` and `/v1/ingest` to the receiver with the `Authorization` header and POST body intact, and allows large request bodies: one POST carries a session's whole unshipped delta, which on first ship is the full transcript. Some proxies cap bodies by default (nginx at 1 MB).
- It answers on the `https://` URL directly. The shipper holds every redirect to the same rule as `server_url`, so a redirect to `http://` is refused rather than followed.
- Its certificate chains to a CA the shipping machine's system trust store accepts. The shipper verifies it and has no option to skip that. A private CA, such as Caddy's `tls internal`, has to be trusted on each shipping machine first.

Health checks stay on their own side of the terminator:

- `loom install receiver` polls the receiver's local bind over plain HTTP, which works whether or not a terminator is running. A wildcard bind is polled on `127.0.0.1`.
- The shipper's per-tick health check is `GET <server_url>/healthz` over HTTPS, through the terminator, and it gates shipping.
- `loom status` sends no request of its own: its sync health reports the result the shipper last recorded. From a shipping machine, `curl https://<server>/healthz` checks the whole path, certificate included.

### Receiver flags (for manual runs)

For foreground debugging:

```sh
LOOM_RECEIVER_TOKEN=<token> loom receiver
# → loom-receiver listening on 127.0.0.1:8765 storage=/Users/<you>/.loom/received
```

| Flag            | Default                          | Purpose                                  |
| --------------- | -------------------------------- | ---------------------------------------- |
| `--addr`        | `127.0.0.1:8765`                 | Listen address                           |
| `--storage`     | `$LOOM_HOME/received`            | Where to write session files             |
| `--auth-token`  | (empty; falls back to env)       | Shared bearer token; empty disables auth |

Auth token can also come from `LOOM_RECEIVER_TOKEN`, or the persisted `~/.loom/receiver-token` written at install time. If none is set, the server accepts all requests (dev/localhost only).

---

## Client (remote machine) setup

Each machine you want to ship sessions from runs its own loom shipper daemon + config + launchd agent.

### 1. Create `~/.loom/config.json`

```json
{
  "server_url": "https://your-server",
  "auth_token": "the-same-token-as-the-server",
  "interval_minutes": 10
}
```

| Field                         | Required | Default | Notes                                                                                                   |
| ----------------------------- | -------- | ------- | ------------------------------------------------------------------------------------------------------- |
| `server_url`                  | yes      | —       | Base URL of the receiver; no trailing `/v1/ingest`. Must be `https://`, or `http://` to a loopback host (see below) |
| `auth_token`                  | no       | empty   | Bearer token; must match the server                                                                     |
| `interval_minutes`            | no       | `10`    | In-process ticker cadence inside `loom shipper daemon`                                                  |
| `interval_seconds`            | no       | unset   | Same cadence in seconds; when set it takes precedence over `interval_minutes`. Must be positive.        |
| `summarizer_interval_seconds` | no       | `30`    | Watch-mode sweep cadence baked into the summarizer plist by `loom install summarizer`. Must be positive. |
| `allow_plaintext_transcripts_and_token` | no | `false` | Lets the shipper use `http://` to a non-loopback host, exposing transcripts and the token to the network path. See below. |
| `receiver_addr`               | no       | unset   | Server role: the receiver's listen address, as `host:port`, baked into its plist by `loom install receiver`. Unset keeps `127.0.0.1:8765`, loopback only. |
| `host_metrics_log`            | no       | unset   | Absolute path of a metric sample log this host writes, shipped as `loom-host-metrics`. Unset ships none. See [`docs/host-metrics.md`](./docs/host-metrics.md). |

The seconds fields and `receiver_addr` are the only ones the server role reads: a server has no `server_url`, and `loom install summarizer` reads `summarizer_interval_seconds` from `$LOOM_HOME/config.json` when the file exists, falling back to `30` when it does not. A zero or negative value in either seconds field is rejected rather than defaulted.

The shipper sends verbatim transcripts and the bearer token, and bearer auth provides no confidentiality, so it requires a confidential transport and refuses anything else:

| `server_url`                                              | Result                                                                   |
| --------------------------------------------------------- | ------------------------------------------------------------------------ |
| `https://…`                                               | Accepted; the server's certificate is verified                           |
| `http://` to `localhost`, `127.0.0.0/8` or `[::1]`        | Accepted; nothing leaves the machine                                     |
| `http://` to anything else                                | Refused, unless `allow_plaintext_transcripts_and_token` is `true`        |
| Any other scheme, no host, or not a URL                   | Refused; the opt-out does not cover these                                |

Redirects are held to the same table, hop by hop. A refusal fails `loom install shipper`, stops any tick with the reason in `~/.loom/transport/shipper.log`, and is printed by `loom status`.

`allow_plaintext_transcripts_and_token` is for a path you have already secured some other way, such as an encrypted tunnel, or a network you trust end to end. Every shipper tick logs a warning while it is set.

Permissions: `chmod 600 ~/.loom/config.json` — it contains the bearer token.

### 2. Install the shipper agent

```sh
loom install shipper
```

This:
1. Loads `$LOOM_HOME/config.json` to read the tick cadence (`interval_seconds`, else `interval_minutes`)
2. Writes `~/Library/LaunchAgents/com.loom.shipper.plist` with `KeepAlive=true`, `ThrottleInterval=10`, `RunAtLoad=true`, and `ProgramArguments=[<loom>, shipper, daemon]`
3. Validates the plist with `plutil -lint`
4. Boots out any prior instance and bootstraps the new one

The shipper plist intentionally has no `StartInterval` — dasd coalesces those aggressively on modern macOS (observed gaps of 24h+ in production). The daemon stays resident, runs the capture+ship pass on its own `time.Ticker`, and respawns on crash via `KeepAlive`.

### 3. Verify

```sh
loom status
tail -f ~/.loom/transport/shipper.log
```

First tick walks every session under `~/.claude/projects/` and `~/.codex/sessions/` and ships each one in full. Subsequent ticks ship only new bytes per session, and the daemon remembers what it has already captured and shipped: a session whose files' size and mtime have not moved costs a tick a stat per file and nothing it has to open. Every 10 minutes, and on every start, the daemon drops that memory and reads every session again, so a change made behind it, such as a cursor edited by hand or a `loom shipper once` run beside it, is picked up within that interval. The summarizer under `--watch` does the same with the sessions its database reports current, asking again every 10 minutes. `loom status` uses none of that memory and measures from disk. It reads a Cursor session's store and staged journal only when one of them has moved, by size and mtime, since the capture recorded beside the journal in `.capture.json`, so what it cannot see is a store rewritten in place to the same size and mtime, which the running daemon's capture does not see either. Measured costs are in [`docs/idle-cost.md`](./docs/idle-cost.md).

---

## Cloud sessions

A Claude Code cloud session runs in a VM no shipper daemon watches. A repo that should capture its cloud sessions checks in a Stop hook that runs `loom shipper hook` after every turn; the VM's egress proxy carries the request to the receiver and attaches the bearer token on the way. Capture is per repo: a session spanning several repos is captured only by a repo whose hook it runs, and the subagent transcripts it dispatches are not shipped.

`loom shipper hook` reads the hook payload on stdin, takes `transcript_path` and `cwd` from it, and ships the transcript's complete lines to `$LOOM_SERVER_URL`. It keeps no local state: a session can move to a fresh VM with its transcript restored and nothing else, so every invocation sends from offset 0 and, when the receiver already holds a prefix, resends from the `expected_from` in its 409. The received file stays byte-identical to the transcript. It sends no `Authorization` header of its own, logs to stderr and `~/.loom/transport/shipper.log` in the VM, and always exits 0, since a Stop hook exiting 2 keeps the agent from stopping.

### 1. Give the receiver a public HTTPS name

Tailscale Funnel forwards a public `https://<machine>.<tailnet>.ts.net` to the loopback receiver, which keeps its `127.0.0.1` bind. The tailnet policy has to grant the machine the `funnel` attribute first.

```sh
tailscale funnel --bg 127.0.0.1:8765
```

Funnel publishes `/healthz` and `/v1/ingest` to the internet, so the bearer token is the only gate: run it only in front of a receiver that has one (`~/.loom/receiver-token`), since a receiver with no token accepts every request. `tailscale funnel status` shows what is published.

### 2. Configure the cloud environment

In the environment the sessions run in:

- **Allowed domains:** add the Funnel hostname, `<machine>.<tailnet>.ts.net`.
- **Network secret:** add the receiver token for that hostname so the proxy sends `Authorization: Bearer <token>` on requests to it. The token lives only there: never in the repo, the setup script or an environment variable.
- **Environment variable:** `LOOM_SERVER_URL=https://<machine>.<tailnet>.ts.net`. It is held to the `server_url` rule, https unless loopback, with no plaintext opt-out.
- **Setup script:** builds the shipper. The module path is `loom`, so `go install github.com/…@latest` cannot fetch it; clone and build instead. go.mod needs Go 1.26; an older toolchain in the image downloads it, which needs the Go proxy among the allowed domains. Set `ref` to a release tag to pin the build.

```sh
#!/bin/bash
set -euo pipefail
ref=main
src="$(mktemp -d)"
git clone --depth 1 --branch "$ref" https://github.com/EnderRealm/loom "$src"
(cd "$src" && go build -o /usr/local/bin/loom ./cmd/loom)
```

### 3. Check in the hook

In the repo's `.claude/settings.json`. The guard skips the hook where `LOOM_SERVER_URL` is unset, so local sessions on the same repo, which the shipper daemon already captures, do not run it:

```json
{
  "hooks": {
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "[ -z \"$LOOM_SERVER_URL\" ] || loom shipper hook",
            "timeout": 120
          }
        ]
      }
    ]
  }
}
```

Each Stop posts the whole transcript once before the receiver names where to resume, so a long session uploads its full transcript every turn. The timeout covers the shipper's retries against an unreachable receiver; a failed turn is picked up at the next Stop.

### 4. Verify

From the cloud session, `cat ~/.loom/transport/shipper.log` shows a `ship` line per turn, or the `fail stage=hook` reason. On the server, the session lands at `~/.loom/received/claude-code/<project>/<session>.jsonl`; `sha256sum` it against the VM's transcript. `env` in the VM should carry no receiver token.

---

## Uninstall

```sh
loom uninstall
```

Removes every loom launchd agent (tolerant of any being absent) and their plist files. **Preserves** `~/.loom/` state and the installed binary. `sudo loom uninstall --system` does the same for the boot-time daemons and removes `/etc/sudoers.d/loom`. Full wipe:

```sh
rm -rf ~/.loom
rm -f ~/.local/bin/loom
```

---

## Commands reference

**The `loom` binary** is the single entry point. Subcommands:

| Command                       | What it does                                                                |
| ----------------------------- | --------------------------------------------------------------------------- |
| `loom shipper daemon`         | Long-lived shipper; capture+ship on `interval_minutes`. The launchd target. |
| `loom shipper once`           | Single pass; ship any new bytes and exit. Manual debugging.                 |
| `loom shipper health`         | Last-sync, pending count, uncaptured bytes per project.                     |
| `loom shipper hook`           | Ship the transcript a Claude Code Stop hook names on stdin to `$LOOM_SERVER_URL`. See [Cloud sessions](#cloud-sessions). |
| `loom receiver`               | Run the ingest server (`127.0.0.1:8765` by default).                        |
| `loom summarize [--watch]`    | Fold received sessions into `~/.loom/summaries.db`.                         |
| `loom summarize --rebuild`    | Drop and re-fold the summary DB; the upgrade path for schema bumps.         |
| `loom summarize --strict`     | One-shot sweep that exits non-zero when any session errored; the form a ticket `verify:` line uses. |
| `loom work-report`            | `/work`-run compliance metrics from the summary DB, as JSON.                |
| `loom cost-report`            | Per-`/work`-run cost — turns, tokens, tools, time, conditions — as JSON.    |
| `loom run-report --run <id>`  | One run's tree with parent, descendant and total metrics, as JSON.          |
| `loom ticket-report`          | Runs, outcomes, review rounds and human interactions per ticket, as JSON. See [Per-ticket rework report](#per-ticket-rework-report). |
| `loom sessions [--project <name>]...` | Sessions of a set of projects over a time range, as JSON. See [Sessions and their events](#sessions-and-their-events). |
| `loom session-report --agent <a> --session <id>` | One session's tool usage, commits, delivery and events, as JSON. |
| `loom samples --host <h> --since <t> --until <t>` | A host's metric samples in `[since, until)`, as a JSON array of the lines as written. |
| `loom relevant --for-ticket <id>` | Rank validated truths and decisions against a ticket.                   |
| `loom knowledge list [--scope <name>]... [--state <state>]...` | The store's artifacts and candidates, rejected and filed included, as JSON. See [`docs/knowledge-review.md`](./docs/knowledge-review.md). |
| `loom knowledge show <ref>`   | One item with its text, as JSON.                                            |
| `loom knowledge duplicates <ref>` | A ticket candidate's possible duplicates in tk, and the token to file it with, as JSON. |
| `loom knowledge review`       | Apply one review decision read as JSON on stdin: validate, reject, restore, edit, copy to universal or file. |
| `loom knowledge write`        | Apply a JSON write plan on stdin to the knowledge store as one commit, and push it. |
| `loom knowledge scope add <name>` | Create a project's scope directory in the knowledge store.              |
| `loom ui`                     | Interactive dashboard (alias: `loom tui`); `--run <id>` opens a run's detail. |
| `loom install <component>`    | Components: `server` / `remote` / `receiver` / `summarizer` / `shipper`. `server`/`remote` also record the machine role. |
| `loom uninstall`              | Remove every loom launchd agent. State preserved.                           |
| `loom status`                 | Launchctl state per component + sync health + config presence; `--json` prints the component states and sync health as one object. |

**`./install.sh`** is a transitional forwarder (`--install-X` → `loom install X`); use the loom binary directly going forward.

### `loom status --json`

One object on stdout, for a program that must not parse the plain report. Times are RFC 3339. Run it as the user whose `$LOOM_HOME` the components use: logs and sync state are read from there.

| Field | Meaning |
| ----- | ------- |
| `role`, `role_error` | The machine role, null when none is set; `role_error` when the marker can't be read or holds no known role. |
| `components.<name>` | Always all of `receiver`, `summarizer`, `shipper`, `updater`. |
| `….installed`, `….expected` | Whether the plist exists, and whether the role expects the component (false with no role). Null when unknown. |
| `….state` | launchd's own state (`running`, `not running`, `spawn scheduled`, …), or `not-installed`, `not-loaded`, or `unknown` when it could not be read. |
| `….last_exit_code`, `….last_exit_signal`, `….last_exit_reason` | How the last process ended. launchd reports a signal (`Killed: 9`) or a reason (a jetsam kill) in place of a code. All null with no `error` means it has never exited, or is not loaded or not installed. |
| `….last_activity` | When the log was last written; null when there is no log, or the component is not installed. |
| `….error` | What could not be read about the component, null when everything was. |
| `sync` | Null when the shipper is not installed, in either launchd domain. |
| `sync.last_success` | Last tick that reached the receiver; null when none has. |
| `sync.unshipped_sessions` | Staged sessions not fully shipped. |
| `sync.uncaptured_sessions`, `sync.uncaptured_bytes` | Source sessions holding bytes not yet captured into staging, and those bytes: the figures on `loom shipper health`'s `uncaptured sessions:` line. Null when any agent's sessions could not be listed or any session read. |
| `sync.failure_active` | Whether the last tick failed: its config could not be loaded, the receiver could not be reached, or a session failed to ship or capture. A shipper that could not start because its config did not load counts as failed too. The next healthy tick clears it. It does not depend on a notification being enabled (`notify_on_failure`) or delivered. |
| `sync.error` | What could not be read; the values it covers are null. |

A reading that could not be taken is reported in the object, as an `error` beside a null or `unknown`, and the exit code stays 0. A non-zero exit means no object was printed.

---

## Updates

The key design fact: **the launchd plist pins an absolute binary path at install time**. Whatever writes a new binary to that path — the updater installing a release, or you building locally — the next scheduled tick runs it, no reinstall needed.

### Released updates

Install the updater (see [Auto-update](#auto-update)). It polls GitHub Releases, installs each new release over `~/.local/bin/loom`, and kickstarts every agent. This is the production update channel; nothing manual is required.

### Testing an unreleased build

To run code that hasn't been released yet, build in place over the pinned path and kickstart the daemons. The shipper reads its interval at daemon startup, the receiver re-execs on `KeepAlive`, and the summarizer's watch loop is interruptible — kickstarting all three is enough.

```sh
cd loom
go build -o ~/.local/bin/loom ./cmd/loom

launchctl kickstart -k gui/$(id -u)/com.loom.receiver
launchctl kickstart -k gui/$(id -u)/com.loom.summarizer
launchctl kickstart -k gui/$(id -u)/com.loom.shipper
```

The updater will reinstate the latest release on its next tick, so use this only for local testing.

### When a reinstall is required

Re-run `loom install <component>` when any of these change:

- **`receiver_addr`** in config — baked into the receiver plist as `--addr` at install time; reinstall the receiver after editing
- **`server_url`** after a transport refusal — a refused `loom install shipper` stops the running shipper, so reinstall it once the config is fixed

- **Binary path** — you moved the loom binary off the absolute path the plist pinned
- **`interval_minutes` / `interval_seconds`** in config — only take effect at daemon startup; reinstall (or kickstart -k) the shipper after editing
- **`summarizer_interval_seconds`** in config — baked into the summarizer plist as `--interval` at install time; reinstall the summarizer after editing
- **`LOOM_HOME`** — if non-default, it's baked into `EnvironmentVariables` on every plist
- **`LOOM_RECEIVER_TOKEN`** — persisted to `~/.loom/receiver-token` at install time; re-export and reinstall (or edit the file) to rotate

`loom install` boots out any prior instance with the same label before bootstrapping the new plist, so reinstall is always safe.

### Upgrading a shipper that uses `http://`

Releases before the transport check accepted any `server_url`. When the updater reaches a machine whose `server_url` is now refused, it stops that shipper instead of leaving it on the old binary sending plaintext; `loom status` then says `SHIPPING REFUSED`, and at the next login launchd respawns the shipper, which exits with the same reason every 10 seconds. Nothing is captured or shipped until the config is fixed. Moving the server behind TLS first (see [Terminate TLS](#3-terminate-tls-in-front-of-the-receiver)) and changing `server_url`, or setting `allow_plaintext_transcripts_and_token`, avoids the gap. Then run `loom install shipper`.

### Wire protocol changes

Both sides import `loom/transport/internal/wire`. If `IngestRequest` or `IngestResponse` ever changes shape, **update both sides at roughly the same time**. There's no version byte and no negotiation. A mismatch produces 400-level responses on the server and `failed=` counts on the client until both are on the same version. Failed batches retry on the next tick — no data loss during a brief skew.

### Cursor and offset file formats

Both are plain decimal integers in files on disk. Not negotiated, not serialized across the wire. Unlikely to change; if they ever do, a one-shot migration would run on each side independently.

### What persists across updates

- `~/.loom/config.json` — user-owned, never touched by the binary
- `~/.loom/transport/cursors/` — client cursors; keep them, they make updates resumable
- `~/.loom/received/` — server storage; keep it
- `~/.loom/transport/shipper.log` — append-only, rotate manually if it grows
- `~/.loom/summaries.db` — disposable. The summarizer rebuilds it from `~/.loom/received/` on demand. When this binary's schema is newer than the on-disk DB, the summarizer refuses to open it and instructs the user to re-run with `--rebuild`.

### Summary DB upgrades

```sh
loom summarize --rebuild       # drops summaries.db and re-folds from received/
```

Use this whenever the summarizer reports `summary db schema is outdated`. The DB is treated as a derived artifact — there's no migration path because there doesn't need to be one.

### Verifying a sweep from a ticket

A parser fix is honestly checked by a full sweep reporting zero errors, so a loom ticket's criterion is written:

```yaml
verify: loom summarize --force --strict
```

`ticket_verify` execs that line as a single argv with no shell, so a `| grep -c errored=0` over the log is literal text and never runs; the exit code is the only channel it reads, and the binary has to own it. Without `--strict` a sweep exits 0 whatever its `errored` count, and a bare `loom summarize` criterion would record `pass` on any corpus. `--strict` makes the one-shot sweep exit non-zero when any session errored; it is refused together with `--watch`, which has no exit to report.

The flag was chosen over a `./scripts/verify-sweep.sh` wrapper: the wrapper would need a shell to grep the count out of the log, plus one more entry in the host's `verify_allow`, and with `bash` already listed on this host the narrowing buys nothing. Listing `loom` itself in the machine-local `verify_allow` in `~/.ticket/config.yaml` grants more than a sweep — `loom knowledge write` commits to the knowledge store, and the sweep writes `~/.loom/summaries.db` — but the DB is a disposable derived artifact rebuilt from `received/`, the list is already shell-wide through `bash`, and this is an attended single-user host, so neither adds reach a verify line does not already have. A machine wanting the narrower list drops `bash` and keeps `loom`, accepting every loom command as reachable, or replaces `loom` with a `./scripts/…` entry.

A full forced sweep is ~36s on this host today (3204 sessions), inside tk's default 120s `verify_timeout`; raise loom's per-project `verify_timeout` in `~/.ticket/config.yaml` when the corpus outgrows it.

---

## Troubleshooting

First stop for any issue: `loom status`. It reports which agents are loaded, whether the config exists, and prints key launchctl fields.

**`config not found at ~/.loom/config.json`** — client hasn't been configured. Create the file (see "Client setup" step 1), then re-run `loom install shipper`.

**`LOOM_RECEIVER_TOKEN not set and no ~/.loom/receiver-token`** (from a non-interactive `loom install receiver`) — export the token first: `export LOOM_RECEIVER_TOKEN="$(openssl rand -hex 32)"`, then re-run the install, or run the install interactively to be prompted.

**All POSTs return 401** — token mismatch. Check that the server's `~/.loom/receiver-token` matches `auth_token` in `~/.loom/config.json` on the client. To rotate, edit `~/.loom/receiver-token` (or re-export `LOOM_RECEIVER_TOKEN` and reinstall) and reload the receiver.

**Shipper logs `shipped=0 skipped=60 failed=0`** — nothing to ship. All cursors are at EOF for every session. This is the steady state.

**`server_url: transport refused`** (from `loom install shipper`, `loom status`, or `shipper.log`) — `server_url` is not a confidential transport. Point it at the HTTPS terminator (see "Server setup" step 3), or set `allow_plaintext_transcripts_and_token` if you accept the exposure, then run `loom install shipper`.

**Shipper logs `class=policy`** — the receiver's URL redirected to one the shipper refuses, usually a terminator or proxy sending `https://` to `http://`. Fix the redirect, or point `server_url` at where it ends up.

**Shipper logs `x509:` or `certificate` errors** — the terminator's certificate doesn't chain to a CA this machine trusts, or doesn't match the `server_url` host. `curl https://<server>/healthz` shows the same failure.

**Shipper logs `shipped=0 skipped=0 failed=60`** — everything failed. Check `server_url` (is it reachable over its own scheme? `curl <server_url>/healthz` goes through the terminator; on the server, `curl http://127.0.0.1:8765/healthz` skips it and tells you which side is down), check auth, and check the receiver's log at `~/.loom/receiver.log`.

**`another shipper is running, skipping`** — the flock is held. Usually means the daemon is running and you tried `loom shipper once` against it. That's expected; the daemon already covers the workload.

**`launchctl print` says "Could not find service"** — the agent isn't loaded. Re-run `loom install <component>`, or check the relevant plist exists under `~/Library/LaunchAgents/` and is valid (`plutil -lint <path>`).

**Shipper runs but nothing appears on the server** — partial lines aren't shipped until the trailing `\n` arrives. If you're watching an active session, the last turn may lag the shipper by one tick. Confirm steady-state by reading the log a few ticks later.

**Shipper hasn't fired in hours despite `KeepAlive=true`** — check `launchctl print gui/$UID/com.loom.shipper`. `state = running` means the daemon is alive; if so, look at `~/.loom/transport/shipper.log` for `done captured=…` ticks. `state = not running` with `last exit code != 0` means the daemon is crash-looping; the log will show why.
