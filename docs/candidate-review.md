# Candidate review

A candidate is an unreviewed artifact under `_candidates/` in the knowledge
store. The TUI's knowledge view lists the candidates beside the validated
artifacts, and a person decides on each one. Nothing in loom writes
candidates: the view reviews whatever is there, by whoever put it there.

A candidate's directory names its type:

- **`truths/<scope>/`** and **`decisions/<scope>/`**: `p` promotes it into the
  validated `truths/<scope>/` or `decisions/<scope>/`, which `loom relevant`
  reads.
- **`tickets/<scope>/`**: a defect or improvement. `p` files it into tk, as
  below. Its frontmatter carries `ticket_type: bug | feature`.

`x` rejects any of them into `_candidates/_rejected/<type>/<scope>/`.

## A person decides

Neither promotion nor filing happens without a keypress. The store's own
contract (`SCHEMA.md`, Lifecycle) puts a person between a candidate and anything
durable. A ticket reaches further than a truth: the tk central store is a git
repo that replicates to every machine, so a ticket filed wrongly is in
everyone's backlog.

## Review: filing a ticket candidate

`p` on a ticket candidate files it rather than promoting it, in three steps.

1. **Duplicate check.** The project's standing rule is to search for a
   duplicate before filing a bug and add context to it instead. The candidate's
   title is ranked against every ticket in its scope's tk namespace — done and
   closed included, so a defect already fixed or already refused is seen — with
   the same `ticket.Search` ranking `tk search` prints, read through the library
   because `tk search` has no structured output. In tk's hosted mode the tickets
   come from the tk server (README, "Where ticket context comes from"). The top
   five are shown. A
   check that cannot run opens nothing; a tk read that skipped files says so in
   the chooser rather than presenting a partial check as a complete one.
2. **Choose.** Row 0 files a new ticket; each match row adds a note to that
   ticket instead. `esc` cancels and leaves the candidate in place.
3. **File, then archive.**
   - New: `tk --project=<scope> create -t <ticket_type> -d <text> -- <title>`,
     which lands in `backlog`.
   - Note: `tk --project=<namespace> add-note -- <id> <text>`.

   The text is the candidate's body, its evidence paths, and a closing list of
   the source sessions — the filed ticket's only link back to the evidence. tk
   runs as argv, never through a shell. The candidate then moves to
   `_candidates/_filed/tickets/<scope>/` and `log.md` gains
   `## [date] file|note <id> | <scope> | ticket candidate <filename> → <ticket-id>`,
   committed together the way a reject is.

tk is written before the store, and the two cannot be one unit. A tk refusal
leaves the candidate untouched. A tk write whose archive then fails leaves the
candidate listed with the ticket already filed; the status line names the
ticket, and the next attempt's duplicate check offers it, so it becomes a note
rather than a second ticket.

## Layout

```
_candidates/
  truths/<scope>/           # awaiting review
  decisions/<scope>/
  tickets/<scope>/
  _rejected/<type>/<scope>/ # judged wrong
  _filed/tickets/<scope>/   # filed into tk, or noted onto a ticket
  _archived/<type>/<scope>/ # set aside unreviewed
```

Only the first three trees are listed (`Load` in
`internal/knowledge/knowledge.go`). A candidate moved to `_archived/` leaves the
review list and keeps its contents; moving it back lists it again.

There is no `tickets/` validated tree: a ticket's validated home is tk.
