package local

import (
	"strings"
	"testing"
)

func TestPredicateComposition(t *testing.T) {
	title := StringField{Column: "title"}
	pinned := BoolField{Column: "pinned"}
	views := NumField{Column: "views"}

	for _, tc := range []struct {
		name string
		p    Predicate
		sql  string
		args []any
	}{
		{"eq", title.Eq("a"), "(title = ?)", []any{"a"}},
		{"prefix", title.HasPrefix("a"), `(title LIKE ? ESCAPE '\')`, []any{`a%`}},
		{"bool", pinned.Eq(true), "(pinned = ?)", []any{int64(1)}},
		{"between", views.Between(1, 9), "(views BETWEEN ? AND ?)", []any{int64(1), int64(9)}},
		{"or", Or(title.Eq("a"), pinned.Eq(true)), "((title = ?) OR (pinned = ?))", []any{"a", int64(1)}},
		{"not", Not(title.Eq("a")), "NOT (title = ?)", []any{"a"}},
		// A single-element combinator must not add parentheses, or every
		// optional filter would nest one deeper than the last.
		{"or of one", Or(title.Eq("a")), "(title = ?)", []any{"a"}},
		// An empty IN list matches nothing. Rendering it as `IN ()` would be a
		// SQLite syntax error rather than an empty result.
		{"empty in", title.In(), "(0 = 1)", nil},
		// Negating nothing is nothing, so an optional filter can be negated
		// unconditionally.
		{"not of empty", Not(Predicate{}), "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.SQL(); got != tc.sql {
				t.Errorf("SQL = %q, want %q", got, tc.sql)
			}
			if got := len(tc.p.Args()); got != len(tc.args) {
				t.Fatalf("args = %v, want %v", tc.p.Args(), tc.args)
			}
			for i, want := range tc.args {
				if tc.p.Args()[i] != want {
					t.Errorf("arg %d = %v, want %v", i, tc.p.Args()[i], want)
				}
			}
		})
	}
}

// A LIKE argument the user typed must not be a pattern. Searching for "100%"
// otherwise matches every row, which reads as a broken search box.
func TestContainsEscapesLikeMetacharacters(t *testing.T) {
	p := StringField{Column: "title"}.Contains("100%_x")
	got, _ := p.Args()[0].(string)
	if !strings.Contains(got, `\%`) || !strings.Contains(got, `\_`) {
		t.Errorf("pattern = %q, want %% and _ escaped", got)
	}
	if !strings.Contains(p.SQL(), `ESCAPE '\'`) {
		t.Error("escaping is inert without an explicit ESCAPE clause")
	}
}

// The workspace scope is bound first and always. A query that could omit it
// would leak rows across workspaces, which is the one mistake in this builder
// that is a data leak rather than a wrong answer.
func TestQueryBuilderAlwaysScopesToTheWorkspace(t *testing.T) {
	var ws WorkspaceID
	ws[0] = 0xab

	b := NewQueryBuilder("notes", "notes.id, notes.title")
	sql, args := b.Build(ws)
	if !strings.Contains(sql, "notes.workspace_id = ?") {
		t.Fatalf("unscoped query: %s", sql)
	}
	if len(args) != 1 || args[0] != ws {
		t.Fatalf("args = %v, want the workspace bound first", args)
	}

	b.Where(BoolField{Column: "deleted"}.Eq(false)).
		OrderBy(HLCField{Column: "updated_hlc"}.Desc()).
		Limit(20)
	sql, args = b.Build(ws)
	for _, want := range []string{"WHERE notes.workspace_id = ?", "AND (deleted = ?)", "ORDER BY updated_hlc DESC", "LIMIT 20"} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q in: %s", want, sql)
		}
	}
	if len(args) != 2 {
		t.Errorf("args = %v, want workspace plus the predicate's", args)
	}

	// Counting must drop ordering and limit, which do not affect a count.
	csql, _ := b.BuildCount(ws)
	if !strings.Contains(csql, "COUNT(*)") || strings.Contains(csql, "ORDER BY") || strings.Contains(csql, "LIMIT") {
		t.Errorf("BuildCount = %s", csql)
	}
	// ...and must not have mutated the builder.
	if sql2, _ := b.Build(ws); sql2 != sql {
		t.Errorf("BuildCount mutated the builder:\n %s\n %s", sql, sql2)
	}
}

func TestSetFieldCorrelatesAgainstTheOwningRow(t *testing.T) {
	tags := SetField{ElemTable: "notes_tags", OwnerTable: "notes"}

	has := tags.Has("urgent")
	for _, want := range []string{"EXISTS", "notes_tags t", "t.workspace_id = notes.workspace_id", "t.removed = 0"} {
		if !strings.Contains(has.SQL(), want) {
			t.Errorf("Has is missing %q: %s", want, has.SQL())
		}
	}
	// Live elements only: a removed add-tag must not satisfy Has, or a
	// concurrent remove would be invisible to every query.
	if !strings.Contains(tags.Empty().SQL(), "t.removed = 0") {
		t.Error("Empty must also ignore removed elements")
	}
	// HasAll counts distinct matches rather than chaining one EXISTS per
	// element, so the cost is one subquery however many are asked for.
	all := tags.HasAll("a", "b", "c")
	if strings.Count(all.SQL(), "SELECT") != 1 {
		t.Errorf("HasAll should be one subquery: %s", all.SQL())
	}
	if n := len(all.Args()); n != 4 {
		t.Errorf("HasAll args = %d, want 3 elements plus the count", n)
	}
	// Every set contains all of nothing.
	if !tags.HasAll().IsZero() {
		t.Error("HasAll() with no elements should be the empty predicate")
	}
}

// ── cursors ─────────────────────────────────────────────────────────────────

func TestCursorRoundTrip(t *testing.T) {
	key := CursorKey{Values: []any{"draft", float64(3)}, ID: NewID()}
	c, err := EncodeCursor(key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeCursor(c)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != key.ID || len(got.Values) != 2 || got.Values[0] != "draft" {
		t.Errorf("round trip lost data: %+v", got)
	}

	// The empty cursor means "start at the beginning", so a caller can pass
	// whatever the previous page returned without checking for one.
	if k, err := DecodeCursor(""); err != nil || len(k.Values) != 0 {
		t.Errorf("empty cursor = %+v, %v", k, err)
	}
	if _, err := DecodeCursor("!!!not base64!!!"); err == nil {
		t.Error("a mangled cursor must be an error, not an empty page")
	}
}

// Mixed ASC and DESC ordering is the common case, and it is exactly what a
// row-value comparison cannot express — so the expansion has to be right.
func TestCursorPredicateHandlesMixedDirections(t *testing.T) {
	orders := []Order{
		BoolField{Column: "pinned"}.Desc(),
		HLCField{Column: "updated_hlc"}.Asc(),
	}
	key := CursorKey{Values: []any{int64(1), int64(500)}, ID: NewID()}

	p, err := CursorPredicate(orders, "id", key)
	if err != nil {
		t.Fatal(err)
	}
	sql := p.SQL()
	if !strings.Contains(sql, "(pinned < ?)") {
		t.Errorf("a descending column must compare with <: %s", sql)
	}
	if !strings.Contains(sql, "(updated_hlc > ?)") {
		t.Errorf("an ascending column must compare with >: %s", sql)
	}
	if !strings.Contains(sql, "(id > ?)") {
		t.Errorf("the identifier tie-break must be present and ascending: %s", sql)
	}
	// Three branches: one per ordering column plus the tie-break.
	if got := strings.Count(sql, " OR "); got != 2 {
		t.Errorf("expected 3 OR-branches, got %d: %s", got+1, sql)
	}
	if got := len(p.Args()); got != 6 {
		t.Errorf("args = %d, want 1 + 2 + 3 for the three branches", got)
	}

	// A cursor from a differently ordered query must be rejected rather than
	// silently paging through the wrong sequence.
	if _, err := CursorPredicate(orders[:1], "id", key); err == nil {
		t.Error("a cursor with the wrong arity must be an error")
	}
}
