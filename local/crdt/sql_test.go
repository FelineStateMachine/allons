package crdt

import (
	"testing"

	"github.com/FelineStateMachine/allons/local"
)

// TestModerncSupportsRowValueComparison is the load-bearing assumption behind
// every merge in this package: SQLite's row-value syntax, on the pure-Go driver
// DESIGN.md §6 ships by default. If this fails, RegisterUpdate and
// TombstoneUpdate have to be rewritten as OR-chains, so it is asserted rather
// than assumed.
func TestModerncSupportsRowValueComparison(t *testing.T) {
	t.Parallel()
	db := openDB(t)

	cases := []struct {
		expr string
		want bool
	}{
		// The first element decides when it differs.
		{"(1, 9) < (2, 0)", true},
		{"(2, 0) < (1, 9)", false},
		// The second decides only on a tie, which is the tie-break leg.
		{"(1, 1) < (1, 2)", true},
		{"(1, 2) < (1, 1)", false},
		// Strictness: equal rows do not compare less, which is what makes a
		// redelivered operation a no-op.
		{"(1, 1) < (1, 1)", false},
		// Blobs compare by memcmp, which is the lexicographic order §7.3 wants
		// for replica ids, and the empty blob sorts below every real one.
		{"(1, X'00') < (1, X'01')", true},
		{"(1, X'') < (1, X'00')", true},
		{"(1, X'0102') < (1, X'0102')", false},
		// Three elements, which is the tombstone's shape.
		{"(1, 0, X'ff') < (1, 1, X'00')", true},
		{"(1, 1, X'00') < (1, 0, X'ff')", false},
	}

	for _, tc := range cases {
		var got bool
		if err := db.QueryRow("SELECT " + tc.expr).Scan(&got); err != nil {
			t.Fatalf("SELECT %s: %v", tc.expr, err)
		}
		if got != tc.want {
			t.Errorf("%s = %v, want %v", tc.expr, got, tc.want)
		}
	}
}

// TestRegisterUpdateAppliesTheTieBreak drives DESIGN.md §7.3's register rule
// through a real statement and names the winner in each case.
func TestRegisterUpdateAppliesTheTieBreak(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		first     op
		second    op
		wantTitle string
		wantHLC   int64
	}{
		{
			name:      "later hlc wins",
			first:     titleOp(1, 10, rep(9), "early"),
			second:    titleOp(1, 20, rep(1), "late"),
			wantTitle: "late", wantHLC: 20,
		},
		{
			name:      "earlier hlc loses even from a greater replica",
			first:     titleOp(1, 20, rep(1), "late"),
			second:    titleOp(1, 10, rep(9), "early"),
			wantTitle: "late", wantHLC: 20,
		},
		{
			name:      "equal hlc, greater replica wins",
			first:     titleOp(1, 20, rep(2), "from-two"),
			second:    titleOp(1, 20, rep(9), "from-nine"),
			wantTitle: "from-nine", wantHLC: 20,
		},
		{
			name:      "equal hlc, lesser replica loses",
			first:     titleOp(1, 20, rep(9), "from-nine"),
			second:    titleOp(1, 20, rep(2), "from-two"),
			wantTitle: "from-nine", wantHLC: 20,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := openDB(t)
			apply(t, db, tc.first)
			apply(t, db, tc.second)

			gotTitle, gotHLC := readTitle(t, db, tc.first.Entity)
			if gotTitle != tc.wantTitle || gotHLC != tc.wantHLC {
				t.Fatalf("title = %q@%d, want %q@%d", gotTitle, gotHLC, tc.wantTitle, tc.wantHLC)
			}

			// The pure function must reach the same verdict as the statement,
			// since the generator uses one to reason about the other.
			wantSecond := tc.second.Stamp.Wins(tc.first.Stamp)
			gotSecond := gotTitle == tc.second.Text
			if wantSecond != gotSecond {
				t.Fatalf("Wins says second wins = %v, SQL says %v", wantSecond, gotSecond)
			}
		})
	}
}

// TestRegisterUpdateBeatsTheNeverWrittenRow covers the row InsertIfAbsent
// materializes, whose `_rep` is NULL. Without the COALESCE in the built
// statement the row-value comparison would evaluate to NULL — a false WHERE —
// and the write would be silently dropped on an HLC tie.
func TestRegisterUpdateBeatsTheNeverWrittenRow(t *testing.T) {
	t.Parallel()
	db := openDB(t)

	id := entity(1)
	exec(t, db, InsertIfAbsent("notes", modelColumns), workspace, id)

	// HLC zero is the tie no real operation can produce — §7.2's clock never
	// issues it — but it is exactly where a NULL `_rep` would surface, so it is
	// the case worth pinning.
	exec(t, db, RegisterUpdate("notes", "title"),
		"first", int64(0), rep(3), workspace, id, int64(0), rep(3))

	if got, _ := readTitle(t, db, id); got != "first" {
		t.Fatalf("title = %q, want %q: the NULL _rep swallowed the write", got, "first")
	}
}

// TestRedeliveryTouchesNoRows pins the strictness of the `<` in
// [RegisterUpdate] and [TombstoneUpdate], which nothing else here can see.
//
// Relaxing it to `<=` does not change the converged state — no two operations
// share an HLC and a replica, so the only stamp that can tie is the operation's
// own — which is exactly why it needs a test of its own: the claim these
// statements make is that a redelivered operation is a *no-op*, and "no rows
// affected" is the only place that claim is observable. A merge that rewrote
// its own value on every redelivery would still converge while turning a
// forwarded duplicate into a write, a WAL page, and a change notification.
func TestRedeliveryTouchesNoRows(t *testing.T) {
	t.Parallel()
	db := openDB(t)

	id := entity(1)
	exec(t, db, InsertIfAbsent("notes", modelColumns), workspace, id)

	cases := []struct {
		name string
		stmt string
		args []any
	}{
		{
			name: "register",
			stmt: RegisterUpdate("notes", "title"),
			args: []any{"v", int64(10), rep(1), workspace, id, int64(10), rep(1)},
		},
		{
			name: "tombstone",
			stmt: TombstoneUpdate("notes", "deleted"),
			args: []any{true, int64(10), rep(1), workspace, id, int64(10), true, rep(1)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := db.Exec(tc.stmt, tc.args...)
			if err != nil {
				t.Fatalf("first delivery: %v", err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				t.Fatalf("first delivery affected %d rows, want 1", n)
			}

			res, err = db.Exec(tc.stmt, tc.args...)
			if err != nil {
				t.Fatalf("redelivery: %v", err)
			}
			if n, _ := res.RowsAffected(); n != 0 {
				t.Fatalf("redelivery affected %d rows, want 0: the comparison is "+
					"not strict, so a forwarded duplicate rewrites the row", n)
			}
		})
	}
}

// TestRegisterConverges is the focused commutativity, associativity, and
// idempotence table for the register: every ordering of the same three writes,
// each applied twice, reaches one state.
func TestRegisterConverges(t *testing.T) {
	t.Parallel()

	ops := []op{
		titleOp(1, 30, rep(4), "c"),
		titleOp(1, 10, rep(7), "a"),
		titleOp(1, 30, rep(2), "b"),
	}

	var want string
	for i, order := range permutations(len(ops)) {
		db := openDB(t)
		for _, k := range order {
			apply(t, db, ops[k])
			apply(t, db, ops[k]) // idempotence, inline
		}
		got, _ := readTitle(t, db, ops[0].Entity)
		if i == 0 {
			want = got
			// Highest HLC 30, and between the two writers at 30 the greater
			// replica id takes it: rep(4) over rep(2).
			if want != "c" {
				t.Fatalf("title = %q, want %q", want, "c")
			}
			continue
		}
		if got != want {
			t.Fatalf("order %v: title = %q, want %q", order, got, want)
		}
	}
}

// TestTombstoneDeleteWinsTheTie drives §7.3's exception through SQL.
func TestTombstoneDeleteWinsTheTie(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		first  op
		second op
		want   bool
	}{
		{
			// rep(1) would lose an ordinary LWW tie against rep(9). The delete
			// flag outranks the replica id, so it wins anyway.
			name:   "delete from a lesser replica beats a concurrent restore",
			first:  deleteOp(1, 20, rep(9), false),
			second: deleteOp(1, 20, rep(1), true),
			want:   true,
		},
		{
			name:   "and the same holds in the other arrival order",
			first:  deleteOp(1, 20, rep(1), true),
			second: deleteOp(1, 20, rep(9), false),
			want:   true,
		},
		{
			name:   "a later restore still wins",
			first:  deleteOp(1, 20, rep(1), true),
			second: deleteOp(1, 21, rep(1), false),
			want:   false,
		},
		{
			name:   "and in the other arrival order",
			first:  deleteOp(1, 21, rep(1), false),
			second: deleteOp(1, 20, rep(1), true),
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := openDB(t)
			apply(t, db, tc.first)
			apply(t, db, tc.second)
			if got := readDeleted(t, db, tc.first.Entity); got != tc.want {
				t.Fatalf("deleted = %v, want %v", got, tc.want)
			}

			// The pure function has to agree with the statement.
			wantSecond := tc.second.Stamp.WinsTombstone(
				tc.first.Stamp, tc.second.Deleted, tc.first.Deleted)
			if wantSecond && readDeleted(t, db, tc.first.Entity) != tc.second.Deleted {
				t.Fatalf("WinsTombstone says the second write wins, SQL kept the first")
			}
		})
	}
}

// TestDeleteDoesNotDiscardAConcurrentEdit is the literal scenario in
// DESIGN.md §7.3: "I deleted it, Bob edited the title, I restored it → Bob's
// title is there." It is the reason the tombstone is a flag rather than a row
// removal, so it is asserted in both arrival orders.
func TestDeleteDoesNotDiscardAConcurrentEdit(t *testing.T) {
	t.Parallel()

	id := entity(1)
	mine := rep(1)
	bobs := rep(2)

	create := op{Kind: opCreate, Entity: id}
	origTitle := titleOp(1, 10, mine, "grocery list")
	iDelete := deleteOp(1, 20, mine, true)
	bobEdits := titleOp(1, 21, bobs, "shopping list")
	iRestore := deleteOp(1, 30, mine, false)

	orders := [][]op{
		{create, origTitle, iDelete, bobEdits, iRestore},
		{create, origTitle, bobEdits, iDelete, iRestore},
		{iRestore, bobEdits, iDelete, origTitle, create},
		{bobEdits, iRestore, create, iDelete, origTitle},
	}

	for _, order := range orders {
		db := openDB(t)
		for _, o := range order {
			apply(t, db, o)
		}

		if readDeleted(t, db, id) {
			t.Fatalf("entity is still deleted after a restore at a later HLC")
		}
		// The delete never touched the title column, so Bob's edit — which the
		// delete raced — is what the restore brings back.
		if got, _ := readTitle(t, db, id); got != "shopping list" {
			t.Fatalf("title = %q, want %q: the restore returned a stale record", got, "shopping list")
		}
	}
}

// TestCounterAccumulates covers DESIGN.md §7.3's PN-counter: two replicas'
// increments sum whatever the order, and a decrement grows `neg` rather than
// shrinking `pos`.
func TestCounterAccumulates(t *testing.T) {
	t.Parallel()

	id := entity(1)
	a := op{Kind: opCount, Entity: id, Stamp: Stamp{HLC: 10, Replica: rep(1)}, Delta: 3}
	b := op{Kind: opCount, Entity: id, Stamp: Stamp{HLC: 11, Replica: rep(2)}, Delta: 4}
	c := op{Kind: opCount, Entity: id, Stamp: Stamp{HLC: 12, Replica: rep(1)}, Delta: -2}

	ops := []op{a, b, c}
	for _, order := range permutations(len(ops)) {
		db := openDB(t)
		for _, k := range order {
			apply(t, db, ops[k])
		}
		if got := counterValue(t, db, id); got != 5 {
			t.Fatalf("order %v: value = %d, want 5", order, got)
		}

		// The decrement is a `neg` accumulation on rep(1)'s own row. A negative
		// `pos` would still sum correctly today and break the moment anything
		// reads the halves apart, so the shape is asserted, not just the total.
		var pos, neg int64
		err := db.QueryRow(
			"SELECT pos, neg FROM notes_views WHERE workspace_id = ? AND id = ? AND replica_id = ?",
			workspace, id, rep(1)).Scan(&pos, &neg)
		if err != nil {
			t.Fatalf("read counter row: %v", err)
		}
		if pos != 3 || neg != 2 {
			t.Fatalf("order %v: rep(1) row = (pos %d, neg %d), want (3, 2)", order, pos, neg)
		}
	}
}

// TestCounterIsNotIdempotentAndThatIsCorrect pins the contract stated in
// [CounterAdd]'s doc: the statement accumulates unconditionally, and
// deduplication is the operation log's job (DESIGN.md §7.4 step 2), not the
// counter's. A future change that made this test fail would mean someone had
// quietly added a second copy of the op log inside the counter.
func TestCounterIsNotIdempotentAndThatIsCorrect(t *testing.T) {
	t.Parallel()
	db := openDB(t)

	id := entity(1)
	inc := op{Kind: opCount, Entity: id, Stamp: Stamp{HLC: 10, Replica: rep(1)}, Delta: 3}
	apply(t, db, inc)
	apply(t, db, inc)

	if got := counterValue(t, db, id); got != 6 {
		t.Fatalf("value = %d, want 6: the statement is meant to accumulate, and "+
			"ops.op_id is what stops it running twice", got)
	}
}

// TestORSetIsAddWins is the property that separates an observed-remove set from
// a broken one (DESIGN.md §7.3).
func TestORSetIsAddWins(t *testing.T) {
	t.Parallel()

	id := entity(1)
	tagA, tagB := tag(1), tag(2)

	addA := op{Kind: opSetAdd, Entity: id, Stamp: Stamp{HLC: 10, Replica: rep(1)},
		Element: "urgent", Tag: tagA}
	// The remove observed only tag A — that is what the removing replica could
	// see when it authored the operation.
	removeA := op{Kind: opSetRemove, Entity: id, Stamp: Stamp{HLC: 20, Replica: rep(1)},
		Element: "urgent", Tags: []local.ID{tagA}}
	// A concurrent add on another replica carries a tag the remover never saw.
	addB := op{Kind: opSetAdd, Entity: id, Stamp: Stamp{HLC: 15, Replica: rep(2)},
		Element: "urgent", Tag: tagB}

	t.Run("concurrent add and remove leaves the element present", func(t *testing.T) {
		t.Parallel()
		for _, order := range permutations(3) {
			ops := []op{addA, removeA, addB}
			db := openDB(t)
			for _, k := range order {
				apply(t, db, ops[k])
			}
			got := liveTags(t, db, id)
			if len(got) != 1 || got[0] != "urgent" {
				t.Fatalf("order %v: live = %v, want [urgent]: a remove keyed on "+
					"element instead of tag would have discarded the concurrent add",
					order, got)
			}
		}
	})

	t.Run("removing every observed tag removes the element", func(t *testing.T) {
		t.Parallel()
		removeBoth := op{Kind: opSetRemove, Entity: id, Stamp: Stamp{HLC: 20, Replica: rep(1)},
			Element: "urgent", Tags: []local.ID{tagA, tagB}}
		ops := []op{addA, addB, removeBoth}
		for _, order := range permutations(3) {
			db := openDB(t)
			for _, k := range order {
				apply(t, db, ops[k])
			}
			if got := liveTags(t, db, id); len(got) != 0 {
				t.Fatalf("order %v: live = %v, want empty", order, got)
			}
		}
	})

	t.Run("a remove arriving before the add it observed still removes", func(t *testing.T) {
		t.Parallel()
		// Delivery order is not causal order. If SetRemove were an UPDATE it
		// would match no row here, and the add that followed would leave the
		// element present forever.
		db := openDB(t)
		apply(t, db, removeA)
		apply(t, db, addA)
		if got := liveTags(t, db, id); len(got) != 0 {
			t.Fatalf("live = %v, want empty: the early remove was lost", got)
		}
	})

	t.Run("re-adding a removed element works", func(t *testing.T) {
		t.Parallel()
		db := openDB(t)
		apply(t, db, addA)
		apply(t, db, removeA)
		if got := liveTags(t, db, id); len(got) != 0 {
			t.Fatalf("live = %v, want empty before the re-add", got)
		}
		// The re-add carries a fresh tag, which no existing remove names.
		readd := op{Kind: opSetAdd, Entity: id, Stamp: Stamp{HLC: 30, Replica: rep(1)},
			Element: "urgent", Tag: tag(3)}
		apply(t, db, readd)
		got := liveTags(t, db, id)
		if len(got) != 1 || got[0] != "urgent" {
			t.Fatalf("live = %v, want [urgent] after the re-add", got)
		}
	})

	t.Run("replaying an add cannot resurrect a removed tag", func(t *testing.T) {
		t.Parallel()
		db := openDB(t)
		apply(t, db, addA)
		apply(t, db, removeA)
		apply(t, db, addA) // the same operation, redelivered
		if got := liveTags(t, db, id); len(got) != 0 {
			t.Fatalf("live = %v, want empty: the add's conflict clause cleared a remove", got)
		}
	})
}

// TestORSetConvergesByteForByte checks more than the observable set: the `hlc`
// column has to land on the same value in every order too, or two replicas
// agree on membership while their tables differ — which a fingerprint over the
// write model would catch and a membership query would not.
func TestORSetConvergesByteForByte(t *testing.T) {
	t.Parallel()

	id := entity(1)
	ops := []op{
		{Kind: opSetAdd, Entity: id, Stamp: Stamp{HLC: 10, Replica: rep(1)}, Element: "a", Tag: tag(1)},
		{Kind: opSetRemove, Entity: id, Stamp: Stamp{HLC: 25, Replica: rep(2)}, Element: "a", Tags: []local.ID{tag(1)}},
		{Kind: opSetAdd, Entity: id, Stamp: Stamp{HLC: 15, Replica: rep(2)}, Element: "a", Tag: tag(2)},
	}

	var want string
	for i, order := range permutations(len(ops)) {
		db := openDB(t)
		for _, k := range order {
			apply(t, db, ops[k])
		}
		got := dump(t, db)
		if i == 0 {
			want = got
			continue
		}
		if got != want {
			t.Fatalf("order %v diverged:\n got:\n%s\nwant:\n%s", order, got, want)
		}
	}
}

// TestInsertIfAbsentIsANoOpOnAnExistingRow: a reducer runs it before every
// merge, so it must never disturb what is already there.
func TestInsertIfAbsentIsANoOpOnAnExistingRow(t *testing.T) {
	t.Parallel()
	db := openDB(t)

	id := entity(1)
	apply(t, db, titleOp(1, 10, rep(1), "kept"))
	exec(t, db, InsertIfAbsent("notes", modelColumns), workspace, id)

	got, hlc := readTitle(t, db, id)
	if got != "kept" || hlc != 10 {
		t.Fatalf("title = %q@%d, want %q@10", got, hlc, "kept")
	}

	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM notes").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("row count = %d, want 1", n)
	}
}

// TestIdentRejectsAnythingUnquotable: the builders splice names straight into
// SQL, so the check that makes that safe is worth a test of its own.
func TestIdentRejectsAnythingUnquotable(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"", "1leading", "has space", "semi;colon", "quote'd", "dash-ed", `"quoted"`} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()
			defer func() {
				if recover() == nil {
					t.Fatalf("RegisterUpdate accepted table name %q", bad)
				}
			}()
			RegisterUpdate(bad, "title")
		})
	}

	for _, ok := range []string{"notes", "note_tags", "n1", "_private"} {
		if got := ident("table", ok); got != ok {
			t.Errorf("ident(%q) = %q", ok, got)
		}
	}
}

// TestBuildersAreDeterministic: the generator calls these once per build and
// commits the output, so two calls must produce identical text or
// `allons generate --check` would fail at random (DESIGN.md §5.3).
func TestBuildersAreDeterministic(t *testing.T) {
	t.Parallel()

	pairs := [][2]string{
		{RegisterUpdate("notes", "title"), RegisterUpdate("notes", "title")},
		{TombstoneUpdate("notes", "deleted"), TombstoneUpdate("notes", "deleted")},
		{CounterAdd("notes_views"), CounterAdd("notes_views")},
		{SetAdd("notes_tags"), SetAdd("notes_tags")},
		{SetRemove("notes_tags"), SetRemove("notes_tags")},
		{InsertIfAbsent("notes", modelColumns), InsertIfAbsent("notes", modelColumns)},
	}
	for _, p := range pairs {
		if p[0] != p[1] {
			t.Errorf("builder is not deterministic:\n%s\n%s", p[0], p[1])
		}
	}
}

// ── helpers ─────────────────────────────────────────────────────────────────

func titleOp(e byte, hlc local.HLC, r local.ReplicaID, text string) op {
	return op{Kind: opSetTitle, Entity: entity(e), Stamp: Stamp{HLC: hlc, Replica: r}, Text: text}
}

func deleteOp(e byte, hlc local.HLC, r local.ReplicaID, deleted bool) op {
	return op{Kind: opTombstone, Entity: entity(e), Stamp: Stamp{HLC: hlc, Replica: r}, Deleted: deleted}
}

// permutations returns every ordering of 0..n-1, in a fixed order so a failure
// names a reproducible sequence.
func permutations(n int) [][]int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	var out [][]int
	var rec func(k int)
	rec = func(k int) {
		if k == n {
			cp := make([]int, n)
			copy(cp, idx)
			out = append(out, cp)
			return
		}
		for i := k; i < n; i++ {
			idx[k], idx[i] = idx[i], idx[k]
			rec(k + 1)
			idx[k], idx[i] = idx[i], idx[k]
		}
	}
	rec(0)
	return out
}
