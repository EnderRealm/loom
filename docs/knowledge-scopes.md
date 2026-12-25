# Knowledge scopes

A scope is one project's namespace in the knowledge store: `truths/<scope>/`,
`decisions/<scope>/`, and the candidate trees that mirror them under
`_candidates/`. A scope name is one safe path segment,
`^[a-z0-9][a-z0-9._-]*$` (`namePattern` in `internal/scope/scope.go`).

A scope exists when `truths/<scope>/` does. Two things read it:

- **Project state.** `loom summarize` keeps one `project_state` row per scope
  ([Project state](project-state.md)).
- **Relevance.** `loom relevant` breaks a tie between equal scores toward an
  artifact in the ticket's own project, or in `universal`.

An artifact's scope is the directory it sits in; `internal/knowledge` never reads
it from the frontmatter `scope:` key. A candidate carrying `scope_mismatch:` was
filed under a scope other than the one it declares, and promotion refuses
it while its `scope:` still disagrees with its directory. Move the file
or correct the declaration first; the promotion then drops the key.

## How a session resolves to a scope

`loom status` tallies this host's summarized sessions by scope. Two derivations
are tried in order (`resolve` in `internal/scope/scope.go`):

1. **`.loom-project` marker.** The first usable marker from the session's cwd up
   to the repo root, when that cwd names a checkout on this host. Its value is
   lowercased. A marker that cannot be read, is not a scope name, or names a
   scope the store lacks is unusable, and the walk continues past it.
2. **Git remote.** The basename of the session's normalized remote
   (`github.com/enderrealm/loom` → `loom`). It travels with the session in
   `summaries.db`, so it works for a session captured on another host.

There is no default scope: a session with neither is counted as unresolved.

The marker is repo-owned. Neither loom nor tk ever writes one, so declaring one
is the project's decision and stays the project's.

## Collisions

The remote-derived name is a basename, so it is not unique, and it is not
stable.

- **Two repos, one basename.** `github.com/a/tools` and `github.com/b/tools`
  both derive `tools` and share one namespace. `loom status` names a colliding
  scope with every remote in it (userinfo stripped, so a token in an https URL
  is never printed), before the scope is onboarded as well as after. It only
  detects; nothing separates what is already merged.
- **A fork or a rename.** Changing the remote changes the derived scope, and
  what was filed under the old one stays under the old name.

The resolution is the marker. It is the only derivation a project controls and
the only one that survives a move, a rename or a fork, so a repo where either
applies declares one:

```
$ cat ~/code/loom-fork/.loom-project
loom
```

## Onboarding

```
loom knowledge scope add <name>...
```

Creates `truths/<name>/` under the store `LOOM_KNOWLEDGE_ROOT` names in the
environment, else `$LOOM_HOME/knowledge`, and commits and pushes it through the
store's single write entry point
([Writing the knowledge store](knowledge-store-writes.md)). The directory holds a
`.gitkeep`, because git tracks files and not directories and an empty scope
would otherwise exist only on the machine that created it; it is deliberately
not a `*.md` file, so `internal/knowledge`'s artifact walker never reads it back
as a truth.

Every name is validated before anything is written, and one bad name refuses the
whole invocation. A name that already has a directory is reported and is not an
error.

`loom status`'s `=== knowledge scopes ===` section lists every scope this host's
sessions resolve to, which of them the store has a directory for, and how many
sessions each has. It counts Claude Code sessions of at least 3 turns, so stubs
and other agents' harness runs do not name scopes nobody works in.

### A marker naming a scope the store does not have

Such a marker is unusable, so the walk goes on to an outer marker, then to the
git remote. The name `loom status` reports as pending is therefore the
**remote-derived** one, and the marker's own name is never shown; a session in
such a repo with no remote at all lands in `unresolved` instead. Onboarding the
name shown leaves the repo's declaration inert. When a repo carries a
`.loom-project`, onboard the name **in the marker**, not the one `loom status`
names.

## Promotion to universal

`universal` is the one scope that is not a project: `truths/universal/` holds
truths that apply to all, or most, projects. `loom relevant` counts it as a
scope match for a ticket in any project (`scopeMatch` in
`internal/knowledge/relevant.go`), so a universal truth surfaces outside the
project it was learned in and wins the tie-break against an equal-scoring truth
from an unrelated one.

A truth gets there from the knowledge TUI: select a validated truth and press
`u`, in the list or the detail view. `loom knowledge review` makes the same copy as
`copy_to_universal` and leaves the rewrite below to its caller
([Knowledge review commands](knowledge-review.md)). The gesture copies and links rather than
moves: the project truth stays where it is, byte-identical, as the verified
instance the universal claim rests on. Its evidence paths are relative to that
project's root and its verify commands run from there, so moving it would cut
both from their anchor and leave the original claim only in store history. One
store unit of work (`docs/knowledge-store-writes.md`), committed as
`promote-universal truth <scope>/<id>`, writes `truths/universal/<name>.md`
under the same filename, with frontmatter rewritten:

- `id:` becomes `universal-<name>` (the filename without `.md`) — distinct from
  the project truth's, since both stay in the store and the loader keys
  contradiction matching on id;
- `scope:` becomes `universal`, followed by `promoted_from: <scope>`, the
  project it came from;
- `<scope>/<name>.md` — the schema's cross-scope reference form — is appended
  to `related:`, or a `related:` list is added when the truth has none;
- each bare `related:` entry — a sibling filename, which resolves within the
  file's own directory — becomes `<scope>/<entry>` so it still names the
  project truth's sibling from `truths/universal/`; entries already carrying a
  scope pass through.

Once that commit has landed, `$VISUAL`/`$EDITOR` opens on a draft of the universal
file, and what it writes is saved and committed as `e`'s edit is
([Candidate review](candidate-review.md)). A copy whose
commit did not land says so on the status line and opens no editor: the edit's
commit would then record the universal file as an edit, folding the promotion
into it. The rewrite is expected, not optional: a universal truth is abstracted
from the project one (`docs/overview.md`), and a project claim copied verbatim —
its paths, its names — reads as universal while still describing one repo.
Saving nothing leaves that verbatim copy in `truths/universal/`.

The gesture refuses, on the status line and with nothing written, a candidate
(those keep `p`), a decision, a truth already in `universal`, a destination
that already exists — so pressing `u` again on a truth already promoted is
refused, since its universal copy is there — a truth with no complete
frontmatter block — there is nowhere to write `promoted_from:` and the link —
and a session with neither `$VISUAL` nor `$EDITOR` set,
since the copy without the rewrite is half the gesture. The source is read
through the store's checks, so a truth file that is a symlink is refused before
anything is written rather than copying what it points at into
`truths/universal/`.
