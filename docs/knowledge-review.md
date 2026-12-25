# Knowledge review commands

Four commands give another program what the TUI's knowledge view does: browse
the store, look at the evidence behind a candidate, and record a person's
decision on it.

```sh
loom knowledge list --scope loom --state candidate
loom knowledge show _candidates/truths/loom/loom-notify-state--20260426-100856.md
loom knowledge duplicates _candidates/tickets/loom/loom-alert-repeats--20260325-101500.md
loom knowledge review < request.json
```

The rules are the TUI's own (`docs/candidate-review.md`), in one implementation,
`internal/knowledge/review`. A person decides: the commands perform a decision
and never propose one, so a consumer calls `review` only for a choice someone
made on what `show` and `duplicates` printed. `list`, `show` and `duplicates`
write nothing.

They run on a machine that holds the store: `LOOM_KNOWLEDGE_ROOT`, else
`$LOOM_HOME/knowledge`, else `~/.loom/knowledge`. Filing also needs `tk` on
`PATH`, and reads tickets where the rest of loom does (README, "Where ticket
context comes from").

## Outcomes

Each command prints one JSON document, which is all of stdout.

| `state` | From | Meaning | Exit |
| --- | --- | --- | --- |
| `ok` | all | Answered, or done. | 0 |
| `empty` | `list` | The store was read in full and nothing matches. | 0 |
| `not_found` | all but `list` | The store holds no item at the ref. On a `review`, usually because someone else has already decided on it. | 1 |
| `unavailable` | all | The store, the item or tk could not be read. Nothing was written. | 1 |
| `refused` | `duplicates`, `review` | The request does not apply as things stand. Nothing was written. | 1 |
| `failed` | `review` | A write was attempted and did not land. Read the item again before retrying. | 1 |
| `partial` | `review` | The first of two writes landed and the second did not. See [Filing](#filing). | 1 |

`reason` is null when the state is `ok` or `empty`, and `{code, detail}`
otherwise. With exit status 1, stderr carries one line, which is `detail`. An
invocation or a request that is malformed prints no document, only the stderr
line.

| `code` | State | Meaning |
| --- | --- | --- |
| `store_missing` | `unavailable` | No store at the path. Never reported as an empty list. |
| `store_unreadable` | `unavailable` | The path cannot be opened, or is not a directory. |
| `item_unreadable` | `unavailable` | The ref is one of the `skipped` files below. |
| `tickets_unavailable` | `unavailable` | tk's store or server did not answer. |
| `not_found` | `not_found` | |
| `stale` | `refused` | The item is not at the revision given, or was moved away while the request was being applied. `item` says where it stands. |
| `busy` | `refused` | Another review held the store for 30 seconds. Send the request again. |
| `not_applicable` | `refused` | The action does not apply to an item of this type, state or status. |
| `destination_exists` | `refused` | The place the item would go is taken. |
| `scope_mismatch` | `refused` | `validate`: the candidate was filed under a scope other than the `scope:` it declares. Edit the declaration, or have the file moved. |
| `unsafe_id` | `refused` | `validate`: `id:` does not make a filename. Edit it. |
| `no_frontmatter` | `refused` | `edit`: the new body has no complete frontmatter block with an `id:`, so the item would be listed nowhere. `copy_to_universal`: the source has none. |
| `status_change` | `refused` | `edit`: the new body has another `status:`. |
| `no_change` | `refused` | `edit`: the new body is the current one. |
| `not_fileable` | `refused` | `duplicates`, `file`: the candidate has no title, or its `ticket_type:` is not `bug` or `feature`. Edit it. |
| `duplicates_changed` | `refused` | `file`: the check now has another answer, which `duplicates` carries. |
| `ticket_not_found` | `refused` | `file`: `ticket` names no ticket tk returned. |
| `write_failed` | `failed` | The store could not be written. |
| `ticket_write_failed` | `failed` | tk refused the ticket, or did not say what became of it. |
| `not_archived` | `partial` | `file`: the ticket is written, and the candidate still awaits review, or changed while tk ran and awaits it anew. |
| `candidate_not_removed` | `partial` | `validate`: the validated file is written, and the candidate is still there. Validating it again is `destination_exists`. |

## Items

`list` prints `items`, without their text. `--scope` and `--state` repeat, and
without them everything is listed: candidates, validated artifacts with the
deprecated ones last, rejected, then filed, each oldest first. There are no pages; a store with
a thousand rejected candidates prints about two megabytes, so a consumer that
wants a review queue asks for `--state candidate`. `show` prints one `item`, with
`body`, the whole file, frontmatter included.

| Field | Meaning |
| --- | --- |
| `ref` | The item's identity: its path within the store. Pass it back as printed. It is compared with what the store holds and never opened as a path. |
| `revision` | Hash of the file's bytes. It changes with any edit and with nothing else. |
| `id` | The frontmatter's `id:`. **Not unique**: two candidates for one fact share it. |
| `type`, `scope` | `truth`, `decision` or `ticket`, and the project, both from the directory. `universal` is the scope that is not a project. |
| `state` | Where the item sits: `candidate`, `validated`, `rejected` or `filed`. |
| `status` | What its frontmatter says, or `state` when it says nothing. In the validated tree `deprecated` is an artifact kept for old citations and no longer recommended. A rejected or filed item normally still says `candidate`. |
| `title`, `ticket_type` | From the frontmatter. `ticket_type` is null but on a ticket candidate. |
| `first_noticed` | Earliest date among its sources, `YYYY-MM-DD`; null when none is usable. |
| `modified_at` | The file's modification time on this host. |
| `evidence` | `{path, line, commit, note}` per entry. `path` is relative to the project's repository, and `line` a number or a range as written. |
| `sources` | `{session, project, date, role, note}` per entry that names more than a ticket. |
| `tickets` | The tickets its sources cite, `project/id`. They are citations and may no longer resolve. |
| `filed_as` | For a filed item, the ticket `log.md` records it on. Null when the entry is missing or its ticket was cut to fit the line, and for every other state. |
| `conflicts` | On a candidate: the validated artifacts its `contradicts:` names. |
| `contradicted_by` | On a validated artifact: the candidates naming it. |
| `contradicts_warnings` | On a candidate: entries that name no validated artifact, or are not an id. |

`conflicts` and `contradicted_by` entries are `{id, refs}`, with a ref for every
item carrying that id. A rejected or filed item's contradictions are not
resolved; its `contradicts:` is in the body, as is any field not listed here.

Null is not known, and nothing here is inferred. **A source names a session and
no agent**, while `loom session-report` needs both: find the pair in `loom
sessions`. The session may never have reached this host, and some sources hold a
shortened id or `n/a`. Who decided on an item is not recorded.

Titles, notes and bodies were written from transcripts and are printed as the
store holds them, unredacted and unescaped but for JSON:
`docs/transcript-trust-and-redaction.md`. A consumer that renders them treats
them as text.

### Partial reads

`complete` is false when something in the store could not be read as an item, and
`skipped` names each as `{path, code, detail}`: `unreadable` for a file or a whole
directory, `no_id` for a file with no complete frontmatter block or no `id:`. The
rest is answered all the same. Both are about the whole store whatever was asked
for, so while `complete` is false a warning that an id names no validated
artifact may be about one that was skipped. An unreadable `log.md` is listed too:
every `filed_as` is then null.

`_candidates/_archived/` and `_retired/` are not read and not mentioned. Neither
are files the store does not count as items: a name starting with `_`, a
`README.md`, anything but `.md`.

## Reviewing

`review` reads one request on stdin:

```json
{"action": "reject",
 "ref": "_candidates/truths/loom/loom-notify-state--20260426-100856.md",
 "revision": "cab6a9d4..."}
```

`revision` is the one the person was looking at. A field the action does not
take, an unknown field and anything after the object are refused.

| `action` | Applies to | Also takes | Effect |
| --- | --- | --- | --- |
| `validate` | a truth or decision candidate | | Moves it to the validated tree, its frontmatter cleaned (`p` in the TUI). |
| `reject` | any candidate | | Moves it to `_rejected/`, contents unchanged. |
| `restore` | any rejected item | | Moves it back to the candidates, contents unchanged. The TUI has no key for it. |
| `edit` | a candidate or a validated artifact | `body` | Replaces the whole file. `id:` and `scope:` may change, `status:` may not. |
| `copy_to_universal` | a validated truth in a project's scope | | Copies it to `truths/universal/`, linked to the original, which stays (`u`). |
| `file` | a ticket candidate | `check`, and `create` or `ticket` | [Filing](#filing). |

**`copy_to_universal` is half of the decision.** The copy still describes one
project. The person then rewrites it, as an `edit` of the ref in the response; a
consumer that offers the copy opens that edit next, as the TUI opens the editor
(`docs/knowledge-scopes.md`).

An item whose `status` is not `candidate` though its state is cannot be decided
on here or in the TUI, and `edit` does not change a status. The TUI's `e` does.

The response:

| Field | Meaning |
| --- | --- |
| `action`, `ref` | As requested. |
| `item` | `{ref, revision, state}`: where the item stands now, whether or not the review landed. A review that moves an item gives it a new ref, and only `validate`, `edit` and `copy_to_universal` a new revision. For a copy it is the copy. **Null does not by itself mean the item is gone**: see below. |
| `ticket` | `file` only: `{id, outcome}`, the ticket the candidate is on. Null when loom knows of none. |
| `record` | How the store recorded what landed. Null when nothing landed. |
| `duplicates` | The fresh check, on `duplicates_changed`. |

`item` is null in these cases and no others:

| `code` | What it says of the item |
| --- | --- |
| `busy`, `store_missing`, `store_unreadable` | Nothing. The store was not read, so keep the item and ask again. |
| `item_unreadable` | It is there and cannot be read. |
| `not_found` | It is gone from the ref, decided on or removed, or the ref never named an item. An item whose directory cannot be read answers the same: `show` of the ref is then `not_found` with `complete: false`. |
| `stale` | It is gone: moved or removed while the request was being applied. A `stale` item that is still there comes with its new revision. |
| any other, or an `ok` | Its file could not be read back once the action was over, normally because another writer had moved or removed it by then. `show` of the ref tells: `not_found` when it is gone. |

Every other answer carries the item, `tickets_unavailable` included.

`record` is `{committed, commit_error, pushed, push_error}`. **The decision
stands whatever `record` says**: files have moved, and the state is `ok`.
`committed: false` means no commit holds it, or that `log.md` could not take its
entry, which is as much of the record. `pushed: false` with `committed: true` is
normally healed by the next write's push. Do not send the request again for
either; `~/.loom/knowledge-git.log` has the whole failure
(`docs/knowledge-store-writes.md`).

### Two reviewers

The item is read again as the action writes it, and anything but the given
revision is refused as `stale`. The TUI makes the same check against what it
loaded. On `stale`, show the item again before asking again: do not resend with
the new revision.

One lock per store covers each check and the write that follows it, across every
loom process. `review` waits up to 30 seconds for it and holds it until its commit
is pushed. The TUI's promote, reject and copy do not wait, and tell the person to
try again; its filings and edits wait as `review` does. The TUI lets go of the
lock before it commits, and a second lock, on the commit itself, keeps those
commits and `review`'s from failing each other
(`docs/knowledge-store-writes.md`). Both locks die with their process.

No lock is held while a person has an editor open in the TUI. The editor works on
a draft, and its save is held to the revision the draft was made from like any
other decision (`docs/candidate-review.md`). `loom knowledge write` does not take
the review lock; the revision check still sees what it wrote.

A lost response is safe to follow with the same request. If the first one landed,
nothing is written again, and the answer is `not_found` for an item that moved,
`stale` for an edit and `destination_exists` for a copy.

## Filing

1. **Check.** `loom knowledge duplicates <ref>` ranks the candidate's title
   against every ticket in its scope's tk namespace, done and closed included.
   Its document has `ref`, `revision` and `duplicates`:

   | Field | Meaning |
   | --- | --- |
   | `check` | Token for this answer: the candidate's revision, the matches, `incomplete` and `filed_as`. |
   | `matches` | Up to five of `{id, status, title}`, closest first. The ranking counts shared words, so a match is a lead and not a finding. |
   | `incomplete` | What tk could not read, or null. A duplicate may be missing, and so may an earlier filing of this candidate. |
   | `filed_as` | The ticket this candidate already became, when an earlier filing was not finished. |

2. **Choose.** A person sees all of it, including `incomplete`, and either files a
   new ticket or names one to add the evidence to. The ticket need not be among
   the matches, and may be any project's.

3. **File.** With the check's `revision` and `check`, and one of `"create": true`
   and `"ticket": "<project/id>"`:

   ```json
   {"action": "file",
    "ref": "_candidates/tickets/loom/loom-alert-repeats--20260325-101500.md",
    "revision": "5d0f...", "check": "91ab...", "ticket": "loom/notify-dup-3f21"}
   ```

   The check is run again. Another answer is `duplicates_changed`, with the fresh
   one in `duplicates`: show it and ask again. Otherwise tk is written, then the
   candidate moves to `_candidates/_filed/tickets/<scope>/` with an entry in
   `log.md`. `ticket.outcome` is `created` or `noted`.

### When a filing does not finish

tk and the store are two systems, so a filing can stop between them.

- **`partial`, `not_archived`**: `ticket` names the ticket, which exists, and
  `item` is still the candidate. Show the ticket and offer to finish. When
  `item.revision` is not the one sent, see
  [below](#when-the-candidate-changed-meanwhile).
- **`failed`, `ticket_write_failed`**: tk may or may not have written it. That
  includes a tk that did not answer in 30 seconds, which is given up on.
- **No response**: the process was killed, or the caller stopped waiting.

In each case send the same request again. The text of a filed ticket opens with a
line naming the candidate's file, and so does a note's, under a first line that
gives the candidate's title:

```
Sources: loom ticket candidate `loom-alert-repeats` (`loom/loom-alert-repeats--20260325-101500.md`), from session(s):
```

Before it writes to tk, `file` looks for that line in every ticket's description
and notes. When it is there, tk is not written, whichever choice the request
makes and whatever its `check` says; the archive is finished and `ticket` names
the ticket with `outcome: already_filed`. The TUI recovers the same way.

This rests on three things. The line has to be there: when someone deletes it from
the ticket before the filing is finished, a request made on a check that named the
ticket is refused as `duplicates_changed`, but the fresh check no longer names it,
and a `create` made on that one is a second ticket. tk
has to be read in full: while `incomplete` is not null, an earlier filing could be
in what was skipped. And the first write has to be over: when tk was given up on,
or loom was killed while it ran, the ticket can still be on its way, so wait a
moment and run `duplicates` before sending the request again. A filing from a loom older than this contract left a line
without the filename, and is only found by its title among the matches.

When the retry answers `not_found`, the first request finished after all: the
item is under `_candidates/_filed/tickets/<scope>/` with the same filename, and
its `filed_as` names the ticket.

#### When the candidate changed meanwhile

`file` reads the candidate again between the ticket and the archive. One that
another writer changed while tk ran is left where it is, since nobody has reviewed
what it now says. The answer is `partial` with `not_archived`, `ticket` names the
ticket, which holds the text that was reviewed, and `item` has the new revision, or
is null when the file is gone.

The same request is now `stale`. Show the item again and run `duplicates`, whose
`filed_as` names the ticket. If the person files it, with either choice, the new
version is archived as `already_filed` and **tk is not written, so the ticket keeps
the earlier text**: what the change added has to be put on the ticket through tk.
The same holds for a candidate edited after any other filing that did not finish.

## Not supported

- **Skip.** Leaving a candidate for later changes nothing in the store. It is the
  consumer's to keep.
- **Undoing a validation or a filing.** `restore` reverses a rejection only.
- **Deprecating or retiring** a validated artifact, and restoring an archived or a
  retired one. Each is a decision with a reason that the store's `SCHEMA.md` has a
  person write.
- **Deleting** anything, creating a candidate, or moving one to another scope.
- **Copying a decision** to `universal`.
- **Editing** a rejected or filed item. Restore a rejected one first.
- **Several decisions in one request.**

## Example

A filing whose archive failed, exit status 1:

```json
{
  "state": "partial",
  "reason": {
    "code": "not_archived",
    "detail": "filed loom/alert-repeats-41c2, but the candidate was not archived: renameat _candidates/tickets/loom/loom-alert-repeats--2026…"
  },
  "action": "file",
  "ref": "_candidates/tickets/loom/loom-alert-repeats--20260325-101500.md",
  "item": {
    "ref": "_candidates/tickets/loom/loom-alert-repeats--20260325-101500.md",
    "revision": "5d0f...",
    "state": "candidate"
  },
  "ticket": {"id": "loom/alert-repeats-41c2", "outcome": "created"},
  "record": null,
  "duplicates": null
}
```

The same request again, exit status 0:

```json
{
  "state": "ok",
  "reason": null,
  "action": "file",
  "ref": "_candidates/tickets/loom/loom-alert-repeats--20260325-101500.md",
  "item": {
    "ref": "_candidates/_filed/tickets/loom/loom-alert-repeats--20260325-101500.md",
    "revision": "5d0f...",
    "state": "filed"
  },
  "ticket": {"id": "loom/alert-repeats-41c2", "outcome": "already_filed"},
  "record": {"committed": true, "commit_error": null, "pushed": true, "push_error": null},
  "duplicates": null
}
```
