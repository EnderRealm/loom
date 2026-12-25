# Candidate review

A candidate is an unreviewed artifact under `_candidates/` in the knowledge
store. The TUI's knowledge view lists the candidates beside the validated
artifacts, and a person decides on each one. Nothing in loom writes
candidates: the view reviews whatever is there, by whoever put it there.

The same decisions can be taken from another program through `loom knowledge
list`, `show`, `duplicates` and `review`, whose contract is
[Knowledge review commands](knowledge-review.md). The rules below have one
implementation, `internal/knowledge/review`, and hold for both.

A candidate's directory names its type:

- **`truths/<scope>/`** and **`decisions/<scope>/`**: `p` promotes it into the
  validated `truths/<scope>/` or `decisions/<scope>/`, which `loom relevant`
  reads.
- **`tickets/<scope>/`**: a defect or improvement. `p` files it into tk, as
  below. Its frontmatter carries `ticket_type: bug | feature`.

`x` rejects any of them into `_candidates/_rejected/<type>/<scope>/`. The review
command's `restore` moves one back, and `log.md` records both.

A decision is refused when the item's file is no longer the one the person was
shown, and one lock per store keeps two reviews from acting at once.

`e` opens `$VISUAL`, else `$EDITOR`, on a draft of the selected item in
`~/.loom/drafts/`, and saves it to the store when the editor exits. The store's
file is not touched before that and no lock is held, so another review can land
meanwhile. The save is then refused, the other version stands, and the status
line names the draft, which keeps what was typed; press `e` again and carry it
over by hand. The draft is kept in the same way when the editor exits non-zero or
the store refuses the save, and removed otherwise. Quitting without saving changes
nothing. The rewrite after `u` is the same edit. The editor has to stay in the
foreground until the person is done, since its exit is what saves: one that
returns at once leaves the text in `~/.loom/drafts/`.

## A person decides

Neither promotion nor filing happens without a keypress, or a choice a person
made in the program calling the review command. The store's own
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
   ticket instead. When an earlier filing already wrote the ticket, the one row
   finishes its archive. `esc` cancels and leaves the candidate in place.
3. **File, then archive.** The check runs again first. When its answer is no
   longer the one the person chose from, nothing is filed and they check again.
   - New: `tk --project=<scope> create -t <ticket_type> -d <text> -- <title>`,
     which lands in `backlog`.
   - Note: `tk --project=<namespace> add-note -- <id> <text>`.

   The text opens with a line that names the candidate's file and lists the
   source sessions, the filed ticket's only link back to the evidence. The
   candidate's body and its evidence paths follow. In a note, a line giving the
   candidate's title comes first. tk
   runs as argv, never through a shell. The candidate then moves to
   `_candidates/_filed/tickets/<scope>/` and `log.md` gains
   `## [date] file|note <id> | <scope> | ticket candidate <filename> → <ticket-id>`,
   committed together the way a reject is.

tk is written before the store, and the two cannot be one unit. A tk refusal
leaves the candidate untouched. A tk write whose archive then fails leaves the
candidate listed with the ticket already filed, and the status line names the
ticket. The next attempt finds that ticket by the line naming the candidate's
file and only finishes the archive: no second ticket, and no note. A candidate
that another writer changed while tk ran is not archived either: the new version
stays listed for review, and finishing it leaves the ticket with the earlier text.
What this rests on is in [Knowledge review commands](knowledge-review.md#when-a-filing-does-not-finish).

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

The TUI lists only the first three trees (`Load` in
`internal/knowledge/knowledge.go`); `loom knowledge list` also lists `_rejected/`
and `_filed/`. A candidate moved to `_archived/` leaves the
review list and keeps its contents; moving it back lists it again.

There is no `tickets/` validated tree: a ticket's validated home is tk.
