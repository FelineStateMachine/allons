package codegen

import (
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// The database shape is modelled structurally rather than as text, because the
// migration diff has to answer "which columns are new" and a textual diff of
// two CREATE TABLE statements answers "the whole thing changed" the moment one
// column name grows a character.
//
// Only the subset of DDL this generator emits is modelled. That is deliberate:
// a migration containing something outside the subset is a hand edit, and the
// replay in sqlparse.go rejects it rather than guessing.

// column is one column of a generated table.
type column struct {
	Name string
	Type string // TEXT, INTEGER, REAL, BLOB — STRICT accepts nothing else
	// Extra is everything after the type: "NOT NULL DEFAULT 0" and friends.
	// It participates in the diff, so a constraint change is visible.
	Extra string
}

func (c column) def() string {
	if c.Extra == "" {
		return c.Name + " " + c.Type
	}
	return c.Name + " " + c.Type + " " + c.Extra
}

// table is one generated table.
type table struct {
	Name       string
	Columns    []column
	PrimaryKey []string
}

func (t *table) column(name string) (column, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return column{}, false
}

// object is a view, index, or trigger: something derived, identified by name,
// and replaceable by dropping and recreating it. None of them holds data, which
// is why the additive-only rule does not reach them.
type object struct {
	Kind string // "view" | "index" | "trigger" | "table" (an FTS5 virtual table)
	Name string
	SQL  string // the full CREATE statement, without its terminator
}

// image is the database shape a set of migrations produces.
type image struct {
	tables      map[string]*table
	tableOrder  []string
	objects     map[string]object
	objectOrder []string
}

func newImage() *image {
	return &image{tables: map[string]*table{}, objects: map[string]object{}}
}

func (im *image) addTable(t *table) {
	if _, dup := im.tables[t.Name]; !dup {
		im.tableOrder = append(im.tableOrder, t.Name)
	}
	im.tables[t.Name] = t
}

func (im *image) addObject(o object) {
	if _, dup := im.objects[o.Name]; !dup {
		im.objectOrder = append(im.objectOrder, o.Name)
	}
	im.objects[o.Name] = o
}

func (im *image) dropObject(name string) {
	if _, ok := im.objects[name]; !ok {
		return
	}
	delete(im.objects, name)
	for i, n := range im.objectOrder {
		if n == name {
			im.objectOrder = append(im.objectOrder[:i], im.objectOrder[i+1:]...)
			break
		}
	}
}

// statements renders the whole image as the create-from-nothing DDL that both
// gen/schema.sql and the first migration carry.
func (im *image) statements() []string {
	var out []string
	for _, name := range im.tableOrder {
		out = append(out, createTable(im.tables[name]))
	}
	for _, name := range im.objectOrder {
		out = append(out, im.objects[name].SQL)
	}
	return out
}

// ── desired shape ───────────────────────────────────────────────────────────

// desiredImage computes the database the parsed schema asks for.
func desiredImage(models []local.Model) *image {
	im := newImage()
	for _, m := range models {
		modelTables(im, m)
	}
	for _, m := range models {
		modelObjects(im, m)
	}
	return im
}

// modelTables emits the model's own table plus one side table per set and
// counter field (DESIGN.md §6.2).
func modelTables(im *image, m local.Model) {
	t := &table{
		Name: m.Table,
		Columns: []column{
			{Name: "workspace_id", Type: "BLOB", Extra: "NOT NULL"},
			{Name: "id", Type: "BLOB", Extra: "NOT NULL"},
		},
		PrimaryKey: []string{"workspace_id", "id"},
	}
	var createdCol, updatedCol *column
	var sides []*table
	for _, f := range m.Fields {
		switch f.Kind {
		case local.KindID:
			// The primary key is already there under its canonical name.
			continue
		case local.KindCreated:
			createdCol = &column{Name: f.Column, Type: "INTEGER", Extra: "NOT NULL DEFAULT 0"}
			continue
		case local.KindUpdated:
			updatedCol = &column{Name: f.Column, Type: "INTEGER", Extra: "NOT NULL DEFAULT 0"}
			continue
		case local.KindORSet:
			sides = append(sides, elementTable(m, f))
			continue
		case local.KindCounter:
			sides = append(sides, counterTable(m, f))
			continue
		}

		// Every value column is NOT NULL with the Go zero as its default.
		//
		// DESIGN.md §6.2 sketches these as nullable, and that is a trap: a
		// field no replica has written would store NULL, and `pinned = 0` is
		// NULL rather than true in SQL, so Pinned.Eq(false) would silently
		// match nothing. "Never written" is already carried by <col>_hlc = 0 —
		// that is what the metadata column is for — and encoding the same fact
		// twice is what produces the bug. Keeping the column NOT NULL also
		// keeps it indexable, where a COALESCE in the view would defeat the
		// partial indexes emitted below.
		col := column{Name: f.Column, Type: f.SQLType, Extra: "NOT NULL DEFAULT " + sqlZero(f)}
		t.Columns = append(t.Columns, col)
		if f.Kind.NeedsLWWMetadata() {
			// The (hlc, replica) pair every register-shaped merge compares
			// against (DESIGN.md §7.3). DEFAULT 0 rather than a bare NOT NULL
			// so that the column can also arrive via ALTER TABLE ADD COLUMN,
			// which SQLite refuses without a default.
			t.Columns = append(t.Columns,
				column{Name: metaPrefix(f) + "_hlc", Type: "INTEGER", Extra: "NOT NULL DEFAULT 0"},
				column{Name: metaPrefix(f) + "_rep", Type: "BLOB"},
			)
		}
	}
	if createdCol != nil {
		t.Columns = append(t.Columns, *createdCol)
	}
	if updatedCol != nil {
		t.Columns = append(t.Columns, *updatedCol)
	}
	// The model's own table first, so a reader meets the entity before its
	// side tables.
	im.addTable(t)
	for _, s := range sides {
		im.addTable(s)
	}
}

// elementTable is the observed-remove set's storage: one row per (element,
// add-tag), with removal recorded as a tombstoned tag so that a concurrent add
// wins (DESIGN.md §7.3).
func elementTable(m local.Model, f local.Field) *table {
	return &table{
		Name: setTable(m, f),
		Columns: []column{
			{Name: "workspace_id", Type: "BLOB", Extra: "NOT NULL"},
			{Name: "id", Type: "BLOB", Extra: "NOT NULL"},
			{Name: "element", Type: f.SQLType, Extra: "NOT NULL"},
			{Name: "tag", Type: "BLOB", Extra: "NOT NULL"},
			{Name: "removed", Type: "INTEGER", Extra: "NOT NULL DEFAULT 0"},
			{Name: "hlc", Type: "INTEGER", Extra: "NOT NULL DEFAULT 0"},
		},
		PrimaryKey: []string{"workspace_id", "id", "element", "tag"},
	}
}

// counterTable is the PN-counter's per-replica accumulation. Two columns rather
// than one signed total because subtraction has to commute with addition
// arriving out of order.
func counterTable(m local.Model, f local.Field) *table {
	return &table{
		Name: setTable(m, f),
		Columns: []column{
			{Name: "workspace_id", Type: "BLOB", Extra: "NOT NULL"},
			{Name: "id", Type: "BLOB", Extra: "NOT NULL"},
			{Name: "replica_id", Type: "BLOB", Extra: "NOT NULL"},
			{Name: "pos", Type: "INTEGER", Extra: "NOT NULL DEFAULT 0"},
			{Name: "neg", Type: "INTEGER", Extra: "NOT NULL DEFAULT 0"},
		},
		PrimaryKey: []string{"workspace_id", "id", "replica_id"},
	}
}

// sqlZero is the field's Go zero value written as a SQL literal.
//
// It is chosen per Go type rather than per column type, because an identifier
// column's zero is sixteen zero bytes, not the empty blob: local.ID.Scan
// rejects anything that is not sixteen bytes long, so x” would turn "nobody
// set this" into a scan failure.
func sqlZero(f local.Field) string {
	switch f.GoType {
	case "local.ID":
		return "x'" + strings.Repeat("00", 16) + "'"
	}
	switch f.SQLType {
	case "TEXT":
		return "''"
	case "REAL":
		return "0.0"
	case "BLOB":
		return "x''"
	default:
		return "0"
	}
}

// setTable names a field's side table.
func setTable(m local.Model, f local.Field) string { return m.Table + "_" + snake(f.Name) }

// readView names the model's read view.
func readView(m local.Model) string { return m.Table + "_v" }

func modelObjects(im *image, m local.Model) {
	// The partial index that makes "which elements are live" an index seek
	// rather than a scan over every add-tag ever issued.
	for _, f := range m.Fields {
		if f.Kind != local.KindORSet {
			continue
		}
		name := setTable(m, f) + "_live"
		im.addObject(object{
			Kind: "index", Name: name,
			SQL: fmt.Sprintf("CREATE INDEX %s ON %s(workspace_id, id, element) WHERE removed = 0",
				name, setTable(m, f)),
		})
	}

	im.addObject(object{Kind: "view", Name: readView(m), SQL: viewSQL(m)})

	for _, idx := range m.Indexes {
		if idx.Using == "fts5" {
			ftsObjects(im, m, idx)
			continue
		}
		unique := ""
		if idx.Unique {
			unique = "UNIQUE "
		}
		sql := fmt.Sprintf("CREATE %sINDEX %s ON %s(%s)", unique, idx.Name, idx.Table, strings.Join(idx.Columns, ", "))
		if idx.Where != "" {
			sql += " WHERE " + idx.Where
		}
		im.addObject(object{Kind: "index", Name: idx.Name, SQL: sql})
	}
}

// viewSQL renders the read view: tombstoned rows hidden, counters folded, set
// fields left out because they are many rows rather than one column
// (DESIGN.md §6.2).
//
// The view also carries the delete flag itself, which §6.2's sketch omits. It
// costs nothing — inside the view the value is always 0 — and it is what lets
// the documented `Deleted.Eq(false)` predicate name a real column instead of
// failing at runtime.
func viewSQL(m local.Model) string {
	var cols []string
	cols = append(cols, "v.workspace_id", "v.id")
	var tombstone string
	for _, f := range m.Fields {
		if f.Deprecated {
			// Deprecated columns stay in the table forever but leave the view,
			// which is what removes them from sqlc and from generated Go
			// without anyone maintaining a suppression list (DESIGN.md §5.3).
			continue
		}
		switch f.Kind {
		case local.KindID:
		case local.KindORSet:
		case local.KindCounter:
			cols = append(cols, fmt.Sprintf(
				"(SELECT COALESCE(SUM(pos) - SUM(neg), 0) FROM %s c WHERE c.workspace_id = v.workspace_id AND c.id = v.id) AS %s",
				setTable(m, f), f.Column))
		default:
			if f.Kind == local.KindTombstone {
				tombstone = f.Column
			}
			cols = append(cols, "v."+f.Column)
		}
	}
	sql := "CREATE VIEW " + readView(m) + " AS\nSELECT " + strings.Join(cols, ",\n       ") +
		"\nFROM " + m.Table + " v"
	if tombstone != "" {
		sql += "\nWHERE v." + tombstone + " = 0"
	}
	return sql
}

// ftsObjects emits an external-content FTS5 table plus the three triggers that
// keep it in step with the model table. External content rather than a copy so
// the text is stored once; the triggers rather than repository code so that a
// row written by a merge in 0.0.2 indexes itself.
func ftsObjects(im *image, m local.Model, idx local.Index) {
	cols := make([]string, len(idx.Columns))
	for i, c := range idx.Columns {
		cols[i] = strings.Fields(c)[0]
	}
	list := strings.Join(cols, ", ")

	im.addObject(object{
		Kind: "table", Name: idx.Name,
		SQL: fmt.Sprintf("CREATE VIRTUAL TABLE %s USING fts5(%s, content='%s', content_rowid='rowid')",
			idx.Name, list, m.Table),
	})

	newVals := make([]string, len(cols))
	oldVals := make([]string, len(cols))
	for i, c := range cols {
		newVals[i] = "new." + c
		oldVals[i] = "old." + c
	}
	insert := fmt.Sprintf("INSERT INTO %s(rowid, %s) VALUES (new.rowid, %s);", idx.Name, list, strings.Join(newVals, ", "))
	remove := fmt.Sprintf("INSERT INTO %s(%s, rowid, %s) VALUES ('delete', old.rowid, %s);", idx.Name, idx.Name, list, strings.Join(oldVals, ", "))

	im.addObject(object{Kind: "trigger", Name: idx.Name + "_ai",
		SQL: fmt.Sprintf("CREATE TRIGGER %s_ai AFTER INSERT ON %s BEGIN\n  %s\nEND", idx.Name, m.Table, insert)})
	im.addObject(object{Kind: "trigger", Name: idx.Name + "_ad",
		SQL: fmt.Sprintf("CREATE TRIGGER %s_ad AFTER DELETE ON %s BEGIN\n  %s\nEND", idx.Name, m.Table, remove)})
	im.addObject(object{Kind: "trigger", Name: idx.Name + "_au",
		SQL: fmt.Sprintf("CREATE TRIGGER %s_au AFTER UPDATE ON %s BEGIN\n  %s\n  %s\nEND", idx.Name, m.Table, remove, insert)})
}

// ── rendering ───────────────────────────────────────────────────────────────

// createTable renders a table with its columns aligned, because a schema file
// is read far more often than it is written.
func createTable(t *table) string {
	width := 0
	for _, c := range t.Columns {
		if len(c.Name) > width {
			width = len(c.Name)
		}
	}
	typeWidth := 0
	for _, c := range t.Columns {
		if len(c.Type) > typeWidth {
			typeWidth = len(c.Type)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (\n", t.Name)
	for _, c := range t.Columns {
		fmt.Fprintf(&b, "  %-*s %s", width, c.Name, c.Type)
		if c.Extra != "" {
			fmt.Fprintf(&b, "%*s %s", typeWidth-len(c.Type), "", c.Extra)
		}
		b.WriteString(",\n")
	}
	fmt.Fprintf(&b, "  PRIMARY KEY (%s)\n) STRICT", strings.Join(t.PrimaryKey, ", "))
	return b.String()
}

// addColumn renders the additive ALTER that brings an existing table up to date.
func addColumn(tableName string, c column) string {
	return "ALTER TABLE " + tableName + " ADD COLUMN " + c.def()
}

// schemaSQL renders the consolidated DDL that becomes gen/schema.sql — sqlc's
// only schema input (DESIGN.md §5.2).
func schemaSQL(im *image) string {
	var b strings.Builder
	b.WriteString("-- Code generated by allons. DO NOT EDIT.\n")
	b.WriteString("--\n")
	b.WriteString("-- The consolidated domain schema: every table, view, index, and trigger the\n")
	b.WriteString("-- current schema/ directory asks for, as one create-from-nothing script.\n")
	b.WriteString("-- Applying it is never how a real database is built — migrations/ does that,\n")
	b.WriteString("-- additively and in order. This file exists so that sqlc has one input and so\n")
	b.WriteString("-- that a reader can see the whole shape without replaying history.\n")
	for _, s := range im.statements() {
		b.WriteString("\n")
		b.WriteString(s)
		b.WriteString(";\n")
	}
	return b.String()
}
