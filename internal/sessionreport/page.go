package sessionreport

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"loom/internal/runs"
)

// position is where an item stands in its list. Paging resumes after a
// position rather than at an offset, so an item that arrives between two pages
// neither repeats nor hides another.
type position struct {
	At    time.Time `json:"at"`
	Rank  int       `json:"rank"`
	Seq   int       `json:"seq"`
	Agent string    `json:"agent"`
	ID    string    `json:"id"`
}

// compare orders by time, an unknown one last. The rest breaks ties the same
// way on every run.
func (p position) compare(q position) int {
	if p.At.IsZero() != q.At.IsZero() {
		if p.At.IsZero() {
			return 1
		}
		return -1
	}
	return cmp.Or(p.At.Compare(q.At), cmp.Compare(p.Rank, q.Rank), cmp.Compare(p.Seq, q.Seq),
		cmp.Compare(p.Agent, q.Agent), cmp.Compare(p.ID, q.ID))
}

// cursorBody is a cursor before encoding. Scope is the list it was issued
// for, so one list's cursor is refused by another.
type cursorBody struct {
	Scope string    `json:"scope"`
	After *position `json:"after"`
}

const sessionsScope = "sessions"

func eventsScope(ref runs.TranscriptRef) string {
	return "events:" + ref.Agent + "/" + ref.SessionID
}

func encodeCursor(scope string, after position) (*string, error) {
	b, err := json.Marshal(cursorBody{Scope: scope, After: &after})
	if err != nil {
		return nil, err
	}
	s := base64.RawURLEncoding.EncodeToString(b)
	return &s, nil
}

// decodeCursor is the position s resumes after, nil for no cursor.
func decodeCursor(scope, s string) (*position, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("--cursor: %q is not a cursor loom issued", s)
	}
	var body cursorBody
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.After == nil {
		return nil, fmt.Errorf("--cursor: %q is not a cursor loom issued", s)
	}
	if body.Scope != scope {
		return nil, fmt.Errorf("--cursor: issued for %s, not %s", body.Scope, scope)
	}
	return body.After, nil
}

// page sorts items by position and returns the limit of them after the given
// one, with the cursor for the next page, nil on the last.
func page[T any](scope string, items []T, pos func(T) position, after *position, limit int) ([]T, *string, error) {
	slices.SortFunc(items, func(a, b T) int { return pos(a).compare(pos(b)) })
	from := 0
	if after != nil {
		from = len(items)
		if i := slices.IndexFunc(items, func(it T) bool { return pos(it).compare(*after) > 0 }); i >= 0 {
			from = i
		}
	}
	items = items[from:]
	if len(items) <= limit {
		return items, nil, nil
	}
	items = items[:limit]
	next, err := encodeCursor(scope, pos(items[limit-1]))
	return items, next, err
}
