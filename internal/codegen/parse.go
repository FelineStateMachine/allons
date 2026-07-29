package codegen

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// The schema directory is read with go/ast alone. Full type resolution via
// go/types would let the author alias `type Title = string`, but it would also
// make the generator refuse to run whenever the package does not type-check —
// which, during the edit that motivated the regeneration, is most of the time.
// A declaration-only package parsed syntactically keeps `allons dev` responsive
// and keeps the error the author sees pointing at their tag rather than at an
// unrelated compile failure (DESIGN.md §17.2).

// ParseDir reads a schema/ directory and returns one descriptor per struct
// carrying at least one `local:` tag. Models come back sorted by name so that
// every downstream artifact — DDL, migrations, the schema hash — is a pure
// function of the directory's contents rather than of readdir order.
//
// dir is used verbatim in diagnostics, so pass the path the author typed.
func ParseDir(dir string) ([]local.Model, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, errf(
			fmt.Sprintf("cannot read the schema directory %s: %v", dir, err),
			"Create schema/ and declare at least one struct with `local:` tags.",
		)
	}

	fset := token.NewFileSet()
	var files []*ast.File
	var names []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			// go/parser errors already carry file:line; pass the position
			// through rather than re-deriving it.
			return nil, parseSyntaxError(err, path)
		}
		files = append(files, f)
		names = append(names, path)
	}
	if len(files) == 0 {
		return nil, errf(
			fmt.Sprintf("the schema directory %s contains no Go files", dir),
			"Declare a struct whose fields carry `local:` tags; the tags are the whole signal.",
		)
	}

	p := &schemaParser{fset: fset}
	for i, f := range files {
		if err := p.file(names[i], f); err != nil {
			return nil, err
		}
	}
	if err := p.attachIndexes(); err != nil {
		return nil, err
	}
	if err := p.validateProject(); err != nil {
		return nil, err
	}

	sort.Slice(p.models, func(i, j int) bool { return p.models[i].Name < p.models[j].Name })
	return p.models, nil
}

// schemaParser accumulates models across the directory's files, because an
// index directive may name a table declared in a different file.
type schemaParser struct {
	fset    *token.FileSet
	models  []local.Model
	pos     map[string]token.Position // "Model" and "Model.Field" → declaration site
	indexes []pendingIndex
}

type pendingIndex struct {
	idx local.Index
	pos token.Position
}

func (p *schemaParser) at(key string) token.Position { return p.pos[key] }

func (p *schemaParser) record(key string, pos token.Pos) {
	if p.pos == nil {
		p.pos = map[string]token.Position{}
	}
	p.pos[key] = p.fset.Position(pos)
}

func (p *schemaParser) file(path string, f *ast.File) error {
	// Index directives are free-floating comments in the example (DESIGN.md
	// §4.1), so every comment group in the file is a candidate, not just doc
	// comments attached to a declaration.
	for _, cg := range f.Comments {
		for i, line := range directiveLines(cg) {
			if !strings.HasPrefix(line, "+allons:index") {
				continue
			}
			idx, err := parseIndexDirective(line)
			if err != nil {
				pos := p.fset.Position(cg.Pos())
				return at(rel(path), pos.Line+i, err.Cause, err.Action)
			}
			p.indexes = append(p.indexes, pendingIndex{idx: idx, pos: p.fset.Position(cg.Pos())})
		}
	}

	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			doc := ts.Doc
			if doc == nil && len(gd.Specs) == 1 {
				doc = gd.Doc
			}
			m, err := p.model(path, ts, st, doc)
			if err != nil {
				return err
			}
			if m != nil {
				p.models = append(p.models, *m)
			}
		}
	}
	return nil
}

// model builds one descriptor, or returns nil when the struct carries no
// `local:` tags at all — a schema package may hold plain helper types.
func (p *schemaParser) model(path string, ts *ast.TypeSpec, st *ast.StructType, doc *ast.CommentGroup) (*local.Model, error) {
	file := rel(path)
	name := ts.Name.Name

	if reason, taken := reservedModelNames[name]; taken {
		pos := p.fset.Position(ts.Pos())
		return nil, at(file, pos.Line,
			fmt.Sprintf("a model cannot be called %s — the generated package already declares that name for %s",
				name, reason),
			"Rename the struct. The table and topic can keep the old spelling with\n"+
				"+allons:model table=... topic=..., so nothing about the data changes.")
	}

	var fields []local.Field
	tagged := false
	for _, af := range st.Fields.List {
		if af.Tag == nil {
			continue
		}
		tag, err := structTag(af.Tag.Value)
		if err != nil {
			pos := p.fset.Position(af.Tag.Pos())
			return nil, at(file, pos.Line,
				fmt.Sprintf("the struct tag on %s is not a valid Go struct tag", name),
				"Write it as a back-quoted string, for example `local:\"lww\"`.")
		}
		kindStr, ok := tag.Lookup("local")
		if !ok {
			continue
		}
		tagged = true
		if len(af.Names) != 1 {
			pos := p.fset.Position(af.Pos())
			return nil, at(file, pos.Line,
				fmt.Sprintf("a `local:` tag on %s covers %d names at once", name, len(af.Names)),
				"Declare one replicated field per line so each one gets its own column.")
		}
		fieldName := af.Names[0].Name
		pos := p.fset.Position(af.Pos())

		kind, kerr := local.ParseKind(kindStr)
		if kerr != nil {
			// ParseKind's message is already cause-then-valid-kinds, which is
			// exactly the §14.6 shape and the §17.2 console output.
			cause, action, _ := strings.Cut(kerr.Error(), "\n")
			return nil, at(file, pos.Line, cause, strings.TrimSpace(action))
		}

		goType := p.typeString(af.Type)
		f, ferr := buildField(fieldName, kind, goType)
		if ferr != nil {
			return nil, at(file, pos.Line, ferr.Cause, ferr.Action)
		}
		f.Deprecated = hasDirective(af.Doc, "+allons:deprecated") || hasDirective(af.Comment, "+allons:deprecated")

		p.record(name+"."+fieldName, af.Pos())
		fields = append(fields, f)
	}
	if !tagged {
		return nil, nil
	}

	m := local.Model{Name: name, Fields: fields}
	table := pluralize(snake(name))
	topic := ""
	for i, line := range directiveLines(doc) {
		if !strings.HasPrefix(line, "+allons:model") {
			continue
		}
		for _, kv := range strings.Fields(strings.TrimPrefix(line, "+allons:model")) {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || v == "" {
				pos := p.fset.Position(doc.Pos())
				return nil, at(file, pos.Line+i,
					fmt.Sprintf("the +allons:model directive on %s has a setting %q that is not key=value", name, kv),
					"Write `+allons:model table=notes topic=local:notes-changed`; both settings are optional.")
			}
			switch k {
			case "table":
				table = v
			case "topic":
				topic = v
			default:
				pos := p.fset.Position(doc.Pos())
				return nil, at(file, pos.Line+i,
					fmt.Sprintf("the +allons:model directive on %s sets an unknown key %q", name, k),
					"The directive accepts table= and topic= only.")
			}
		}
	}
	m.Table = table
	m.Package = table
	m.Topic = topic
	if m.Topic == "" {
		m.Topic = local.TopicFor(table)
	}

	p.record(name, ts.Pos())
	if err := p.validateModel(file, m); err != nil {
		return nil, err
	}
	return &m, nil
}

// typeString renders a field's declared type exactly as written, which is what
// local.Field.GoType stores and what the canonical descriptor hashes.
func (p *schemaParser) typeString(e ast.Expr) string {
	var b strings.Builder
	if err := printer.Fprint(&b, p.fset, e); err != nil {
		return "?"
	}
	return b.String()
}

// buildField applies the type mapping and the per-kind rules. It is separate
// from the AST walk so that the rules can be read as a list.
func buildField(name string, kind local.Kind, goType string) (local.Field, *Error) {
	f := local.Field{Name: name, Kind: kind, GoType: goType}
	f.Column = columnFor(name, kind)

	switch kind {
	case local.KindID:
		if goType != "local.ID" {
			return f, wrongType(name, kind, goType, "local.ID")
		}
		f.SQLType = "BLOB"

	case local.KindCreated, local.KindUpdated:
		if goType != "local.HLC" {
			return f, wrongType(name, kind, goType, "local.HLC")
		}
		f.SQLType = "INTEGER"

	case local.KindTombstone:
		if goType != "bool" {
			return f, wrongType(name, kind, goType, "bool")
		}
		f.SQLType = "INTEGER"

	case local.KindCounter:
		if goType != "int64" {
			return f, wrongType(name, kind, goType, "int64")
		}
		f.SQLType = "INTEGER"

	case local.KindBlob:
		if goType != "local.Blob" {
			return f, wrongType(name, kind, goType, "local.Blob")
		}
		f.SQLType = "BLOB"

	case local.KindORSet:
		elem, ok := strings.CutPrefix(goType, "[]")
		if !ok {
			return f, &Error{
				Cause:  fmt.Sprintf("field %s is tagged `orset` but its type %s is not a slice", name, goType),
				Action: "An observed-remove set needs an element type; declare it as []string.",
			}
		}
		if elem != "string" {
			return f, &Error{
				Cause:  fmt.Sprintf("field %s is tagged `orset` with element type %s", name, elem),
				Action: "Only []string sets are replicated in this release; encode richer elements as strings.",
			}
		}
		f.Elem = elem
		f.SQLType = "TEXT"

	case local.KindLWW:
		sqlType, ok := scalarSQLType(goType)
		if !ok {
			return f, &Error{
				Cause: fmt.Sprintf("field %s is tagged `lww` but %s has no STRICT column type", name, goType),
				Action: "A last-writer-wins register must be string, bool, int, int64, float64, " +
					"local.ID, or local.HLC. Use `orset` for a slice or `blob` for an attachment.",
			}
		}
		f.SQLType = sqlType

	case local.KindCustom:
		// A custom field is merged by a hand-written reducer declared with
		// +allons:op (DESIGN.md §5.3). Reducers arrive with the operation log,
		// so accepting the tag now would emit a field no verb can write.
		return f, &Error{
			Cause:  fmt.Sprintf("field %s is tagged `custom`, which needs a hand-written reducer", name),
			Action: "Custom reducers arrive with the operation log; tag the field `lww` for now.",
		}

	default:
		return f, &Error{
			Cause:  fmt.Sprintf("field %s has CRDT kind %q, which the generator cannot materialize", name, kind),
			Action: "Use one of: id lww orset counter tombstone blob created updated.",
		}
	}
	return f, nil
}

func wrongType(name string, kind local.Kind, got, want string) *Error {
	return &Error{
		Cause:  fmt.Sprintf("field %s is tagged `%s` but its type is %s", name, kind, got),
		Action: fmt.Sprintf("A `%s` field must be declared %s.", kind, want),
	}
}

// scalarSQLType maps a Go type to the STRICT column type that stores it.
// STRICT tables accept only these five, which is the whole reason the mapping
// is a closed list rather than a fallback (DESIGN.md §6.2).
func scalarSQLType(goType string) (string, bool) {
	switch goType {
	case "string":
		return "TEXT", true
	case "bool", "int", "int8", "int16", "int32", "int64", "uint8", "uint16", "uint32":
		return "INTEGER", true
	case "float32", "float64":
		return "REAL", true
	case "local.ID", "local.Blob", "[]byte":
		return "BLOB", true
	case "local.HLC":
		return "INTEGER", true
	default:
		return "", false
	}
}

// columnFor names the column that holds a field's value.
//
// Two kinds get a fixed name rather than one derived from the Go field: the
// created and updated clocks are `created_hlc` and `updated_hlc` whatever the
// author calls them, because the read view and every merge refer to them by
// those names (DESIGN.md §6.2). A blob stores only its content hash, so the
// column says so.
func columnFor(name string, kind local.Kind) string {
	switch kind {
	case local.KindCreated:
		return "created_hlc"
	case local.KindUpdated:
		return "updated_hlc"
	case local.KindBlob:
		return snake(name) + "_hash"
	default:
		return snake(name)
	}
}

// metaPrefix is the stem the per-field `_hlc` and `_rep` columns hang off. It
// is derived from the Go field name rather than from Column so that a blob's
// metadata is cover_hlc, not cover_hash_hlc (DESIGN.md §6.2).
func metaPrefix(f local.Field) string { return snake(f.Name) }

// ── validation ──────────────────────────────────────────────────────────────

func (p *schemaParser) validateModel(file string, m local.Model) error {
	line := func(field string) int { return p.at(m.Name + "." + field).Line }

	// The table name is the operation namespace: a model in `notes` emits
	// `notes.create`. Six namespaces belong to the framework and were frozen at
	// v0.1.0, so a model that claimed one would emit operations whose kind
	// already means something else on every replica in the mesh — and unlike a
	// name collision in generated Go, that one does not surface as a build
	// failure anywhere. It surfaces as a peer reducing the wrong thing.
	if local.ReservedNamespace(m.Table) {
		return at(file, p.at(m.Name).Line,
			fmt.Sprintf("model %s would use the operation namespace %q, which the framework owns",
				m.Name, m.Table),
			fmt.Sprintf("Its operations would be named %s.create, which is already framework vocabulary.\n"+
				"Rename the table with +allons:model table=... — the struct can keep its name.\n"+
				"Reserved: %s.", m.Table, strings.Join(local.ReservedNamespaces(), ", ")))
	}

	var ids, created, updated, tombstones []local.Field
	for _, f := range m.Fields {
		switch f.Kind {
		case local.KindID:
			ids = append(ids, f)
		case local.KindCreated:
			created = append(created, f)
		case local.KindUpdated:
			updated = append(updated, f)
		case local.KindTombstone:
			tombstones = append(tombstones, f)
		}
		if f.Deprecated && !f.Kind.Replicated() {
			return at(file, line(f.Name),
				fmt.Sprintf("field %s is tagged `%s` and marked +allons:deprecated", f.Name, f.Kind),
				"Only replicated fields can be deprecated; the identifier and the clocks are structural.")
		}
	}

	// Cardinality first: two `created` fields also collide on created_hlc, and
	// "you have two creation clocks" is the diagnosis while "two fields map to
	// one column" is the symptom.
	switch len(ids) {
	case 1:
	case 0:
		return at(file, p.at(m.Name).Line,
			fmt.Sprintf("model %s has no field tagged `id`", m.Name),
			"Add a local.ID field tagged `id`; every replicated entity needs exactly one primary key.")
	default:
		return at(file, line(ids[1].Name),
			fmt.Sprintf("model %s has %d fields tagged `id`", m.Name, len(ids)),
			"Exactly one field may be the primary key; the rest belong to a compound value.")
	}
	if len(created) > 1 {
		return at(file, line(created[1].Name),
			fmt.Sprintf("model %s has %d fields tagged `created`", m.Name, len(created)),
			"One creation clock per model; the column is always created_hlc.")
	}
	if len(updated) > 1 {
		return at(file, line(updated[1].Name),
			fmt.Sprintf("model %s has %d fields tagged `updated`", m.Name, len(updated)),
			"One update clock per model; the column is always updated_hlc.")
	}
	if len(tombstones) > 1 {
		return at(file, line(tombstones[1].Name),
			fmt.Sprintf("model %s has %d fields tagged `tombstone`", m.Name, len(tombstones)),
			"One delete flag per model; the read view hides rows on exactly one column.")
	}

	seenColumn := map[string]string{}
	for _, f := range m.Fields {
		if prev, dup := seenColumn[f.Column]; dup {
			return at(file, line(f.Name),
				fmt.Sprintf("fields %s and %s both map to the column %s", prev, f.Name, f.Column),
				"Rename one of them; column names follow the Go field name and cannot be overridden.")
		}
		seenColumn[f.Column] = f.Name
	}

	// The generated package puts field namespaces, option constructors, and the
	// repository types in one namespace. Catching a collision here names the
	// field; letting it through names a line of generated code instead.
	emitted := map[string]string{}
	claim := func(ident, by string, ln int) error {
		if prev, dup := emitted[ident]; dup {
			return at(file, ln,
				fmt.Sprintf("%s and %s both generate the identifier %s in package %s", prev, by, ident, m.Package),
				"Rename one of the fields; generated names are mechanical and cannot be overridden.")
		}
		emitted[ident] = by
		return nil
	}
	for _, ident := range reservedIdents(m) {
		emitted[ident] = "the generated repository"
	}
	for _, f := range m.Fields {
		for _, ident := range generatedIdents(f) {
			if err := claim(ident, "field "+f.Name, line(f.Name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// reservedIdents lists the package-level names the generated repository always
// occupies.
func reservedIdents(m local.Model) []string {
	return []string{
		m.Name, m.Name + "Update", "Option", "Repo", "TxRepo", "Query",
		"Predicate", "Order", "Cursor", "Of", "In", "When", "With",
		"And", "Or", "Not", "Delete", "Restore", "TopicChanged",
		// The operation layer (DESIGN.md §5.2's codec.go and reducer.go).
		"KindCreate", "KindUpdate", "KindDelete",
		"Payload", "DeletePayload", "SetRemoval", "Reducers",
	}
}

// generatedIdents lists the package-level names one field occupies.
func generatedIdents(f local.Field) []string {
	out := []string{f.Name} // the query field namespace
	switch f.Kind {
	case local.KindLWW, local.KindBlob:
		out = append(out, "Set"+f.Name)
	case local.KindORSet:
		out = append(out, "Add"+f.Name, "Remove"+f.Name)
	case local.KindCounter:
		out = append(out, "Inc"+f.Name)
	}
	return out
}

func (p *schemaParser) validateProject() error {
	byTable := map[string]string{}
	byPackage := map[string]string{}
	for _, m := range p.models {
		pos := p.at(m.Name)
		if prev, dup := byTable[m.Table]; dup {
			return at(rel(pos.Filename), pos.Line,
				fmt.Sprintf("models %s and %s both map to the table %s", prev, m.Name, m.Table),
				"Set `+allons:model table=…` on one of them.")
		}
		byTable[m.Table] = m.Name
		if prev, dup := byPackage[m.Package]; dup {
			return at(rel(pos.Filename), pos.Line,
				fmt.Sprintf("models %s and %s both generate the package gen/%s", prev, m.Name, m.Package),
				"Set `+allons:model table=…` on one of them; the package name follows the table.")
		}
		byPackage[m.Package] = m.Name
	}
	return nil
}

// attachIndexes resolves each directive to the model whose table it indexes.
// A full-text index targets a virtual table named after its content table, so
// `notes_fts` and `notes` both resolve to the Note model.
func (p *schemaParser) attachIndexes() error {
	for _, pi := range p.indexes {
		target := pi.idx.Table
		owner := -1
		for i, m := range p.models {
			if m.Table == target {
				owner = i
				break
			}
			if strings.HasPrefix(target, m.Table+"_") && (owner < 0 || len(p.models[owner].Table) < len(m.Table)) {
				owner = i
			}
		}
		if owner < 0 {
			return at(rel(pi.pos.Filename), pi.pos.Line,
				fmt.Sprintf("the +allons:index directive names the table %q, which no model declares", target),
				"Name the model's table, or `<table>_fts` for a full-text index.")
		}
		m := &p.models[owner]
		idx := pi.idx
		if idx.Using == "fts5" {
			// The directive may name either the content table or the virtual
			// table; normalise to "<table>_fts" so the DDL is predictable.
			idx.Name = target
			if target == m.Table {
				idx.Name = m.Table + "_fts"
			}
		} else if idx.Name == "" {
			idx.Name = indexName(m.Table, idx.Columns, idx.Unique)
		}
		idx.Table = m.Table
		if err := p.validateIndex(pi.pos, *m, idx); err != nil {
			return err
		}
		m.Indexes = append(m.Indexes, idx)
	}
	for i := range p.models {
		idx := p.models[i].Indexes
		sort.Slice(idx, func(a, b int) bool { return idx[a].Name < idx[b].Name })
	}
	return nil
}

func (p *schemaParser) validateIndex(pos token.Position, m local.Model, idx local.Index) error {
	known := map[string]bool{"workspace_id": true, "id": true}
	for _, f := range m.Fields {
		if f.Kind.SideTable() {
			continue
		}
		known[f.Column] = true
		if f.Kind.NeedsLWWMetadata() {
			known[metaPrefix(f)+"_hlc"] = true
		}
	}
	for _, c := range idx.Columns {
		col := strings.Fields(c)[0]
		if !known[col] {
			return at(rel(pos.Filename), pos.Line,
				fmt.Sprintf("the +allons:index directive on %s names a column %q that the table does not have", idx.Table, col),
				"Index a column the model declares; set elements live in their own table and are indexed for you.")
		}
	}
	return nil
}

// indexName derives the conventional name for a declared index, dropping the
// direction keywords so that reordering a column's direction does not rename
// the index and churn a migration.
func indexName(table string, columns []string, unique bool) string {
	parts := []string{table}
	if unique {
		parts = append(parts, "u")
	}
	for _, c := range columns {
		parts = append(parts, strings.Fields(c)[0])
	}
	return strings.Join(parts, "_")
}

// ── directive lexing ────────────────────────────────────────────────────────

// directiveLines returns the comment group's lines with markers and leading
// space stripped, so a directive can be recognised by prefix.
func directiveLines(cg *ast.CommentGroup) []string {
	if cg == nil {
		return nil
	}
	lines := strings.Split(cg.Text(), "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return lines
}

func hasDirective(cg *ast.CommentGroup, name string) bool {
	for _, line := range directiveLines(cg) {
		if line == name || strings.HasPrefix(line, name+" ") {
			return true
		}
	}
	return false
}

// parseIndexDirective reads
//
//	+allons:index [unique] <table>(<col>[ DESC][, …]) [where <pred>] [using fts5]
func parseIndexDirective(line string) (local.Index, *Error) {
	var idx local.Index
	body := strings.TrimSpace(strings.TrimPrefix(line, "+allons:index"))
	malformed := func(why string) *Error {
		return &Error{
			Cause:  "the +allons:index directive " + why,
			Action: "Write `+allons:index notes(pinned DESC, updated_hlc DESC) where deleted = 0`.",
		}
	}
	if rest, ok := strings.CutPrefix(body, "unique "); ok {
		idx.Unique = true
		body = strings.TrimSpace(rest)
	}
	open := strings.Index(body, "(")
	if open < 0 {
		return idx, malformed("has no column list")
	}
	shut := strings.Index(body[open:], ")")
	if shut < 0 {
		return idx, malformed("has an unclosed column list")
	}
	shut += open

	idx.Table = strings.TrimSpace(body[:open])
	if idx.Table == "" {
		return idx, malformed("does not name a table")
	}
	for _, c := range strings.Split(body[open+1:shut], ",") {
		c = strings.Join(strings.Fields(c), " ")
		if c == "" {
			return idx, malformed("has an empty column")
		}
		idx.Columns = append(idx.Columns, c)
	}
	if len(idx.Columns) == 0 {
		return idx, malformed("has no columns")
	}

	rest := strings.TrimSpace(body[shut+1:])
	for rest != "" {
		lower := strings.ToLower(rest)
		switch {
		case strings.HasPrefix(lower, "using "):
			using := strings.TrimSpace(rest[len("using "):])
			// `using` is last in the grammar, so the remainder is the method.
			if strings.ToLower(using) != "fts5" {
				return idx, &Error{
					Cause:  fmt.Sprintf("the +allons:index directive asks for an unsupported method %q", using),
					Action: "The only method is fts5; omit `using` for an ordinary b-tree index.",
				}
			}
			idx.Using = "fts5"
			rest = ""
		case strings.HasPrefix(lower, "where "):
			pred := rest[len("where "):]
			// A predicate may itself be followed by `using`, so split there.
			if i := indexOfWord(strings.ToLower(pred), "using"); i >= 0 {
				rest = strings.TrimSpace(pred[i:])
				pred = pred[:i]
			} else {
				rest = ""
			}
			idx.Where = strings.TrimSpace(pred)
			if idx.Where == "" {
				return idx, malformed("has an empty where clause")
			}
		default:
			return idx, malformed(fmt.Sprintf("has trailing text %q", rest))
		}
	}
	if idx.Using == "fts5" && (idx.Unique || idx.Where != "") {
		return idx, &Error{
			Cause:  "the +allons:index directive combines fts5 with unique or where",
			Action: "A full-text index accepts a column list only.",
		}
	}
	return idx, nil
}

// indexOfWord finds a whole-word occurrence, so a column called "housing" does
// not look like a `using` clause.
func indexOfWord(s, word string) int {
	for i := 0; i+len(word) <= len(s); i++ {
		if s[i:i+len(word)] != word {
			continue
		}
		beforeOK := i == 0 || s[i-1] == ' '
		afterOK := i+len(word) == len(s) || s[i+len(word)] == ' '
		if beforeOK && afterOK {
			return i
		}
	}
	return -1
}

// structTag unquotes a raw tag literal. reflect.StructTag does the lookup, but
// the literal has to lose its back quotes first.
func structTag(lit string) (reflect.StructTag, error) {
	if len(lit) < 2 {
		return "", fmt.Errorf("tag literal %q is too short", lit)
	}
	quote := lit[0]
	if (quote != '`' && quote != '"') || lit[len(lit)-1] != quote {
		return "", fmt.Errorf("tag literal %q is not quoted", lit)
	}
	return reflect.StructTag(lit[1 : len(lit)-1]), nil
}

// parseSyntaxError turns go/parser's positioned error into the framework's
// shape without losing the position it already computed.
func parseSyntaxError(err error, path string) error {
	msg := err.Error()
	if i := strings.Index(msg, "\n"); i >= 0 {
		msg = msg[:i] // go/parser reports up to ten errors; the first is the one to fix
	}
	// go/parser formats as "path:line:col: message".
	parts := strings.SplitN(msg, ": ", 2)
	loc, text := parts[0], msg
	if len(parts) == 2 {
		text = parts[1]
	}
	line := 0
	if segs := strings.Split(loc, ":"); len(segs) >= 2 {
		fmt.Sscanf(segs[len(segs)-2], "%d", &line)
	}
	return at(rel(path), line, text, "Fix the syntax error; the generator reads schema/ before it writes anything.")
}

// rel shortens an absolute path to something a developer recognises. Paths in
// diagnostics are for humans, so the last two segments are enough.
func rel(path string) string {
	dir, file := filepath.Split(filepath.ToSlash(path))
	dir = strings.TrimSuffix(dir, "/")
	if base := filepath.Base(dir); base != "." && base != "/" && base != "" {
		return base + "/" + file
	}
	return file
}

// reservedModelNames are the identifiers the generated package declares for
// itself. A model sharing one produces a package with two declarations of the
// same name, which gofmt accepts and the compiler does not — so it is caught
// here, with the fix in the message, rather than in whatever the author was
// doing next (DESIGN.md §14.6).
//
// This is a short list on purpose. Everything on it is part of the documented
// authoring surface in DESIGN.md §5.1; adding a name here is a breaking change
// for anyone already using it as a model, so the bar is that the collision is
// unavoidable rather than merely awkward.
var reservedModelNames = map[string]string{
	"Option":    "a mutation option",
	"Query":     "the single-model query builder",
	"Predicate": "a query predicate",
	"Order":     "a query ordering term",
	"Cursor":    "a keyset pagination position",
	"Repo":      "the repository opened with Of",
	"TxRepo":    "the repository joined with In",
	"Payload":   "the operation payload",
}
