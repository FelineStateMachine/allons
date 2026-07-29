package local

import (
	"strconv"
	"strings"
)

// The query surface generated repositories build on. Predicate names are
// mechanical rather than invented so that editor completion finds them, and
// the set is deliberately bounded (DESIGN.md §5.1):
//
//	covered      field predicates, boolean combinators, ordering, keyset pages
//	not covered  joins, aggregates, grouping, subqueries, relation membership
//
// The uncovered half goes to a .sql file and sqlc — a one-file step rather
// than a wall. Widening this builder until it becomes a second SQL dialect is
// how query builders earn their reputation, so it stops here.

// Predicate is one condition. It carries its own SQL fragment and arguments so
// that combinators compose without a parser, and so that generated code never
// has to concatenate user input into a statement.
type Predicate struct {
	sql  string
	args []any
}

// RawPredicate builds a Predicate from a fragment and its arguments. Generated
// code uses it for the handful of shapes the field types do not cover.
//
// Used by generated code.
func RawPredicate(sql string, args ...any) Predicate {
	return Predicate{sql: sql, args: args}
}

// SQL returns the parenthesised fragment.
//
// Used by generated code.
func (p Predicate) SQL() string { return p.sql }

// Args returns the fragment's bound arguments, in order.
//
// Used by generated code.
func (p Predicate) Args() []any { return p.args }

// IsZero reports whether this is the empty predicate, which every combinator
// skips rather than emitting a stray AND.
func (p Predicate) IsZero() bool { return p.sql == "" }

// And joins predicates with AND. Query.Where already ands its arguments; this
// is for building a compound predicate to pass somewhere else.
func And(ps ...Predicate) Predicate { return join(" AND ", ps) }

// Or joins predicates with OR.
func Or(ps ...Predicate) Predicate { return join(" OR ", ps) }

// Not negates a predicate. Negating the empty predicate yields the empty
// predicate rather than `NOT ()`, so an optional filter can be negated
// unconditionally.
func Not(p Predicate) Predicate {
	if p.IsZero() {
		return p
	}
	return Predicate{sql: "NOT " + p.sql, args: p.args}
}

func join(op string, ps []Predicate) Predicate {
	parts := make([]string, 0, len(ps))
	var args []any
	for _, p := range ps {
		if p.IsZero() {
			continue
		}
		parts = append(parts, p.sql)
		args = append(args, p.args...)
	}
	switch len(parts) {
	case 0:
		return Predicate{}
	case 1:
		return Predicate{sql: parts[0], args: args}
	default:
		return Predicate{sql: "(" + strings.Join(parts, op) + ")", args: args}
	}
}

// placeholders renders "(?, ?, ?)" for an IN list.
func placeholders(n int) string {
	if n == 0 {
		// An empty IN list is always false. Spelling it as a literal keeps the
		// statement valid SQL rather than producing "IN ()", which is a syntax
		// error in SQLite.
		return ""
	}
	return "(" + strings.Repeat("?, ", n-1) + "?)"
}

// alwaysFalse is what an empty IN list means, spelled so query plans stay
// readable in EXPLAIN QUERY PLAN output.
var alwaysFalse = Predicate{sql: "(0 = 1)"}

// ── ordering ────────────────────────────────────────────────────────────────

// Order is one ORDER BY term.
type Order struct {
	column string
	desc   bool
}

// SQL returns the term.
//
// Used by generated code.
func (o Order) SQL() string {
	if o.desc {
		return o.column + " DESC"
	}
	return o.column + " ASC"
}

// Column returns the ordered column, which keyset pagination needs in order to
// build its cursor comparison.
//
// Used by generated code.
func (o Order) Column() string { return o.column }

// Descending reports the direction.
//
// Used by generated code.
func (o Order) Descending() bool { return o.desc }

// ── field types ─────────────────────────────────────────────────────────────
//
// One type per column shape. Each exposes only the operators that make sense
// for it, which is the same teaching-through-types argument as the write side:
// a counter has no Set, and a boolean has no Contains.

// StringField is a TEXT column.
type StringField struct{ Column string }

func (f StringField) Eq(v string) Predicate    { return cmp(f.Column, "=", v) }
func (f StringField) NotEq(v string) Predicate { return cmp(f.Column, "<>", v) }

// In matches any of the values. An empty list matches nothing, which is what
// callers filtering by a possibly-empty selection expect.
func (f StringField) In(vs ...string) Predicate {
	if len(vs) == 0 {
		return alwaysFalse
	}
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return Predicate{sql: "(" + f.Column + " IN " + placeholders(len(vs)) + ")", args: args}
}

// Contains is a substring match. LIKE arguments are escaped, so a user
// searching for "100%" does not accidentally match everything.
func (f StringField) Contains(v string) Predicate {
	return like(f.Column, "%"+escapeLike(v)+"%")
}

// HasPrefix is an anchored match, which an ordinary index can serve.
func (f StringField) HasPrefix(v string) Predicate {
	return like(f.Column, escapeLike(v)+"%")
}

func (f StringField) Asc() Order  { return Order{column: f.Column} }
func (f StringField) Desc() Order { return Order{column: f.Column, desc: true} }

// BoolField is an INTEGER column holding 0 or 1.
type BoolField struct{ Column string }

func (f BoolField) Eq(v bool) Predicate {
	n := int64(0)
	if v {
		n = 1
	}
	return cmp(f.Column, "=", n)
}
func (f BoolField) Asc() Order  { return Order{column: f.Column} }
func (f BoolField) Desc() Order { return Order{column: f.Column, desc: true} }

// NumField is an INTEGER or REAL column.
type NumField struct{ Column string }

func (f NumField) Eq(v int64) Predicate    { return cmp(f.Column, "=", v) }
func (f NumField) NotEq(v int64) Predicate { return cmp(f.Column, "<>", v) }
func (f NumField) Lt(v int64) Predicate    { return cmp(f.Column, "<", v) }
func (f NumField) Lte(v int64) Predicate   { return cmp(f.Column, "<=", v) }
func (f NumField) Gt(v int64) Predicate    { return cmp(f.Column, ">", v) }
func (f NumField) Gte(v int64) Predicate   { return cmp(f.Column, ">=", v) }

// Between is inclusive at both ends.
func (f NumField) Between(lo, hi int64) Predicate {
	return Predicate{sql: "(" + f.Column + " BETWEEN ? AND ?)", args: []any{lo, hi}}
}

func (f NumField) In(vs ...int64) Predicate {
	if len(vs) == 0 {
		return alwaysFalse
	}
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return Predicate{sql: "(" + f.Column + " IN " + placeholders(len(vs)) + ")", args: args}
}

func (f NumField) Asc() Order  { return Order{column: f.Column} }
func (f NumField) Desc() Order { return Order{column: f.Column, desc: true} }

// HLCField is a packed hybrid-logical-clock column. Because the packing puts
// wall milliseconds in the high bits, ordinary integer comparison is also
// clock order — which is why every merge is a plain indexed comparison.
type HLCField struct{ Column string }

func (f HLCField) Eq(v HLC) Predicate     { return cmp(f.Column, "=", int64(v)) }
func (f HLCField) Before(v HLC) Predicate { return cmp(f.Column, "<", int64(v)) }
func (f HLCField) After(v HLC) Predicate  { return cmp(f.Column, ">", int64(v)) }

func (f HLCField) Between(lo, hi HLC) Predicate {
	return Predicate{sql: "(" + f.Column + " BETWEEN ? AND ?)", args: []any{int64(lo), int64(hi)}}
}

func (f HLCField) Asc() Order  { return Order{column: f.Column} }
func (f HLCField) Desc() Order { return Order{column: f.Column, desc: true} }

// EntityField is a `local.ID` column.
type EntityField struct{ Column string }

func (f EntityField) Eq(v ID) Predicate    { return cmp(f.Column, "=", v) }
func (f EntityField) NotEq(v ID) Predicate { return cmp(f.Column, "<>", v) }

func (f EntityField) In(vs ...ID) Predicate {
	if len(vs) == 0 {
		return alwaysFalse
	}
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return Predicate{sql: "(" + f.Column + " IN " + placeholders(len(vs)) + ")", args: args}
}

func (f EntityField) Asc() Order  { return Order{column: f.Column} }
func (f EntityField) Desc() Order { return Order{column: f.Column, desc: true} }

// SetField is an observed-remove set, whose elements live in their own table
// rather than in a column. Every predicate is therefore an EXISTS correlated
// against the owning row, which keeps the partial index on live elements
// usable (DESIGN.md §6.2).
type SetField struct {
	// ElemTable is the element table, e.g. "notes_tags".
	ElemTable string
	// OwnerTable is the model's table, e.g. "notes".
	OwnerTable string
}

// Has matches rows whose set contains the element.
func (f SetField) Has(v string) Predicate {
	return Predicate{sql: "(" + f.exists("t.element = ?") + ")", args: []any{v}}
}

// HasAny matches rows containing at least one of the elements.
func (f SetField) HasAny(vs ...string) Predicate {
	if len(vs) == 0 {
		return alwaysFalse
	}
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return Predicate{sql: "(" + f.exists("t.element IN "+placeholders(len(vs))) + ")", args: args}
}

// HasAll matches rows containing every element. It counts distinct matches
// rather than chaining EXISTS clauses, so the cost stays one subquery
// regardless of how many elements are asked for.
func (f SetField) HasAll(vs ...string) Predicate {
	if len(vs) == 0 {
		// Every set contains all of nothing.
		return Predicate{}
	}
	args := make([]any, 0, len(vs)+1)
	for _, v := range vs {
		args = append(args, v)
	}
	args = append(args, int64(len(vs)))
	sql := "((SELECT COUNT(DISTINCT t.element) FROM " + f.ElemTable + " t" +
		" WHERE t.workspace_id = " + f.OwnerTable + ".workspace_id" +
		" AND t.id = " + f.OwnerTable + ".id AND t.removed = 0" +
		" AND t.element IN " + placeholders(len(vs)) + ") = ?)"
	return Predicate{sql: sql, args: args}
}

// Empty matches rows whose set has no live elements.
func (f SetField) Empty() Predicate {
	return Predicate{sql: "(NOT " + f.exists("1 = 1") + ")"}
}

func (f SetField) exists(cond string) string {
	return "EXISTS (SELECT 1 FROM " + f.ElemTable + " t" +
		" WHERE t.workspace_id = " + f.OwnerTable + ".workspace_id" +
		" AND t.id = " + f.OwnerTable + ".id AND t.removed = 0 AND " + cond + ")"
}

// ── helpers ─────────────────────────────────────────────────────────────────

func cmp(column, op string, v any) Predicate {
	return Predicate{sql: "(" + column + " " + op + " ?)", args: []any{v}}
}

func like(column, pattern string) Predicate {
	// The escape character has to be declared explicitly; SQLite has no
	// default one, so without this the escaping above would be inert.
	return Predicate{sql: "(" + column + ` LIKE ? ESCAPE '\')`, args: []any{pattern}}
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// ── statement assembly ──────────────────────────────────────────────────────

// QueryBuilder assembles the SELECT a generated Query runs. Generated code
// owns the column list and the table; everything conditional lives here so
// that the emitted code stays short and the composition logic is tested once.
//
// Used by generated code.
type QueryBuilder struct {
	Table   string
	Columns string
	preds   []Predicate
	orders  []Order
	limit   int
}

// NewQueryBuilder starts a SELECT against one table.
//
// Used by generated code.
func NewQueryBuilder(table, columns string) *QueryBuilder {
	return &QueryBuilder{Table: table, Columns: columns}
}

func (b *QueryBuilder) Where(ps ...Predicate) *QueryBuilder {
	b.preds = append(b.preds, ps...)
	return b
}

func (b *QueryBuilder) OrderBy(os ...Order) *QueryBuilder {
	b.orders = append(b.orders, os...)
	return b
}

func (b *QueryBuilder) Limit(n int) *QueryBuilder {
	b.limit = n
	return b
}

// Build renders the statement and its arguments. The workspace scope is bound
// first and always, so a missing Where can never widen a query across
// workspaces — the one mistake in this builder that would be a data leak
// rather than a wrong answer.
func (b *QueryBuilder) Build(ws WorkspaceID) (string, []any) {
	var sb strings.Builder
	sb.WriteString("SELECT ")
	sb.WriteString(b.Columns)
	sb.WriteString(" FROM ")
	sb.WriteString(b.Table)
	sb.WriteString(" WHERE ")
	sb.WriteString(b.Table)
	sb.WriteString(".workspace_id = ?")

	args := []any{ws}
	for _, p := range b.preds {
		if p.IsZero() {
			continue
		}
		sb.WriteString(" AND ")
		sb.WriteString(p.sql)
		args = append(args, p.args...)
	}

	if len(b.orders) > 0 {
		sb.WriteString(" ORDER BY ")
		for i, o := range b.orders {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(o.SQL())
		}
	}
	if b.limit > 0 {
		sb.WriteString(" LIMIT ")
		sb.WriteString(strconv.Itoa(b.limit))
	}
	return sb.String(), args
}

// BuildCount renders the COUNT(*) form of the same query, dropping ordering
// and limit because neither affects a count.
func (b *QueryBuilder) BuildCount(ws WorkspaceID) (string, []any) {
	saveOrders, saveLimit := b.orders, b.limit
	saveColumns := b.Columns
	b.orders, b.limit, b.Columns = nil, 0, "COUNT(*)"
	sql, args := b.Build(ws)
	b.orders, b.limit, b.Columns = saveOrders, saveLimit, saveColumns
	return sql, args
}
