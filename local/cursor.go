package local

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// Keyset pagination, not offset pagination. OFFSET re-scans every skipped row,
// so page 500 costs five hundred times page 1, and a row inserted between two
// requests silently shifts every subsequent page. A cursor carrying the last
// row's ordering key has neither problem, and it is exactly as cheap on page
// 500 as on page 1 provided the ordering has an index.
//
// The cursor is opaque to the application and safe in a URL. It is not signed:
// it names a position in the caller's own local database, so tampering with it
// can only produce a different page of data the caller already has.

// CursorKey is the ordering key of one row: the value of each ORDER BY column,
// in order, with the entity identifier last as the tie-break that makes the
// ordering total.
//
// Used by generated code.
type CursorKey struct {
	Values []any `json:"v"`
	ID     ID    `json:"id"`
}

// EncodeCursor renders a key as an opaque cursor.
//
// Used by generated code.
func EncodeCursor(k CursorKey) (Cursor, error) {
	b, err := json.Marshal(k)
	if err != nil {
		return "", fmt.Errorf("local: encode cursor: %w", err)
	}
	return Cursor(base64.RawURLEncoding.EncodeToString(b)), nil
}

// DecodeCursor parses a cursor. The empty cursor decodes to the zero key,
// which means "start at the beginning" — so a caller can pass whatever the
// previous page returned without checking whether there was one.
//
// Used by generated code.
func DecodeCursor(c Cursor) (CursorKey, error) {
	if c == "" {
		return CursorKey{}, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(string(c))
	if err != nil {
		return CursorKey{}, fmt.Errorf("local: %w: cursor is not valid base64url", ErrMalformedCursor)
	}
	var k CursorKey
	if err := json.Unmarshal(b, &k); err != nil {
		return CursorKey{}, fmt.Errorf("local: %w: %v", ErrMalformedCursor, err)
	}
	return k, nil
}

// ErrMalformedCursor is the cause behind a cursor that will not decode, so a
// handler can map a mangled URL to a 400 rather than an empty page.
var ErrMalformedCursor = errorString("malformed cursor")

type errorString string

func (e errorString) Error() string { return string(e) }

// CursorPredicate builds the "everything strictly after this key" comparison
// for a keyset page. It expands the lexicographic comparison into an explicit
// OR-of-ANDs rather than SQLite's row-value syntax, because a row-value
// comparison mixing ASC and DESC columns has no single spelling — and mixed
// directions are the common case (`ORDER BY pinned DESC, updated_at DESC`).
//
// Used by generated code.
func CursorPredicate(orders []Order, idColumn string, k CursorKey) (Predicate, error) {
	if len(k.Values) == 0 && k.ID.IsZero() {
		return Predicate{}, nil
	}
	if len(k.Values) != len(orders) {
		return Predicate{}, fmt.Errorf(
			"local: %w: cursor has %d ordering values but the query orders by %d columns — "+
				"the cursor came from a differently ordered query",
			ErrMalformedCursor, len(k.Values), len(orders))
	}

	// For ORDER BY a, b, c the rows strictly after (A, B, C) are:
	//   a > A
	//   OR (a = A AND b > B)
	//   OR (a = A AND b = B AND c > C)
	// with > flipped to < for a descending column, and the identifier
	// appended as a final, always-ascending tie-break.
	cols := make([]string, 0, len(orders)+1)
	desc := make([]bool, 0, len(orders)+1)
	vals := make([]any, 0, len(orders)+1)
	for i, o := range orders {
		cols = append(cols, o.Column())
		desc = append(desc, o.Descending())
		vals = append(vals, k.Values[i])
	}
	cols = append(cols, idColumn)
	desc = append(desc, false)
	vals = append(vals, k.ID)

	branches := make([]Predicate, 0, len(cols))
	for i := range cols {
		terms := make([]Predicate, 0, i+1)
		for j := 0; j < i; j++ {
			terms = append(terms, cmp(cols[j], "=", vals[j]))
		}
		op := ">"
		if desc[i] {
			op = "<"
		}
		terms = append(terms, cmp(cols[i], op, vals[i]))
		branches = append(branches, And(terms...))
	}
	return Or(branches...), nil
}
