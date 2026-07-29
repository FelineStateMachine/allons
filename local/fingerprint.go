package local

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"lukechampine.com/blake3"
)

// The fingerprint is a canonical hash of materialized state, and it is what
// EventuallyEqual compares. Two replicas that have applied the same set of
// operations — in any order, with any duplicates — must produce the same value
// (DESIGN.md §13.3).
//
// The boundary that must not blur: it is computed over the **write model
// only** — materialized CRDT state and its merge metadata — and never over
// projections. Projections are explicitly permitted to be order-dependent, so
// if one fed a convergence assertion, a perfectly reasonable activity feed
// would fail the test suite for doing its job (DESIGN.md §7.5).

// FingerprintTable names one table the fingerprint covers, and the columns it
// reads, in the order it reads them. The generator emits these; nothing
// discovers them at runtime.
//
// Used by generated code.
type FingerprintTable struct {
	// Table is the SQL table name.
	Table string
	// Columns are the value and metadata columns to hash, in a fixed order.
	Columns []string
	// Key is the column set that orders rows deterministically. Row order in
	// SQLite is not defined without an ORDER BY, and an unordered scan would
	// make the hash depend on physical layout — which differs between a
	// replica that applied operations as they arrived and one that replayed
	// them from a snapshot.
	Key []string
}

// Fingerprint hashes the write model. It is deliberately a method on Workspace
// rather than something localtest reaches into, so that a test and the
// framework compute it the same way.
//
// The hash is BLAKE3 over a length-prefixed encoding of every row of every
// table, tables in name order, rows in key order, columns in declared order.
// Every field is length-prefixed so that two different states cannot produce
// the same byte stream by shifting a boundary — the classic way a naive
// concatenation collides.
func (w *Workspace) Fingerprint(ctx context.Context, tables []FingerprintTable) ([32]byte, error) {
	return w.impl.fingerprint(ctx, tables)
}

func (w *workspaceImpl) fingerprint(ctx context.Context, tables []FingerprintTable) ([32]byte, error) {
	var zero [32]byte

	ordered := append([]FingerprintTable(nil), tables...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Table < ordered[j].Table })

	h := blake3.New(32, nil)
	h.Write([]byte("allons.fingerprint.v1"))

	for _, t := range ordered {
		if err := w.hashTable(ctx, h, t); err != nil {
			return zero, err
		}
	}

	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

func (w *workspaceImpl) hashTable(ctx context.Context, h *blake3.Hasher, t FingerprintTable) error {
	if len(t.Columns) == 0 {
		return fmt.Errorf("local: fingerprint table %q declares no columns", t.Table)
	}
	order := t.Key
	if len(order) == 0 {
		// Falling back to every column still yields a total order, and a
		// generator that forgot the key should produce a stable answer rather
		// than a subtly unstable one.
		order = t.Columns
	}

	stmt := "SELECT " + strings.Join(t.Columns, ", ") +
		" FROM " + t.Table +
		" WHERE workspace_id = ?" +
		" ORDER BY " + strings.Join(order, ", ")

	rows, err := w.store.Read().QueryContext(ctx, stmt, w.id)
	if err != nil {
		return fmt.Errorf("local: fingerprint %s: %w", t.Table, err)
	}
	defer rows.Close()

	writeChunk(h, []byte(t.Table))

	scan := make([]any, len(t.Columns))
	holders := make([]sql.RawBytes, len(t.Columns))
	for i := range scan {
		scan[i] = &holders[i]
	}

	for rows.Next() {
		if err := rows.Scan(scan...); err != nil {
			return fmt.Errorf("local: fingerprint %s: %w", t.Table, err)
		}
		for i := range holders {
			// A NULL and an empty value must not hash alike: after the
			// not-null column rule they should not both occur, and a
			// fingerprint that could not tell them apart would hide it if
			// they did.
			if holders[i] == nil {
				h.Write([]byte{0})
				continue
			}
			h.Write([]byte{1})
			writeChunk(h, holders[i])
		}
	}
	return rows.Err()
}

// writeChunk length-prefixes a field. Without the prefix, ("ab", "c") and
// ("a", "bc") would hash identically, and two genuinely divergent replicas
// could agree.
func writeChunk(h *blake3.Hasher, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	h.Write(n[:])
	h.Write(b)
}

// FingerprintHex is the form test failures and the inspector print.
func FingerprintHex(f [32]byte) string { return hex.EncodeToString(f[:]) }
