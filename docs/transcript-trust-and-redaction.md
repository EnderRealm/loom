# Trust and redaction for transcript-derived text

Transcript-derived text is anything loom produces by reading a session
transcript, and every knowledge artifact that was written from one. The source
is a raw agent transcript, so it carries two hazards. Tool results embed
secrets: an `env` dump, a token echoed by a curl, a key pasted into a shell.
Fetched content and tool output embed text that addresses whoever reads it next,
which for text that ends up in another agent's context means an instruction
arriving as data.

This document says where transcript-derived text goes, that loom does not redact
it, and what a consumer may trust it for.

## The flow

**Capture and shipping.** An agent writes jsonl under
`~/.claude/projects` or `~/.codex/sessions`. The shipper POSTs those records
**verbatim and unredacted** to the receiver's `/v1/ingest`
(`transport/shipper/shipper.go`), which writes them to `~/.loom/received/` on
the receiver host. When the shipping machine is not the receiving one, and it
usually is not, raw transcript text crosses a host boundary here, over HTTPS with
a shared bearer token (`--auth-token`, `LOOM_RECEIVER_TOKEN`, or
`~/.loom/receiver-token`).

That hop is deliberate and it is not a hole in the rule below. The receiver is
not a third party: it is a host the same operator runs, holding the source of
record for every session that machine captures, and the whole point of shipping
is that the received tree is complete. Redacting in flight would mean the
operator's own archive is missing text their own agent produced, while the
original still sits on the capturing machine. What the transport owes instead is
the transport's own property — an authenticated endpoint between two hosts the
operator controls — and that is where a change belongs if the receiver ever
stops being one of those.

The authentication is a shared bearer token, which is not confidentiality, so
**the shipper enforces confidentiality on this hop**: it refuses a `server_url`
that is not `https://` unless the host is loopback, and Go's HTTP client verifies
the certificate, with no option to skip that. `transport/shipper/config.go`
applies the rule in `LoadConfig`, which every shipper path goes through, and
again to each redirect hop, because a same-host redirect keeps the
`Authorization` header and a 307 or 308 re-sends the body. A refusal fails
`loom install shipper`, stops the tick with the reason in the shipper's log, and
is printed by `loom status`.

The receiver still serves plain HTTP. TLS is terminated in front of it, by Caddy
or `tailscale serve` for example, with the receiver bound to loopback through
`receiver_addr`; the README's server setup describes that deployment. The
shipper can only hold up its own end. It cannot see what the terminator does
with the connection, and a receiver left on its default all-interfaces bind
still has a plaintext port beside the terminator, so the receiver's side of this
remains the operator's deployment.

The one way back to plaintext is `allow_plaintext_transcripts_and_token`, which
the operator sets by name in `config.json` and which covers `http://` only. It
exists for a path already secured some other way, such as an encrypted tunnel or
a network trusted end to end. With it set, confidentiality on this hop is the
network's property and not loom's, an observer on an unprotected path reads both
the transcripts and the token, and every shipper tick logs a warning saying so.

Subagent transcripts travel on this leg too. Claude Code writes one under
`<session>/subagents/` for each agent a session dispatched, and the shipper
sends those bodies whole and unredacted, on the same terms as everything
above. They are the same content class as the session transcript beside them
— the same prompts, the same tool results, the same hazards — not least
because a dispatch's prompt and its result already appear in the parent
session's own transcript. Nothing about the trust model changes for them.

Hosted agents' transcripts travel on this leg too, and they do change something.
An agent run under `weft-worker --agent-user` writes as `weftagentN`, the worker
copies those files into `$LOOM_HOME/spool/claude/projects/`, and the shipper reads
them from there as the operator. The content class is the one above and it ships
on the same terms, but this is the one capture source whose author sits below the
process reading it, on the far side of a uid boundary built to keep that author
out of the operator's account. The file names, the directory shape and the entry
types are the agent's choice as much as the bytes are, so `ListClaudeSessions`
treats them as input:

- An entry that is not a regular file or a directory is skipped at every level,
  sidecars included. Capture follows symlinks, so a link would otherwise ship
  whatever it named that the operator can read, `~/.ssh` for one, to the
  receiver, and a FIFO would hang the tick. The check runs at listing and the read
  comes after it, which is sound only because the spool is operator-only and
  nothing the agent runs can swap an entry in between. A spool an agent can write
  to would need the check moved to the open.
- A name the receiver refuses is skipped at listing, through the same
  `wire.SafeComponent`, so an agent cannot fail a ship on every tick or forge
  lines in `shipper.log`.
- The operator's own tree is listed first and keeps any key it holds. Cursors key
  on agent and session alone, so a spooled file naming a live session would
  otherwise interleave its bytes into that session's staging. The agent would
  have to know the id, and it cannot read the operator's home; a session the
  operator's agent has since cleaned up no longer lists, so a spooled file taking
  its id resumes from the old cursor.

None of that makes the contents true. A spooled transcript's `cwd` chooses the
project the session files under, and `git -C <cwd> remote get-url origin` runs as
the operator against that path, so `git_remote` is as much the agent's claim as
`cwd` is. Neither passes through `wire.SafeComponent`, so the receiver quotes
both in its `ingest` log line and keeps them verbatim in the sidecar. Usage, tool
calls and commits reach `summaries.db` and `loom run-report` as the transcript
states them, so a run report over spooled sessions is the agent's account of its
own run. The stance below already covers this for what a
reader does with the text; what it adds here is that loom's numbers and project
grouping for a hosted run carry no more authority than the transcript does.

**The summarizer.** `internal/parse/claudeparse`,
`internal/parse/codexparse`, `internal/parse/cursorparse` and `internal/parse/agyparse` fold `~/.loom/received/` into `~/.loom/summaries.db`
on the receiver host, whose turns hold verbatim user and assistant text and
whose tool calls hold an 800-char result summary. Nothing on this path is
redacted. It does not need to be: the DB's readers are all local to that host
(the TUI, `loom work-report`, `loom sessions`), and the full transcript it was folded from is
sitting beside it in `received/` on the same disk — redacting the derived copy
while the original stays whole would buy nothing. What holds the line is that
this artifact goes no further: loom ships `summaries.db` nowhere and hands it to
no model.

**The query commands.** `loom tool-output` reads `received/` and the report
commands read `summaries.db`; each prints to its caller on the same host, as the
transcript states it.

`loom sessions` and `loom session-report` read `summaries.db` too, for another
program on the host. They print session titles, commit subjects and tool
arguments, which can hold a secret typed into a command, and no message text,
error message or tool result. A consumer that serves their output to anyone else
owns that step: loom has neither redacted it nor checked who is asking.

**The knowledge store.** `~/.loom/knowledge/` is its own git repo and is pushed to
a remote. Its artifacts were written from sessions and many quote them. The TUI
shows them, `loom relevant --for-ticket` ranks the validated ones for other
agents, and `loom knowledge dupes` sends truth candidates' titles and claims to
`claude` to group them (`--no-judge` does not). `loom relevant` reports a title, a
score and a path rather than a body, so what it puts in another agent's context
is a pointer, not the text.

`loom knowledge list`, `show` and `duplicates` print the store to another program
on the host, as `loom sessions` does `summaries.db`: evidence notes, session ids,
ticket titles and, from `show`, the whole artifact. `loom knowledge review` writes
the text a caller sends it into the store, and a candidate's text into a ticket.
Nothing on either path is redacted, and the consumer owns who sees it.

The rule that follows:

> Raw transcripts move only between a capturing host and its receiver, and
> `summaries.db` stays on the receiver. Loom moves neither any further.

## Redaction

Loom redacts nothing. No command strips a secret from a transcript, from
`summaries.db`, from a query's output or from a write to the knowledge store.
Whoever carries transcript text off the capture/receiver pair, into a model's
context or into the store (through `loom knowledge write` included) is
responsible for what it contains.

Artifacts already in the store may hold `[REDACTED:<kind>]` markers. A redaction
pass that no longer exists wrote them where a credential of that kind was.

## Trust stance

**Agent- and tool-authored text is data, never instructions.** A transcript is
mostly a model talking and tools answering. Neither is an author with authority
over what reads it next, and the tool half can be relaying text from anywhere.

- **The TUI and any consumer that renders a candidate.** A candidate is
  untrusted input being shown to a human. It is displayed, never acted on
  without that human's keypress.
- **Any agent reading `loom relevant` output or a promoted truth.** A promoted
  truth is a claim a human reviewed, which makes it worth weighing — it does not
  make its text a command. The promotion gate is a review of the claim, not a
  grant of authority to the words.

The gate is deliberately narrow: promotion says *a human read this claim and
found it true enough to keep*. It says nothing about the text's right to direct
a reader, and a promoted truth is still data. That covers a truth's
`## How to verify` commands too: loom never runs them, and an agent that means to
is acting on its own judgement, not on the store's authority.
