# Writing the knowledge store

Every write to `~/.loom/knowledge` goes through one entry point, and that entry
point commits what it wrote and pushes the commit. Committing is a property of
the entry point, not of the caller: a new writer carries no git code and cannot
forget one.

The store is its own git repo, and its history is the audit trail of what was
proposed and what a human then decided about it. A writer that leaves
its files as working-tree state pushes the store further from that history — the
state that put ~550 uncommitted candidates in the live store.

## The entry point

`internal/knowledge/store`:

```go
warn, err := store.Apply("promote truth loom/loom-notify-state", func(tx *store.Tx) error {
    if err := tx.WriteFile(dest, body); err != nil {
        return err
    }
    return tx.Remove(src)
})
```

`Apply` runs the closure, commits every path the closure touched as one record
with `message` as its subject, and pushes that commit to the branch's upstream.

- `warn` is the zero `store.Warn` when the record landed and was published. Its
  two fields are separate states, not one: `NotCommitted` means nothing records
  the work, `NotPushed` that the commit landed and is local only — which the
  next unit of work's push heals when the failure was transient, since a push
  carries every commit before it.
  Both are short reasons for a one-line status bar; the whole failure is in
  `~/.loom/knowledge-git.log`. `Apply` sets at most one of them, but the pair is
  not exclusive: a caller that composes its own record reason — a review
  action, when its closure failed after the file had moved — sets `NotCommitted` beside the `NotPushed` the store returned. Check
  the two independently rather than as an either/or.
- `err` is the closure's error verbatim, likewise logged in full first — or the
  store's own when the root could not be opened, in which case the closure never
  ran.
- The commit happens **even when the closure failed**: the writes that landed
  before the failure are on disk either way. Nothing touched means no commit,
  and neither does a pathspec that turns out to hold no change — a declared path
  that did not change is not a failed record.

The push is the gesture's, immediately after its commit, because the store's
history is the only copy of a human's promote and reject decisions, so the
window between a commit and its publication is the store's real exposure. A failed push never
rolls the commit back: the local record is correct and complete, and the next
unit of work's push is this one's retry, so there is no retry machinery. That
holds for a transient failure. A push rejected as non-fast-forward — the
likeliest steady-state failure for a store shared across machines — is rejected
identically on every later gesture, and the store stays unpublished until a human
pulls or rebases; nothing here pulls on their behalf. A store with no remote, no
upstream for the branch, or a detached HEAD degrades with a stated reason rather
than an error, the way a store that is not a repo does. Every git call is bounded
on its own, and a unit of work is the sum of the several it makes — that bound is
what keeps an unattended writer from wedging on a child blocked with nobody there
to answer it.

One commit and its push run at a time per store, across every loom process: they
hold an `flock` on the store's `.git`. git answers two commits at once by failing
one of them, and since commits are path-scoped no later one would pick up what the
loser wrote. A commit waits up to two minutes for the one ahead, then is tried
regardless, with a line in `~/.loom/knowledge-git.log`. A `git` command a person
runs in the store does not take the lock and can still collide.

The TUI's gestures stay responsive because their commit runs off the update loop
as a `tea.Cmd`, so neither the wait nor the sum is paid on a frame.

`Apply` writes the store at `knowledge.Root()`. `ApplyIn(root, message, fn)` is
the same against a named root, for the caller that has already resolved it. The
root travels with the unit of work, so the containment check, the writes and the
commit are all held against the same store.

`ApplyDeferred(root, message, fn)` is `ApplyIn` with the commit handed back
rather than run: the writes have landed when it returns, and the record does not
exist until the returned `Commit` is called. A dropped `Commit` skips the record
silently — nothing catches it, `go vet` included — so this is for the caller that
must not block where `ApplyIn` commits, which today is the TUI's gestures. They
reach it through the actions in `internal/knowledge/review`, which defer for both
their callers: `loom knowledge review` runs the `Commit` at once. A writer that
can block uses `Apply` or `ApplyIn`.

`Tx` is the whole write vocabulary:

| Op | Effect |
| --- | --- |
| `WriteFile(path, body)` | Writes a file, creating parent directories |
| `Remove(path)` | Deletes a file |
| `Rename(from, to)` | Moves a file, creating the destination's directories; records both sides |
| `Append(path, text)` | Appends to an **existing** file — never creates one, so a wrong root cannot scatter a `log.md` |
| `Touch(path)` | Declares a path mutated outside the Tx, by another process, so it is committed; writes nothing itself |
| `ReadFile(path)` | Reads a file under the same checks, for a unit of work that writes back what it read; records nothing |
| `Droppable(path)` | Marks a recorded path whose record lives elsewhere: an ignored one leaves the pathspec instead of sinking the commit |

Every op is performed through an open handle on the store directory
(`os.Root`), so a path that leaves the store is refused by the syscall rather
than by a check on the pathname: a directory component swapped for a symlink out
of the store between a check and the write it guards would defeat any check made
on the name alone. A path that is lexically outside the store, and any path with
a `.git` component — the repository is the store's history, not its content, and
`os.Root` knows nothing about it — are refused by name first, so the caller gets
a reason it can read.

A path is also refused when any existing component of it is a symlink. That is
what makes the `.git` rule hold rather than merely read well: an in-store
`alias -> .git`, or a file that is itself a link to `.git/config`, reaches the
repository through a name with no `.git` in it, and the open root permits those
because their targets stay inside the root. Every symlink is refused rather than
the ones aimed at `.git`, which closes it by construction instead of by
enumerating targets — and costs nothing, since git records a symlink as a
symlink, so a write through one lands outside the tree git tracks and the commit
would record something git never had. `Touch` additionally refuses a directory:
it is the only op that records without writing, and a directory in the pathspec
would stage everything dirty beneath it.

A hard link is the same hazard without a link in the name: an in-store file
hard-linked to `.git/config` has no `.git` component and no symlink component,
so neither check above sees it, and a write through it rewrites the repository.
`WriteFile`, `Append` and `Touch` therefore refuse an existing regular file
whose link count is above 1 before they change it — `WriteFile` and `Append`
read the count from the handle they opened, so the inode checked is the inode
written, and `WriteFile` truncates only after the check. This costs nothing
real: git never creates a hard link in a working tree, so a legitimate store
file always has one link. `Remove` and `Rename` act on the name, not the inode,
and write through nothing, so they do not take the check — removing the link is
how it is cleared.

Both sides of a `Rename` go through every one of these checks.

Refusal is per op, not a pass over the whole unit of work: a closure whose second
write is refused has already made its first, and that first write is committed,
as it is for any other failure part-way through. A root that cannot be opened —
absent, or not a directory — fails the whole `Apply`: a store is a git repo
with a `SCHEMA.md` and a `log.md` that no writer here produces, so a missing one
is a misconfiguration to report rather than a tree to create.

A write to the knowledge store staying in the knowledge store is a store rule
like any other, and it has to hold against `loom knowledge write`, whose plan is
a string a non-Go writer composed.

The rest of the store's rules live behind `Apply` too, and nowhere else: the
commit is path-scoped so the routinely dirty working tree is left alone, a root
that is not a repo or is merely inside one degrades with its own reason rather
than relaying a git failure, a failed commit unstages what it staged, and the
record text is flattened and bounded before it reaches a commit subject or the
log.

## Adding a writer in Go

Call `store.Apply` — or `store.ApplyIn` when you resolve the store root
yourself. That is the whole of it: see `addKnowledgeScopes` in
`cmd/loom/cmd/knowledge.go`, which contains no git.

`ApplyDeferred` is not a third option to weigh. It is for a writer that cannot
block where the commit runs — the TUI's gestures, whose commit would otherwise
freeze a frame — and it moves the record's timing onto that writer, which is a
way to lose the record rather than a convenience.

## Adding a writer in another language

A writer that records a person's decision on a candidate uses `loom knowledge
review` ([Knowledge review commands](knowledge-review.md)), which holds the review
rules. A plan checks none of them.

Pipe a plan to `loom knowledge write`; the writer needs no git of its own. Build
paths from the store root as the binary resolves it (`LOOM_KNOWLEDGE_ROOT`, else
`$LOOM_HOME/knowledge`, else `~/.loom/knowledge`): a path under any other store
is refused.

## The plan contract

`loom knowledge write` reads one JSON plan on stdin:

```json
{"message": "add truth loom/notify-state",
 "changes": [
   {"op": "write",  "path": "...", "body": "..."},
   {"op": "append", "path": "...", "text": "..."},
   {"op": "remove", "path": "..."},
   {"op": "rename", "from": "...", "to": "...", "droppable": true},
   {"op": "touch",  "path": "..."}
 ]}
```

- `droppable` applies to `rename`'s destination; it is the only op that takes it,
  and a plan that sets it on any other is refused rather than quietly losing the
  declaration.
- Each op takes only the fields shown for it above. A change that sets any other
  — `text` on a write, `body` on an append, a payload on a remove or touch,
  `path`, `body` or `text` on a rename — is refused by name
  (`changes[0]: write does not take text`): applied, a mis-keyed write would
  truncate the file and commit that as deliberate, and a mis-keyed append would
  report success having appended nothing. "Sets" means non-empty, the same test
  the required fields take.
- A key outside the shape above — on the plan or on a change, `content` as much
  as `txt` — is a parse error naming it (`parse plan: json: unknown field
  "content"`), not a key the decoder drops, for the same reason. So is anything
  after the plan's closing brace.
- Unknown op, missing required field, or unparseable JSON: exit non-zero with the
  reason on stderr, nothing written. The plan is validated whole before anything
  is applied.
- A path that does not land inside the store, that names the store's own `.git`,
  that is reached through a symlink, or — for a write, append or touch — that is
  a hard-linked file, is refused by the store rather than by
  the plan's own validation, so every op and both sides of a rename are covered.
  That refusal is per change:
  a plan whose second change is refused has already applied and committed its
  first, and exits non-zero with the reason.
- On success: `{"warn": "<reason or empty>", "push_warn": "<reason or empty>"}`
  on stdout, exit 0. A failed commit is a warning, not a failure, since the
  writes landed; a commit that landed but was not pushed is `push_warn`, since
  the record exists and the next write publishes it.
- A failed write exits non-zero with the reason on stderr, and still prints the
  warn line for the changes that landed before it.

## Decision: a subcommand, not a documented duplicate convention

The alternative was to let writers outside Go write the store directly and
document the convention — the rules of a path-scoped commit — for each one to
re-implement. The store had that once, and two implementations of the same rules
drifted apart.

The subcommand gives one implementation. The store's rules live in the repo that
owns the store, in the language its loader and its TUI are already written in,
and there is exactly one place where "and commit" has to be right. A convention
would need the same care in every writer that ever appears, and a writer that
skipped it would look identical to one that did not until someone read the
store's history.

The cost accepted: such a writer needs the loom binary present, and fails
without it. A fallback that wrote uncommitted files would be the second writer
this removes.
