package crdt

import "strings"

// The statement builders. Each is called by the generator, once, at generate
// time; what ships is the returned string sitting in a `tx.Exec` call in
// gen/*/reduce.go where a developer can read it and a debugger can stop on it
// (DESIGN.md §5.3).
//
// Statements are emitted on one line, matching the rest of the generator's
// output, so that grepping a reducer for a table name finds whole statements.
//
// Parameters are positional `?`, in the order each doc comment gives. That
// order is part of the contract between this package and the generator: change
// a statement's shape and the bind list beside it has to move with it, so both
// live in the same doc comment.

// RegisterUpdate builds the merge for one `lww` column — and for a `blob`
// column, which is a register over the attachment's content hash and merges
// identically (DESIGN.md §7.3).
//
// Bind order: value, hlc, replica, workspace_id, id, hlc, replica.
//
//	UPDATE notes SET title = ?, title_hlc = ?, title_rep = ?
//	 WHERE workspace_id = ? AND id = ?
//	   AND (title_hlc, COALESCE(title_rep, X'')) < (?, ?)
//
// The WHERE clause is [Stamp.Wins] as a row-value comparison: an integer
// compare on the packed HLC (DESIGN.md §7.2 packs it into one INTEGER exactly
// so this can be one indexed compare rather than a composite predicate),
// falling back to a memcmp of the two replica ids, which is the lexicographic
// order §7.3 names. Being a strict `<` is what makes redelivery free — the
// second copy of an operation matches nothing and updates no rows.
//
// COALESCE covers the never-written row, whose `_rep` is NULL: a row-value
// comparison against NULL yields NULL, and a NULL WHERE clause is false, so a
// bare `title_rep` would refuse the very first write to a column whose clock
// happened to tie. The empty blob sorts below every 32-byte replica id, so
// substituting it preserves the order.
//
// The op-id leg of §7.3's tie-break is absent because §6.2's tables have no
// column to hold it. That is not a weaker comparison: the leg decides only for
// two operations sharing an HLC *and* a replica, which §7.2's clock and §16.2's
// restore rules make unreachable. [Stamp.Wins] documents the argument and the
// tests pin it.
func RegisterUpdate(table, column string) string {
	t := ident("table", table)
	c := ident("column", column)
	return "UPDATE " + t +
		" SET " + c + " = ?, " + c + "_hlc = ?, " + c + "_rep = ?" +
		" WHERE workspace_id = ? AND id = ?" +
		" AND (" + c + "_hlc, COALESCE(" + c + "_rep, X'')) < (?, ?)"
}

// TombstoneUpdate builds the merge for the delete flag (DESIGN.md §7.3).
//
// Bind order: deleted, hlc, replica, workspace_id, id, hlc, deleted, replica.
//
//	UPDATE notes SET deleted = ?, deleted_hlc = ?, deleted_rep = ?
//	 WHERE workspace_id = ? AND id = ?
//	   AND (deleted_hlc, deleted, COALESCE(deleted_rep, X'')) < (?, ?, ?)
//
// The flag sits in the middle of the sort key, which is the whole of §7.3's
// exception: on an exact HLC tie `deleted=1` sorts above `0`, so a delete beats
// a concurrent restore, and only then does the replica id decide. Expressing it
// as one three-element row value keeps the statement a single comparison rather
// than an OR-chain a reader has to evaluate case by case.
//
// **A tombstone does not clear the other columns.** It sets a flag; the row and
// every value in it stay. That is why the type is a flag and not a `DELETE`: a
// field update that raced with the delete still lands on its own column through
// [RegisterUpdate], so an undelete carrying a later HLC restores a *merged*
// record rather than the one that existed when the delete was issued. DESIGN.md
// §7.3 states the case this is for — "I deleted it, Bob edited the title, I
// restored it → Bob's title is there" — and it is the behaviour users expect.
// Removing the row would make Bob's concurrent edit unrepresentable.
func TombstoneUpdate(table, column string) string {
	t := ident("table", table)
	c := ident("column", column)
	return "UPDATE " + t +
		" SET " + c + " = ?, " + c + "_hlc = ?, " + c + "_rep = ?" +
		" WHERE workspace_id = ? AND id = ?" +
		" AND (" + c + "_hlc, " + c + ", COALESCE(" + c + "_rep, X'')) < (?, ?, ?)"
}

// CounterAdd builds the merge for one `counter` field's side table
// (DESIGN.md §6.2, §7.3).
//
// Bind order: workspace_id, id, replica_id, pos, neg.
//
//	INSERT INTO notes_views (workspace_id, id, replica_id, pos, neg) VALUES (?, ?, ?, ?, ?)
//	ON CONFLICT (workspace_id, id, replica_id)
//	DO UPDATE SET pos = pos + excluded.pos, neg = neg + excluded.neg
//
// A PN-counter accumulates per replica and reads as `SUM(pos) - SUM(neg)`. A
// decrement is a `neg` accumulation, never a negative `pos`, because both
// halves must grow monotonically for the merge to be a lattice join. No
// tie-break exists or is needed: addition commutes and associates, so arrival
// order cannot change the sum.
//
// **This statement is not idempotent on its own, and that is correct.**
// Applying the same increment twice adds twice. Idempotence comes from the
// layer above: `ops.op_id` is a content hash and is the primary key of the
// operation log, so step 2 of DESIGN.md §7.4 returns AlreadyApplied before the
// reducer runs and this statement is never executed twice for one operation.
// A counter that deduplicated internally would need to remember every operation
// it had seen, which is the operation log again, in a second copy.
func CounterAdd(counterTable string) string {
	t := ident("table", counterTable)
	return "INSERT INTO " + t +
		" (workspace_id, id, replica_id, pos, neg) VALUES (?, ?, ?, ?, ?)" +
		" ON CONFLICT (workspace_id, id, replica_id)" +
		" DO UPDATE SET pos = pos + excluded.pos, neg = neg + excluded.neg"
}

// SetAdd builds the add half of an `orset` (DESIGN.md §6.2, §7.3).
//
// Bind order: workspace_id, id, element, tag, hlc.
//
//	INSERT INTO notes_tags (workspace_id, id, element, tag, removed, hlc) VALUES (?, ?, ?, ?, 0, ?)
//	ON CONFLICT (workspace_id, id, element, tag) DO UPDATE SET hlc = MIN(hlc, excluded.hlc)
//
// One row per *add*, not per element: the tag is `op_id ‖ index`, unique to the
// operation that performed this add, so adding an element that is already
// present still creates a new row. That is what a later concurrent remove
// cannot know about, and it is what makes add-wins work — see [SetRemove].
//
// The conflict clause never clears `removed`. A conflict here means the same
// add operation arrived twice; resurrecting a tag some remove had already
// marked would lose that remove and break both idempotence and commutativity.
// `hlc` takes the minimum so the column converges to the add's own clock
// whatever order add and remove arrive in: a remove observed its add, so §7.2
// gives the remove the later reading, and MIN is a lattice join that does not
// care which one landed first.
func SetAdd(elementTable string) string {
	t := ident("table", elementTable)
	return "INSERT INTO " + t +
		" (workspace_id, id, element, tag, removed, hlc) VALUES (?, ?, ?, ?, 0, ?)" +
		" ON CONFLICT (workspace_id, id, element, tag)" +
		" DO UPDATE SET hlc = MIN(hlc, excluded.hlc)"
}

// SetRemove builds the remove half of an `orset` (DESIGN.md §6.2, §7.3). The
// generator emits one execution per tag the removing operation observed.
//
// Bind order: workspace_id, id, element, tag, hlc.
//
//	INSERT INTO notes_tags (workspace_id, id, element, tag, removed, hlc) VALUES (?, ?, ?, ?, 1, ?)
//	ON CONFLICT (workspace_id, id, element, tag) DO UPDATE SET removed = 1, hlc = MIN(hlc, excluded.hlc)
//
// **The statement is keyed on the tag, never on the element**, and that single
// fact is the difference between an observed-remove set and a broken one. A
// remove that deleted rows by `element` would also delete a concurrent add the
// remover never saw, silently discarding a write nobody could observe was lost.
// Keyed on tags, an add carrying a tag this remove did not name survives, the
// element stays present, and concurrent add + remove resolves add-wins as §7.3
// requires. Re-adding a removed element works for the same reason: the new add
// carries a new tag, which no existing remove names.
//
// It inserts rather than updating so that a remove arriving before the add it
// observed still records itself. Delivery order is not causal order, and an
// `UPDATE` would match no row, do nothing, and let the add that followed leave
// the element present forever. Writing the tombstone row makes the two orders
// agree. `removed` therefore only ever moves 0 → 1 — a monotone latch, which is
// what makes the merge idempotent and associative.
func SetRemove(elementTable string) string {
	t := ident("table", elementTable)
	return "INSERT INTO " + t +
		" (workspace_id, id, element, tag, removed, hlc) VALUES (?, ?, ?, ?, 1, ?)" +
		" ON CONFLICT (workspace_id, id, element, tag)" +
		" DO UPDATE SET removed = 1, hlc = MIN(hlc, excluded.hlc)"
}

// InsertIfAbsent builds the statement that materializes a row before anything
// merges into it. columns is the full ordered column list, primary key
// included; the bind order is that same list.
//
//	INSERT INTO notes (workspace_id, id, title, title_hlc, …) VALUES (?, ?, ?, ?, …) ON CONFLICT DO NOTHING
//
// A reducer runs it ahead of every merge because an update for an entity can
// arrive before the operation that created it — DESIGN.md §7.4 applies whatever
// has been received, in whatever order it was received. The skeleton row it
// writes carries zero clocks in every `<col>_hlc`, so the create operation, when
// it eventually lands, wins every column against it (DESIGN.md §6.2: a value
// column is NOT NULL DEFAULT <zero> and "never written" is carried by the
// clock, not by NULL).
//
// `ON CONFLICT DO NOTHING` with no conflict target covers primary keys of any
// width, so the same builder serves the model table and the element table.
// `INSERT OR IGNORE` would read the same here and is deliberately not used: it
// also swallows NOT NULL and CHECK failures, turning a generator bug into a
// silent no-op instead of an error.
func InsertIfAbsent(table string, columns []string) string {
	t := ident("table", table)
	if len(columns) == 0 {
		panic("crdt: InsertIfAbsent needs at least one column")
	}
	cols := make([]string, len(columns))
	for i, c := range columns {
		cols[i] = ident("column", c)
	}
	return "INSERT INTO " + t +
		" (" + strings.Join(cols, ", ") + ")" +
		" VALUES (" + strings.Repeat("?, ", len(cols)-1) + "?)" +
		" ON CONFLICT DO NOTHING"
}

// ident checks that a name the generator is about to splice into a statement is
// a plain SQL identifier, and returns it unquoted.
//
// Unquoted keeps the emitted SQL readable and matches the DDL the generator
// already writes, so a table that would need quoting here would have failed at
// CREATE TABLE first. It panics rather than returning an error because every
// caller is the generator passing a name it derived from a Go identifier: there
// is no runtime input to reject and nothing to recover to, so the failure
// belongs at build time, loudly.
func ident(kind, name string) string {
	if name == "" {
		panic("crdt: empty " + kind + " name")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '_',
			c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9' && i > 0:
		default:
			panic("crdt: " + kind + " name " + name + " is not a plain SQL identifier")
		}
	}
	return name
}
