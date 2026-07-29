package codegen

// The per-model package: a read type with no assignable fields, a repository
// with two constructors, an update accumulator whose verbs are chosen by each
// field's replicated type, and a single-model query builder.
//
// The templates carry their own comments. Generated code is code somebody steps
// through in a debugger when a merge does the wrong thing (DESIGN.md §5.3), so
// it is held to the same standard as anything hand-written.

const topicTemplate = generatedHeader + `

package {{.Package}}

// TopicChanged is the change event this model publishes after a commit that
// touched it. The event bridge subscribes to exactly the topics Schema().Topics()
// lists, so a fragment can depend on this one existing (DESIGN.md §3.5).
const TopicChanged = {{quote .Topic}}
`

const repoTemplate = generatedHeader + `

// Package {{.Package}} is the generated repository for the {{.Type}} model
// declared in schema/.
//
// The read type below has no assignable fields, and that is the whole point.
// Were the schema struct re-exported directly, ` + "`" + `{{.Recv}}.Title = "x"` + "`" + ` would
// compile and do nothing durable — an ordinary-looking assignment that lies,
// surfacing hours later as "my change vanished". Here it does not compile, so
// the read/write asymmetry is structural rather than documented, and a change
// has exactly one spelling: Create or Update with Options (DESIGN.md §5.1).
//
// Query scope, stated so nobody has to guess: one model — field predicates,
// boolean combinators, ordering, and keyset pagination. Joins, aggregates,
// grouping, and subqueries are deliberately absent. Those go in a .sql file
// handled by sqlc, which is a one-file step rather than a wall.
package {{.Package}}

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
{{if .HasSets}}	"strings"
{{end}}
	"github.com/FelineStateMachine/allons/local"
)

const (
	// table holds the materialized state plus the per-field merge metadata.
	// Reads go through it rather than through the read view, so that a
	// tombstoned entity can still be fetched: an undelete has to restore a
	// merged record, and the With callback's Current().Deleted() check has to
	// have something to look at (DESIGN.md §5.1, §7.3). Callers that want live
	// rows say so — Where(Deleted.Eq(false)).
	table = {{quote .Table}}
	// view is the read view from gen/schema.sql. It hides tombstoned rows and
	// folds counters, and it is what sqlc queries target (DESIGN.md §6.2); the
	// repository does not use it, for the reason above.
	view = {{quote .View}}
{{range .Sets}}	// {{.SideConst}} holds the observed-remove set {{$.Type}}.{{.Name}}.
	{{.SideConst}} = {{quote .SideTable}}
{{end}}{{range .Counters}}	// {{.SideConst}} holds the per-replica accumulation of {{$.Type}}.{{.Name}}.
	{{.SideConst}} = {{quote .SideTable}}
{{end}})

// selectColumns is the projection every read shares, in scan order. A counter
// appears as the fold of its per-replica rows, because it has no column of its
// own; the fold names its tables through the constants above so that it stays
// correlated against whatever the enclosing statement selects from.
const selectColumns = {{.SelectColumns}}

// {{.Type}} is one {{.Table}} row as it is read. Every accessor is a value
// receiver over an unexported field, so the type is inert: it can be rendered,
// compared, and passed around, but not assigned into.
//
// Templates are unaffected — {{"{{.Title}}"}} calls the method — so html/template
// and templ both work unchanged.
type {{.Type}} struct {
{{range .ReadFields}}	{{.Var}} {{.ReadType}}
{{end}}{{range .Sets}}	{{.Var}} {{.ReadType}}
{{end}}}
{{range .ReadFields}}
// {{.Name}} returns {{$.Type}}.{{.Name}}, whose replicated type is ` + "`" + `{{.Kind}}` + "`" + `.
func ({{$.Recv}} {{$.Type}}) {{.Name}}() {{.ReadType}} { return {{$.Recv}}.{{.Var}} }
{{end}}
{{- range .Sets}}
// {{.Name}} returns the live elements of {{$.Type}}.{{.Name}}, sorted. The slice
// is a copy: the read model is not somewhere a change can be made from, and
// handing out the backing array would suggest otherwise.
func ({{$.Recv}} {{$.Type}}) {{.Name}}() {{.ReadType}} {
	out := make({{.ReadType}}, len({{$.Recv}}.{{.Var}}))
	copy(out, {{$.Recv}}.{{.Var}})
	return out
}
{{end}}
// rowScanner is satisfied by both *sql.Row and *sql.Rows, so one scan function
// serves point lookups and result sets alike.
type rowScanner interface {
	Scan(dest ...any) error
}

// scan{{.Type}} reads one row of the projection above. Anything in extra is
// scanned after it, which is how Page collects a row's ordering key in the same
// read rather than going back for it.
// The parameter is named row rather than s because the receiver letter for a
// model whose name begins with S is also s, and the two would collide — which
// is a generated file that does not compile for Session, Setting, Story, and
// every other perfectly ordinary name in that family.
func scan{{.Type}}(row rowScanner, extra ...any) ({{.Type}}, error) {
	var {{.Recv}} {{.Type}}
{{range .ReadFields}}{{with .ScanDecl}}	{{.}}
{{end}}{{end}}	dest := []any{
{{range .ReadFields}}		{{.ScanDest}},
{{end}}	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return {{.Type}}{}, err
	}
{{range .ReadFields}}{{with .ScanPost}}	{{.}}
{{end}}{{end}}	return {{.Recv}}, nil
}

// hydrate fills the set-valued fields of a page of rows. Sets live in their own
// tables and so cannot travel in the projection; loading them for the whole
// page at once is what keeps a two-hundred-row query at two statements rather
// than two hundred and one.
func hydrate(ctx context.Context, src local.ReadDB, ws local.WorkspaceID, rows []{{.Type}}) error {
	if len(rows) == 0 {
		return nil
	}
{{range .Sets}}	if err := load{{.Name}}(ctx, src, ws, rows); err != nil {
		return err
	}
{{end}}	return nil
}
{{range .Sets}}
// load{{.Name}} fetches the live elements of {{$.Type}}.{{.Name}} for every row
// in one statement. An element whose add-tags have all been removed is absent;
// one with any surviving add-tag is present, which is what add-wins means
// (DESIGN.md §7.3).
func load{{.Name}}(ctx context.Context, src local.ReadDB, ws local.WorkspaceID, rows []{{$.Type}}) error {
	marks := make([]string, len(rows))
	args := make([]any, 0, len(rows)+1)
	args = append(args, ws)
	for i := range rows {
		marks[i] = "?"
		args = append(args, rows[i].{{$.IDVar}})
	}
	stmt := "SELECT id, element FROM " + {{.SideConst}} +
		" WHERE workspace_id = ? AND removed = 0 AND id IN (" + strings.Join(marks, ", ") + ")" +
		" GROUP BY id, element ORDER BY element"

	res, err := src.QueryContext(ctx, stmt, args...)
	if err != nil {
		return fmt.Errorf("{{$.Package}}: load {{.Name}}: %w", err)
	}
	defer res.Close()

	byID := make(map[local.ID][]{{.Elem}}, len(rows))
	for res.Next() {
		var id local.ID
		var element {{.Elem}}
		if err := res.Scan(&id, &element); err != nil {
			return fmt.Errorf("{{$.Package}}: load {{.Name}}: %w", err)
		}
		byID[id] = append(byID[id], element)
	}
	if err := res.Err(); err != nil {
		return fmt.Errorf("{{$.Package}}: load {{.Name}}: %w", err)
	}
	for i := range rows {
		rows[i].{{.Var}} = byID[rows[i].{{$.IDVar}}]
	}
	return nil
}
{{end}}
// Repo is the repository over a workspace.
type Repo struct{ ws *local.Workspace }

// Of opens the repository over a workspace. Every mutation it offers opens one
// transaction and delegates to In(tx), so there is one write path rather than
// two that can drift apart (DESIGN.md §5.1).
func Of(ws *local.Workspace) *Repo { return &Repo{ws: ws} }

// TxRepo is the repository joined to a caller's transaction, which is how a
// command touching several models lands them in one commit. Its methods take no
// context: the transaction already carries one, and accepting a second invites
// passing a different context than the transaction is running under.
type TxRepo struct{ tx *local.Tx }

// In joins the caller's transaction.
func In(tx *local.Tx) *TxRepo { return &TxRepo{tx: tx} }

// Get returns one {{.Type}} by identifier.
//
// A tombstoned entity is returned, with Deleted reporting true — only a row
// that does not exist at all is local.ErrNotFound. It has to work that way: an
// undelete restores a merged record, so the record must remain readable, and a
// validation rule that refuses to edit a deleted entity has to be able to ask
// (DESIGN.md §5.1, §7.3).
func (r *Repo) Get(ctx context.Context, id local.ID) ({{.Type}}, error) {
	return get(ctx, r.ws.Read(), r.ws.ID(), id)
}

// Get returns one {{.Type}} by identifier, observing this transaction's own
// uncommitted writes.
func (r *TxRepo) Get(id local.ID) ({{.Type}}, error) {
	return get(r.tx.Context(), r.tx.Read(), r.tx.WorkspaceID(), id)
}

func get(ctx context.Context, src local.ReadDB, ws local.WorkspaceID, id local.ID) ({{.Type}}, error) {
	stmt := "SELECT " + selectColumns + " FROM " + table +
		" WHERE " + table + ".workspace_id = ? AND " + table + ".id = ?"
	{{.Recv}}, err := scan{{.Type}}(src.QueryRowContext(ctx, stmt, ws, id))
	if errors.Is(err, sql.ErrNoRows) {
		return {{.Type}}{}, local.ErrNotFound
	}
	if err != nil {
		return {{.Type}}{}, fmt.Errorf("{{.Package}}: get %s: %w", id, err)
	}
	rows := []{{.Type}}{ {{.Recv}} }
	if err := hydrate(ctx, src, ws, rows); err != nil {
		return {{.Type}}{}, err
	}
	return rows[0], nil
}

// inTx reads inside the caller's transaction, so an update sees its own
// uncommitted writes.
func inTx(tx *local.Tx, id local.ID) ({{.Type}}, error) {
	return get(tx.Context(), tx.Read(), tx.WorkspaceID(), id)
}

// Create writes a new {{.Type}} in a transaction of its own.
func (r *Repo) Create(ctx context.Context, opts ...Option) ({{.Type}}, error) {
	var out {{.Type}}
	err := r.ws.Commit(ctx, func(tx *local.Tx) error {
		var err error
		out, err = In(tx).Create(opts...)
		return err
	})
	if err != nil {
		return {{.Type}}{}, err
	}
	return out, nil
}

// Update applies the options to an existing {{.Type}} in a transaction of its
// own. An option returning an error rolls the transaction back and writes
// nothing.
func (r *Repo) Update(ctx context.Context, id local.ID, opts ...Option) ({{.Type}}, error) {
	var out {{.Type}}
	err := r.ws.Commit(ctx, func(tx *local.Tx) error {
		var err error
		out, err = In(tx).Update(id, opts...)
		return err
	})
	if err != nil {
		return {{.Type}}{}, err
	}
	return out, nil
}

// Create writes a new {{.Type}} inside the caller's transaction.
func (r *TxRepo) Create(opts ...Option) ({{.Type}}, error) {
	id := local.NewID()
	u := new{{.Type}}Update({{.Type}}{ {{.IDVar}}: id }, true)
	if err := applyOptions(u, opts); err != nil {
		return {{.Type}}{}, err
	}
	if err := u.emit(r.tx, id); err != nil {
		return {{.Type}}{}, err
	}
	r.tx.Notify(TopicChanged, local.EntityRef{Model: table, ID: id, Fields: u.touched})
	return inTx(r.tx, id)
}

// Update applies the options inside the caller's transaction.
//
// It returns the entity read back from the base table rather than from the read
// view, so that Update(id, Delete()) answers with the tombstoned entity instead
// of local.ErrNotFound.
func (r *TxRepo) Update(id local.ID, opts ...Option) ({{.Type}}, error) {
	before, err := inTx(r.tx, id)
	if err != nil {
		return {{.Type}}{}, err
	}
	u := new{{.Type}}Update(before, false)
	if err := applyOptions(u, opts); err != nil {
		return {{.Type}}{}, err
	}
	if err := u.emit(r.tx, id); err != nil {
		return {{.Type}}{}, err
	}
	r.tx.Notify(TopicChanged, local.EntityRef{Model: table, ID: id, Fields: u.touched})
	return inTx(r.tx, id)
}
`

const updateTemplate = generatedHeader + `

package {{.Package}}

import (
{{if .OpSets}}	"fmt"

{{end}}	"github.com/FelineStateMachine/allons/local"
)

// Option is one change to apply inside Create or Update. Options are ordinary
// values, so a command can build a slice of them and a helper can return one.
type Option func(*{{.Type}}Update) error

// {{.Type}}Update accumulates the changes one Create or Update will write.
//
// Each field is a namespace carrying exactly the verbs its replicated type
// admits: a counter has no Set, because assigning a counter is not commutative
// and two replicas assigning concurrently would silently lose one write; a set
// has no Set, because replacing a set wholesale is not an observed-remove
// operation. Choosing the wrong tag in schema/ therefore surfaces as a compile
// error at the call site rather than as a convergence bug months later
// (DESIGN.md §5.2, §7.3).
type {{.Type}}Update struct {
{{range .Fields}}{{if not (or .IsID .IsClock)}}	// {{.Name}} carries the ` + "`" + `{{.Kind}}` + "`" + ` verbs for {{$.Type}}.{{.Name}}.
	{{.Name}} {{.Verbs}}
{{end}}{{end}}
	current  {{.Type}}
	creating bool

	// touched names the fields this update changed, which travels in the
	// change event so a fragment can decide whether it needs to refresh.
	touched []string
{{range .Registers}}	set{{.Name}} *{{.GoType}}
{{end}}{{with .Tombstone}}	set{{.Name}} *{{.GoType}}
{{end}}{{range .Sets}}	add{{.Name}}    []{{.Elem}}
	remove{{.Name}} []{{.Elem}}
{{end}}{{range .Counters}}	inc{{.Name}} int64
{{end}}}

func new{{.Type}}Update(before {{.Type}}, creating bool) *{{.Type}}Update {
	u := &{{.Type}}Update{current: before, creating: creating}
{{range .Fields}}{{if not (or .IsID .IsClock)}}	u.{{.Name}} = {{.Verbs}}{u}
{{end}}{{end}}	return u
}

// Current returns the entity as it stood before this update, which is what
// validation that depends on the existing value reads. Inside Create it is the
// zero value carrying only the new identifier.
func (u *{{.Type}}Update) Current() {{.Type}} { return u.current }

// Creating reports whether this update is part of a Create.
func (u *{{.Type}}Update) Creating() bool { return u.creating }

func (u *{{.Type}}Update) touch(name string) { u.touched = append(u.touched, name) }

// applyOptions runs the options in order. An option that returns an error stops
// the sequence before anything is written and, because every mutation runs
// inside the caller's transaction, rolls back whatever else that transaction
// had done.
func applyOptions(u *{{.Type}}Update, opts []Option) error {
	for _, o := range opts {
		if o == nil {
			continue
		}
		if err := o(u); err != nil {
			return err
		}
	}
	return nil
}

// When applies the options only if cond holds, so a conditional edit needs no
// XxxIf variant per field.
func When(cond bool, opts ...Option) Option {
	return func(u *{{.Type}}Update) error {
		if !cond {
			return nil
		}
		return applyOptions(u, opts)
	}
}

// With runs fn against the pending update. It is just another Option, so the
// simple and advanced forms mix freely; returning an error from fn aborts the
// transaction.
func With(fn func(*{{.Type}}Update) error) Option {
	return func(u *{{.Type}}Update) error { return fn(u) }
}
{{range .Registers}}
// {{.Verbs}} is the verb namespace for {{$.Type}}.{{.Name}}, a ` + "`" + `{{.Kind}}` + "`" + ` field.
type {{.Verbs}} struct{ u *{{$.Type}}Update }

// Set replaces the value. The write records this transaction's clock and
// replica identifier alongside it, which is what a concurrent write on another
// device is compared against (DESIGN.md §7.3).
func (v {{.Verbs}}) Set(value {{.GoType}}) {
	v.u.set{{.Name}} = &value
	v.u.touch({{quote .Name}})
}

// Set{{.Name}} sets {{$.Type}}.{{.Name}}.
func Set{{.Name}}(value {{.GoType}}) Option {
	return func(u *{{$.Type}}Update) error {
		u.{{.Name}}.Set(value)
		return nil
	}
}
{{end}}
{{- with .Tombstone}}
// {{.Verbs}} is the verb namespace for {{$.Type}}.{{.Name}}, the delete flag.
type {{.Verbs}} struct{ u *{{$.Type}}Update }

// Delete tombstones the entity. Rows are never removed: a field update that
// raced with the delete still applies to the underlying column, so a later
// restore returns a merged record rather than a stale one (DESIGN.md §7.3).
func (v {{.Verbs}}) Delete() {
	deleted := true
	v.u.set{{.Name}} = &deleted
	v.u.touch({{quote .Name}})
}

// Restore clears the tombstone.
func (v {{.Verbs}}) Restore() {
	deleted := false
	v.u.set{{.Name}} = &deleted
	v.u.touch({{quote .Name}})
}

// Delete tombstones the entity.
func Delete() Option {
	return func(u *{{$.Type}}Update) error {
		u.{{.Name}}.Delete()
		return nil
	}
}

// Restore clears the tombstone.
func Restore() Option {
	return func(u *{{$.Type}}Update) error {
		u.{{.Name}}.Restore()
		return nil
	}
}
{{end}}
{{- range .Sets}}
// {{.Verbs}} is the verb namespace for {{$.Type}}.{{.Name}}, an observed-remove
// set. There is no Set: replacing a set wholesale would have to remove elements
// this replica has not observed, which is not an operation the type has.
type {{.Verbs}} struct{ u *{{$.Type}}Update }

// Add inserts elements. Adding one that is already present still records a
// fresh add-tag, which is what makes a concurrent remove lose (DESIGN.md §7.3).
func (v {{.Verbs}}) Add(values ...{{.Elem}}) {
	if len(values) == 0 {
		return
	}
	v.u.add{{.Name}} = append(v.u.add{{.Name}}, values...)
	v.u.touch({{quote .Name}})
}

// Remove marks the add-tags this replica can see. An add that has not arrived
// yet is untouched, so the element stays present — add-wins.
func (v {{.Verbs}}) Remove(values ...{{.Elem}}) {
	if len(values) == 0 {
		return
	}
	v.u.remove{{.Name}} = append(v.u.remove{{.Name}}, values...)
	v.u.touch({{quote .Name}})
}

// Add{{.Name}} adds elements to {{$.Type}}.{{.Name}}.
func Add{{.Name}}(values ...{{.Elem}}) Option {
	return func(u *{{$.Type}}Update) error {
		u.{{.Name}}.Add(values...)
		return nil
	}
}

// Remove{{.Name}} removes elements from {{$.Type}}.{{.Name}}.
func Remove{{.Name}}(values ...{{.Elem}}) Option {
	return func(u *{{$.Type}}Update) error {
		u.{{.Name}}.Remove(values...)
		return nil
	}
}
{{end}}
{{- range .Counters}}
// {{.Verbs}} is the verb namespace for {{$.Type}}.{{.Name}}, a PN-counter.
type {{.Verbs}} struct{ u *{{$.Type}}Update }

// Inc adds to the counter; pass a negative number to subtract. There is no Set,
// because two replicas assigning concurrently would lose one of the two writes
// and no tie-break can recover it (DESIGN.md §7.3).
func (v {{.Verbs}}) Inc(n int64) {
	if n == 0 {
		return
	}
	v.u.inc{{.Name}} += n
	v.u.touch({{quote .Name}})
}

// Inc{{.Name}} adds n to {{$.Type}}.{{.Name}}.
func Inc{{.Name}}(n int64) Option {
	return func(u *{{$.Type}}Update) error {
		u.{{.Name}}.Inc(n)
		return nil
	}
}
{{end}}
// emit turns the accumulated changes into operations.
//
// This is the whole write path, and there is no other one. A repository does
// not INSERT or UPDATE a row: it builds a payload, calls Emit, and the reducer
// writes (DESIGN.md rule 2, §7.4). The row this method's caller reads back
// afterwards is reduced state, not something written alongside it — which is why
// a Commit that returns has state a peer applying the same operations arrives at.
//
// The refusal that matters here is the fast path: we already know the answer, so
// writing the row directly *and* appending the operation would be quicker. That
// is two writers, and the moment they disagree about anything one replica is
// wrong with nothing to detect it short of a fingerprint mismatch.
func (u *{{.Type}}Update) emit(tx *local.Tx, id local.ID) error {
	p := Payload{ID: id}
{{range .OpRegisters}}{{if not .Deprecated}}	p.{{.Name}} = u.set{{.Name}}
{{end}}{{end}}{{range .OpCounters}}{{if not .Deprecated}}	if u.inc{{.Name}} != 0 {
		delta := u.inc{{.Name}}
		p.{{.Name}} = &delta
	}
{{end}}{{end}}{{range .OpSets}}{{if not .Deprecated}}	p.Add{{.Name}} = u.add{{.Name}}
	for _, element := range u.remove{{.Name}} {
		// A remove names the add-tags this replica has *observed*, never the
		// element. An add that has not reached this device is not named, so it
		// survives the remove and the element stays present — add-wins
		// (DESIGN.md §7.3).
		observed, err := observedTags(tx, {{.SideConst}}, id, element)
		if err != nil {
			return err
		}
		p.Remove{{.Name}} = append(p.Remove{{.Name}}, SetRemoval{Element: element, Tags: observed})
	}
{{end}}{{end}}
	changed := {{.ChangedExpr}}

	// A create is always an operation: it is what brings the entity into
	// existence and fixes its creation clock. An update that carries nothing is
	// not one — appending it would put a row in every peer's log for a form
	// somebody opened and closed.
	if u.creating || changed {
		kind := KindUpdate
		if u.creating {
			kind = KindCreate
		}
		if _, err := tx.Emit(kind, p.Encode()); err != nil {
			return err
		}
	}
{{with .OpTombstone}}
	// The delete flag travels as its own operation, so that a field edit racing
	// a delete orders independently of it (DESIGN.md §7.3).
	if u.set{{.Name}} != nil {
		if _, err := tx.Emit(KindDelete, DeletePayload{ID: id, Deleted: *u.set{{.Name}}}.Encode()); err != nil {
			return err
		}
	}
{{end}}	return nil
}
{{if .OpSets}}
// observedTags reads the add-tags this replica currently holds for one element.
//
// Reading them when the operation is *authored* rather than when it is applied
// is the entire content of "observed-remove": the set of tags is fixed at
// authoring time and travels in the payload, so every replica removes exactly
// what this author could see and nothing else. Deciding it at apply time would
// make the result depend on what had arrived where, which is divergence.
//
// The order is the tag's own, so that two authors with the same observed set
// produce the same bytes.
func observedTags(tx *local.Tx, elementTable string, id local.ID, element string) ([][]byte, error) {
	stmt := "SELECT tag FROM " + elementTable +
		" WHERE workspace_id = ? AND id = ? AND element = ? AND removed = 0" +
		" ORDER BY tag"
	rows, err := tx.Query(stmt, tx.WorkspaceID(), id, element)
	if err != nil {
		return nil, fmt.Errorf("{{.Package}}: read add-tags: %w", err)
	}
	defer rows.Close()

	var out [][]byte
	for rows.Next() {
		var tag []byte
		if err := rows.Scan(&tag); err != nil {
			return nil, fmt.Errorf("{{.Package}}: read add-tags: %w", err)
		}
		out = append(out, tag)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("{{.Package}}: read add-tags: %w", err)
	}
	return out, nil
}
{{end}}`

const queryTemplate = generatedHeader + `

package {{.Package}}

import (
	"context"
	"fmt"

	"github.com/FelineStateMachine/allons/local"
)

// Predicate is one condition in a Where clause.
type Predicate = local.Predicate

// Order is one ORDER BY term.
type Order = local.Order

// Cursor is an opaque keyset position, safe to round-trip through a URL.
type Cursor = local.Cursor

// The field namespaces every predicate hangs off. The names are mechanical
// rather than invented, so editor completion finds them and nobody has to
// remember whether the predicate for a boolean is called Is or Eq
// (DESIGN.md §5.1).
//
// Each carries only the operators its column shape admits: a set has Has and
// Empty but no Contains, and a clock has Before and After but no HasPrefix.
var (
{{range .QueryVars}}	// {{.Name}} filters on {{$.Type}}.{{.Name}} ({{.Kind}}).
	{{.Name}} = {{.QueryInit}}
{{end}})

// And matches rows satisfying every predicate. Where already ands its
// arguments; this is for building one compound predicate to pass elsewhere.
func And(p ...Predicate) Predicate { return local.And(p...) }

// Or matches rows satisfying any of the predicates.
func Or(p ...Predicate) Predicate { return local.Or(p...) }

// Not negates a predicate.
func Not(p Predicate) Predicate { return local.Not(p) }

// Query is a single-model query over {{.Table}}.
//
// It reads the base table rather than the read view, so tombstoned rows are
// included unless the caller excludes them — Where(Deleted.Eq(false)). That is
// the honest default: a predicate the caller can see is better than a filter
// baked into a view they cannot address (DESIGN.md §5.1).
type Query struct {
	src    local.ReadDB
	ws     local.WorkspaceID
	preds  []Predicate
	orders []Order
	limit  int
}

// Query starts a query over the workspace's read pool, whose connections are
// opened with PRAGMA query_only=ON (DESIGN.md §3.2a).
func (r *Repo) Query() *Query {
	return &Query{src: r.ws.Read(), ws: r.ws.ID()}
}

// Query starts a query scoped to the caller's transaction, so a validation read
// observes that transaction's own uncommitted writes.
func (r *TxRepo) Query() *Query {
	return &Query{src: r.tx.Read(), ws: r.tx.WorkspaceID()}
}

// Where ands the predicates into the query.
func (q *Query) Where(p ...Predicate) *Query {
	q.preds = append(q.preds, p...)
	return q
}

// OrderBy appends ordering terms, outermost first.
func (q *Query) OrderBy(o ...Order) *Query {
	q.orders = append(q.orders, o...)
	return q
}

// Limit caps the number of rows. Zero means no limit.
func (q *Query) Limit(n int) *Query {
	q.limit = n
	return q
}

func (q *Query) builder() *local.QueryBuilder {
	return local.NewQueryBuilder(table, selectColumns).
		Where(q.preds...).
		OrderBy(q.orders...).
		Limit(q.limit)
}

// All runs the query.
func (q *Query) All(ctx context.Context) ([]{{.Type}}, error) {
	stmt, args := q.builder().Build(q.ws)
	return q.run(ctx, stmt, args)
}

// One returns the first matching row, or local.ErrNotFound.
func (q *Query) One(ctx context.Context) ({{.Type}}, error) {
	stmt, args := q.builder().Limit(1).Build(q.ws)
	rows, err := q.run(ctx, stmt, args)
	if err != nil {
		return {{.Type}}{}, err
	}
	if len(rows) == 0 {
		return {{.Type}}{}, local.ErrNotFound
	}
	return rows[0], nil
}

// Count returns how many rows match. Ordering and limit do not affect a count
// and are dropped.
func (q *Query) Count(ctx context.Context) (int64, error) {
	stmt, args := q.builder().BuildCount(q.ws)
	var n int64
	if err := q.src.QueryRowContext(ctx, stmt, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("{{.Package}}: count: %w", err)
	}
	return n, nil
}

// Page returns one keyset window, n rows at a time.
//
// The query's own ordering is the page key, with the identifier appended as a
// final tie-break: without one, two rows sharing an ordering value could be
// skipped or repeated across a page boundary. Pass the previous page's Next
// back in; the empty cursor starts at the beginning (DESIGN.md §5.1).
func (q *Query) Page(ctx context.Context, c Cursor, n int) (local.Page[{{.Type}}], error) {
	var page local.Page[{{.Type}}]
	if n <= 0 {
		n = 50
	}

	key, err := local.DecodeCursor(c)
	if err != nil {
		return page, err
	}
	after, err := local.CursorPredicate(q.orders, {{quote .IDColumn}}, key)
	if err != nil {
		return page, err
	}

	// The ordering values come back beside the row, so the next cursor is built
	// without a second read.
	cols := selectColumns
	for _, o := range q.orders {
		cols += ", " + o.Column()
	}
	b := local.NewQueryBuilder(table, cols).
		Where(q.preds...).
		Where(after).
		OrderBy(q.orders...).
		OrderBy({{.IDField}}.Asc()).
		Limit(n + 1)
	stmt, args := b.Build(q.ws)

	res, err := q.src.QueryContext(ctx, stmt, args...)
	if err != nil {
		return page, fmt.Errorf("{{.Package}}: page: %w", err)
	}
	defer res.Close()

	var last local.CursorKey
	for res.Next() {
		if len(page.Items) == n {
			// The extra row exists only to answer "is there more".
			page.More = true
			break
		}
		values := make([]any, len(q.orders))
		dest := make([]any, len(q.orders))
		for i := range values {
			dest[i] = &values[i]
		}
		{{.Recv}}, err := scan{{.Type}}(res, dest...)
		if err != nil {
			return local.Page[{{.Type}}]{}, fmt.Errorf("{{.Package}}: page: %w", err)
		}
		page.Items = append(page.Items, {{.Recv}})
		last = local.CursorKey{Values: values, ID: {{.Recv}}.{{.IDVar}}}
	}
	if err := res.Err(); err != nil {
		return local.Page[{{.Type}}]{}, fmt.Errorf("{{.Package}}: page: %w", err)
	}
	if page.More {
		if page.Next, err = local.EncodeCursor(last); err != nil {
			return local.Page[{{.Type}}]{}, err
		}
	}
	if err := hydrate(ctx, q.src, q.ws, page.Items); err != nil {
		return local.Page[{{.Type}}]{}, err
	}
	return page, nil
}

func (q *Query) run(ctx context.Context, stmt string, args []any) ([]{{.Type}}, error) {
	res, err := q.src.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("{{.Package}}: query: %w", err)
	}
	defer res.Close()

	var out []{{.Type}}
	for res.Next() {
		{{.Recv}}, err := scan{{.Type}}(res)
		if err != nil {
			return nil, fmt.Errorf("{{.Package}}: query: %w", err)
		}
		out = append(out, {{.Recv}})
	}
	if err := res.Err(); err != nil {
		return nil, fmt.Errorf("{{.Package}}: query: %w", err)
	}
	if err := hydrate(ctx, q.src, q.ws, out); err != nil {
		return nil, err
	}
	return out, nil
}
`
