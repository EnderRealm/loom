package review

import (
	"loom/internal/knowledge"
	"loom/internal/knowledge/store"
)

// Edit replaces the whole file of a candidate or a validated artifact with body. An edit that would leave the item
// unlistable is refused, and so is one that changes its status, which is a
// decision with an action of its own; id: and scope: may change, since
// correcting them is what Promote's refusals ask for.
func (r *Reviewer) Edit(a knowledge.Artifact, body string) (store.Commit, error) {
	if a.State != knowledge.StateCandidate && a.State != knowledge.StateValidated {
		return nil, refuse(CodeNotApplicable, "a %s item is not edited", a.State)
	}
	edited := a.WithBody(body)
	if edited.ID == "" {
		return nil, refuse(CodeNoFrontmatter, "the new text has no complete frontmatter block with an id:")
	}
	if edited.Status != a.Status {
		return nil, refuse(CodeStatusChange, "an edit cannot change status: from %q to %q", a.Status, edited.Status)
	}
	if body == a.Body {
		return nil, refuse(CodeNoChange, "the new text is what the item already holds")
	}
	return r.Save(a, body)
}

// Save replaces an item's whole file with what a person wrote in an editor of
// their own. It is Edit without the refusals over what the text says: a person
// at the TUI may correct a status or a broken frontmatter block by hand.
func (r *Reviewer) Save(a knowledge.Artifact, body string) (store.Commit, error) {
	commit, err := store.ApplyDeferred(r.root, Subject("edit", a), func(tx *store.Tx) error {
		if err := unchanged(tx.ReadFile, a); err != nil {
			return err
		}
		return tx.WriteFile(a.Path, []byte(body))
	})
	if err != nil {
		return nil, err
	}
	return commit, nil
}
