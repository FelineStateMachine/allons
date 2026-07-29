package codegen

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// Replaying migrations is how the generator learns what the database already
// looks like without opening one. It parses only the DDL subset the generator
// itself emits; anything else is, by construction, a hand edit to a file the
// project promises never to hand-edit, so it is reported rather than guessed at.

var (
	reCreateTable   = regexp.MustCompile(`(?is)^CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_]\w*)\s*\((.*)\)\s*(?:STRICT)?\s*$`)
	reCreateVirtual = regexp.MustCompile(`(?is)^CREATE\s+VIRTUAL\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_]\w*)\s+USING\s+(.*)$`)
	reAlterAdd      = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+([A-Za-z_]\w*)\s+ADD\s+(?:COLUMN\s+)?(.*)$`)
	reAlterRename   = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+([A-Za-z_]\w*)\s+RENAME\b`)
	reAlterDrop     = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+([A-Za-z_]\w*)\s+DROP\b`)
	reDropTable     = regexp.MustCompile(`(?is)^DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?([A-Za-z_]\w*)`)
	reCreateView    = regexp.MustCompile(`(?is)^CREATE\s+VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_]\w*)\s+AS\b`)
	reDropView      = regexp.MustCompile(`(?is)^DROP\s+VIEW\s+(?:IF\s+EXISTS\s+)?([A-Za-z_]\w*)\s*$`)
	reCreateIndex   = regexp.MustCompile(`(?is)^CREATE\s+(UNIQUE\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_]\w*)\s+ON\s+([A-Za-z_]\w*)`)
	reDropIndex     = regexp.MustCompile(`(?is)^DROP\s+INDEX\s+(?:IF\s+EXISTS\s+)?([A-Za-z_]\w*)\s*$`)
	reCreateTrigger = regexp.MustCompile(`(?is)^CREATE\s+TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_]\w*)\s+.*?\bON\s+([A-Za-z_]\w*)`)
	reDropTrigger   = regexp.MustCompile(`(?is)^DROP\s+TRIGGER\s+(?:IF\s+EXISTS\s+)?([A-Za-z_]\w*)\s*$`)
	reInsert        = regexp.MustCompile(`(?is)^INSERT\s+INTO\b`)
)

// replay applies one migration's statements to the running image. file names
// the migration for diagnostics.
func replay(im *image, sql, file string) error {
	for _, stmt := range splitStatements(sql) {
		if err := apply(im, stmt, file); err != nil {
			return err
		}
	}
	return nil
}

func apply(im *image, stmt, file string) error {
	forbid := func(what, alternative string) error {
		return at(file, 0,
			fmt.Sprintf("migration %s contains %s, and migrations are additive-only", file, what),
			alternative)
	}

	switch {
	case reAlterDrop.MatchString(stmt):
		return forbid("a DROP COLUMN",
			"Mark the field `+allons:deprecated` instead: the column stays, the Go API loses it, "+
				"and an older binary can still read the database.")
	case reDropTable.MatchString(stmt):
		return forbid("a DROP TABLE",
			"Mark every field of the model `+allons:deprecated` instead; dropping a table makes an "+
				"older binary fail rather than ignore what it does not know.")
	case reAlterRename.MatchString(stmt):
		return forbid("a rename",
			"Add the new column and mark the old field `+allons:deprecated`; a rename is a drop and "+
				"an add to every peer that has not upgraded.")
	}

	switch {
	case reCreateTable.MatchString(stmt):
		t, err := parseCreateTable(stmt, file)
		if err != nil {
			return err
		}
		im.addTable(t)

	case reCreateVirtual.MatchString(stmt):
		m := reCreateVirtual.FindStringSubmatch(stmt)
		im.addObject(object{Kind: "table", Name: m[1], SQL: strings.TrimSpace(stmt)})

	case reAlterAdd.MatchString(stmt):
		m := reAlterAdd.FindStringSubmatch(stmt)
		t, ok := im.tables[m[1]]
		if !ok {
			return at(file, 0,
				fmt.Sprintf("migration %s adds a column to %s, which no earlier migration creates", file, m[1]),
				"Migrations replay in numeric order; check that the migration creating the table is still present.")
		}
		c, err := parseColumn(strings.TrimSpace(m[2]), file)
		if err != nil {
			return err
		}
		t.Columns = append(t.Columns, c)

	case reCreateView.MatchString(stmt):
		m := reCreateView.FindStringSubmatch(stmt)
		im.addObject(object{Kind: "view", Name: m[1], SQL: strings.TrimSpace(stmt)})

	case reDropView.MatchString(stmt):
		im.dropObject(reDropView.FindStringSubmatch(stmt)[1])

	case reCreateIndex.MatchString(stmt):
		m := reCreateIndex.FindStringSubmatch(stmt)
		im.addObject(object{Kind: "index", Name: m[2], SQL: strings.TrimSpace(stmt)})

	case reDropIndex.MatchString(stmt):
		im.dropObject(reDropIndex.FindStringSubmatch(stmt)[1])

	case reCreateTrigger.MatchString(stmt):
		m := reCreateTrigger.FindStringSubmatch(stmt)
		im.addObject(object{Kind: "trigger", Name: m[1], SQL: strings.TrimSpace(stmt)})

	case reDropTrigger.MatchString(stmt):
		im.dropObject(reDropTrigger.FindStringSubmatch(stmt)[1])

	case reInsert.MatchString(stmt):
		// FTS5 control inserts ('rebuild') carry no schema shape.

	default:
		head := strings.Join(strings.Fields(stmt), " ")
		if len(head) > 60 {
			head = head[:60] + "…"
		}
		return at(file, 0,
			fmt.Sprintf("migration %s contains a statement the generator does not recognise: %s", file, head),
			"Migrations are generator-authored; regenerate rather than editing one by hand.")
	}
	return nil
}

func parseCreateTable(stmt, file string) (*table, error) {
	m := reCreateTable.FindStringSubmatch(stmt)
	t := &table{Name: m[1]}
	for _, item := range splitTopLevel(m[2]) {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		upper := strings.ToUpper(item)
		if strings.HasPrefix(upper, "PRIMARY KEY") {
			open := strings.Index(item, "(")
			shut := strings.LastIndex(item, ")")
			if open < 0 || shut < open {
				return nil, at(file, 0,
					fmt.Sprintf("migration %s has a PRIMARY KEY clause the generator cannot read", file),
					"Regenerate the migration rather than editing it by hand.")
			}
			for _, c := range strings.Split(item[open+1:shut], ",") {
				t.PrimaryKey = append(t.PrimaryKey, strings.TrimSpace(c))
			}
			continue
		}
		switch {
		case strings.HasPrefix(upper, "UNIQUE"), strings.HasPrefix(upper, "CHECK"),
			strings.HasPrefix(upper, "FOREIGN KEY"), strings.HasPrefix(upper, "CONSTRAINT"):
			continue
		}
		c, err := parseColumn(item, file)
		if err != nil {
			return nil, err
		}
		t.Columns = append(t.Columns, c)
	}
	return t, nil
}

func parseColumn(def, file string) (column, error) {
	fields := strings.Fields(def)
	if len(fields) < 2 {
		return column{}, at(file, 0,
			fmt.Sprintf("migration %s declares a column without a type: %q", file, def),
			"STRICT tables require an explicit TEXT, INTEGER, REAL, or BLOB type on every column.")
	}
	return column{
		Name:  fields[0],
		Type:  strings.ToUpper(fields[1]),
		Extra: strings.Join(fields[2:], " "),
	}, nil
}

// ── lexing ──────────────────────────────────────────────────────────────────

// splitStatements breaks a script on semicolons that are neither inside a
// string literal nor inside a trigger body, and drops comments. A trigger body
// contains its own semicolons, which is the one place a naive split goes wrong.
func splitStatements(sql string) []string {
	var out []string
	var cur strings.Builder
	inString := false
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case inString:
			cur.WriteByte(c)
			if c == '\'' {
				// '' is an escaped quote, not the end of the literal.
				if i+1 < len(sql) && sql[i+1] == '\'' {
					cur.WriteByte('\'')
					i++
				} else {
					inString = false
				}
			}
			i++
		case c == '\'':
			inString = true
			cur.WriteByte(c)
			i++
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case c == ';':
			if isOpenTriggerBody(cur.String()) {
				cur.WriteByte(c)
				i++
				continue
			}
			if s := strings.TrimSpace(cur.String()); s != "" {
				out = append(out, s)
			}
			cur.Reset()
			i++
		default:
			cur.WriteByte(c)
			i++
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// isOpenTriggerBody reports whether the statement so far is a CREATE TRIGGER
// that has not yet reached its END.
func isOpenTriggerBody(s string) bool {
	t := strings.ToUpper(strings.TrimSpace(s))
	if !strings.HasPrefix(t, "CREATE TRIGGER") {
		return false
	}
	return !strings.HasSuffix(t, "END")
}

// splitTopLevel splits on commas that are not nested inside parentheses or a
// string literal, which is what a column list needs.
func splitTopLevel(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	inString := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inString:
			cur.WriteByte(c)
			if c == '\'' {
				inString = false
			}
		case c == '\'':
			inString = true
			cur.WriteByte(c)
		case c == '(':
			depth++
			cur.WriteByte(c)
		case c == ')':
			depth--
			cur.WriteByte(c)
		case c == ',' && depth == 0:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	out = append(out, cur.String())
	return out
}

// ── the sqlc fence ──────────────────────────────────────────────────────────
//
// sqlc owns the read side, and it is fenced (DESIGN.md §5.3). Two rules are
// enforced before sqlc is invoked at all, because a query that breaks either one
// produces Go that compiles.
//
// The first rule is the one that matters. An INSERT or an UPDATE through sqlc
// mutates this replica's state without signing and appending an operation, so
// the row exists here and nowhere else — no error, no rejection, and nothing to
// detect it short of a fingerprint mismatch in a test somebody happens to run.
// DESIGN.md calls that the most dangerous mistake available in the framework,
// and it is dangerous precisely because it looks like it worked.
//
// The second rule is smaller but the same shape: a query that reads title_hlc
// is reading merge metadata, which means the CRDT semantics have leaked into
// application code and will be reimplemented there, slightly differently.

// queryDef is one sqlc query as the fence sees it: the name sqlc gives the
// generated method, the line its `-- name:` comment sits on, and its text.
type queryDef struct {
	Name string
	Line int
	SQL  string
}

var reQueryName = regexp.MustCompile(`(?i)^\s*--\s*name\s*:\s*([^\s:]+)`)

// splitQueries breaks a .sql file into the queries sqlc will read.
//
// sqlc delimits queries by their `-- name:` comments rather than by semicolons,
// so the fence does too: splitting on semicolons would let a second statement
// hide behind the first one's name, which is exactly the smuggling route rule 1
// exists to close.
func splitQueries(src string) []queryDef {
	var out []queryDef
	cur := queryDef{Line: 1}
	flush := func() {
		if strings.TrimSpace(stripSQLNoise(cur.SQL)) != "" {
			out = append(out, cur)
		}
	}
	for i, line := range strings.Split(src, "\n") {
		if m := reQueryName.FindStringSubmatch(line); m != nil {
			flush()
			cur = queryDef{Name: m[1], Line: i + 1}
			continue
		}
		cur.SQL += line + "\n"
	}
	flush()
	return out
}

// describe names a query in a diagnostic. An unnamed one is a query sqlc will
// refuse anyway, but the fence runs first and has to say something useful.
func (q queryDef) describe() string {
	if q.Name == "" {
		return "the query"
	}
	return "the query " + q.Name
}

// sqlWord is one identifier or keyword outside any string literal or comment,
// with the parenthesis depth it appeared at.
//
// Working on tokens rather than on the raw text is what keeps the fence from
// being the kind of check people disable: a SELECT whose WHERE clause compares
// against the literal 'insert', or one that reads a column called inserted_at,
// is a SELECT and must pass.
type sqlWord struct {
	Text  string
	Depth int
	Line  int
}

func sqlWords(src string) []sqlWord {
	var out []sqlWord
	depth, line := 0, 1
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == '\n':
			line++
			i++
		case c == '-' && i+1 < len(src) && src[i+1] == '-':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			i += 2
		case c == '\'':
			// A string literal is data, never an identifier. This is the branch
			// that keeps `WHERE kind = 'insert'` a SELECT.
			i++
			for i < len(src) {
				if src[i] == '\n' {
					line++
				}
				if src[i] == '\'' {
					if i+1 < len(src) && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '"', c == '`', c == '[':
			// A quoted identifier is still an identifier, so it is emitted as a
			// word: "title_hlc" must not be a way around rule 2.
			end := byte('"')
			switch c {
			case '`':
				end = '`'
			case '[':
				end = ']'
			}
			i++
			start := i
			for i < len(src) && src[i] != end {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			out = append(out, sqlWord{Text: src[start:i], Depth: depth, Line: line})
			i++
		case c == '(':
			depth++
			i++
		case c == ')':
			depth--
			i++
		case isWordByte(c):
			start := i
			for i < len(src) && isWordByte(src[i]) {
				i++
			}
			out = append(out, sqlWord{Text: src[start:i], Depth: depth, Line: line})
		default:
			i++
		}
	}
	return out
}

func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$'
}

// stripSQLNoise removes comments and string literals, which is enough to decide
// whether what is left is a statement at all.
func stripSQLNoise(src string) string {
	var b strings.Builder
	for _, w := range sqlWords(src) {
		b.WriteString(w.Text)
		b.WriteByte(' ')
	}
	return b.String()
}

// statementVerbs are the leading keywords the fence recognises. Everything not
// on this list is rejected by the catch-all, so a statement type nobody
// anticipated fails closed.
var statementVerbs = map[string]string{
	"SELECT":    "",
	"VALUES":    "a VALUES list",
	"INSERT":    "an INSERT",
	"UPDATE":    "an UPDATE",
	"DELETE":    "a DELETE",
	"REPLACE":   "a REPLACE",
	"UPSERT":    "an UPSERT",
	"CREATE":    "a CREATE",
	"DROP":      "a DROP",
	"ALTER":     "an ALTER",
	"TRUNCATE":  "a TRUNCATE",
	"PRAGMA":    "a PRAGMA",
	"ATTACH":    "an ATTACH",
	"DETACH":    "a DETACH",
	"VACUUM":    "a VACUUM",
	"ANALYZE":   "an ANALYZE",
	"REINDEX":   "a REINDEX",
	"BEGIN":     "a transaction statement",
	"COMMIT":    "a transaction statement",
	"ROLLBACK":  "a transaction statement",
	"SAVEPOINT": "a transaction statement",
	"EXPLAIN":   "an EXPLAIN",
}

// leadingVerb returns the statement's own keyword, looking through a CTE list.
//
// `WITH … SELECT` is a SELECT and is allowed; `WITH … INSERT` is a write with a
// preamble, and the preamble is exactly what makes it easy to miss in review.
// The CTE bodies are parenthesised, so the statement's verb is the first
// recognised keyword at depth zero.
func leadingVerb(words []sqlWord) (string, int) {
	for i, w := range words {
		if w.Depth != 0 {
			continue
		}
		upper := strings.ToUpper(w.Text)
		if i == 0 && upper == "WITH" {
			continue
		}
		if _, known := statementVerbs[upper]; known {
			return upper, w.Line
		}
		if i == 0 {
			// An unrecognised first keyword: report it as itself rather than
			// scanning on and finding a SELECT inside something else.
			return upper, w.Line
		}
	}
	return "", 0
}

// checkQueries enforces DESIGN.md §5.3's two rules over every .sql file in
// queries/. It returns the files it read, so the caller knows whether there is
// anything for sqlc to do, and the normalized copies sqlc is pointed at.
func checkQueries(root string, models []local.Model) ([]string, map[string][]byte, error) {
	dir := filepath.Join(root, "queries")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			// queries/ appears the first time one is written (DESIGN.md §5.1),
			// so its absence is the normal state and not a diagnostic.
			return nil, nil, nil
		}
		return nil, nil, errf(fmt.Sprintf("cannot read the queries directory %s: %v", dir, err),
			"Check the directory's permissions, or remove it if the application has no sqlc queries.")
	}

	meta := metadataColumns(models)
	deprecated := deprecatedColumns(models)

	var files []string
	normalized := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		rel := "queries/" + e.Name()
		src, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, nil, errf(fmt.Sprintf("cannot read %s: %v", rel, err),
				"Check the file's permissions.")
		}
		for _, q := range splitQueries(string(src)) {
			if err := checkQuery(rel, q, meta, deprecated); err != nil {
				return nil, nil, err
			}
		}
		files = append(files, rel)
		normalized["gen/queries/"+e.Name()] = []byte(normalizeQuerySQL(string(src)))
	}
	sort.Strings(files)
	return files, normalized, nil
}

func checkQuery(file string, q queryDef, meta, deprecated map[string]string) error {
	words := sqlWords(q.SQL)
	verb, line := leadingVerb(words)
	if line == 0 {
		line = q.Line
	}

	// Rule 1. Every sqlc query must be a SELECT.
	if verb != "SELECT" {
		what, known := statementVerbs[verb]
		if !known || what == "" {
			what = "not a SELECT"
			if verb != "" {
				what = "a " + verb + " statement"
			}
		}
		return at(file, line,
			fmt.Sprintf("%s is %s, and every sqlc query must be a SELECT", q.describe(), what),
			"Writes go through the generated repositories, which sign the change and append it to the log.\n"+
				"A write issued through sqlc would move this replica's state and no peer's, with nothing to\n"+
				"detect it short of a fingerprint mismatch.")
	}

	// Rule 2. Queries may target projections and views, not raw CRDT metadata.
	for _, w := range words {
		col := strings.ToLower(w.Text)
		if owner, isMeta := meta[col]; isMeta {
			return at(file, w.Line,
				fmt.Sprintf("%s reads %s, which is %s's merge metadata", q.describe(), w.Text, owner),
				"Read the model's _v view instead. Per-field clocks are how the reducer decides a merge;\n"+
					"application code that reads one is reimplementing that decision somewhere else.")
		}
		if owner, isDead := deprecated[col]; isDead {
			return at(file, w.Line,
				fmt.Sprintf("%s reads %s, which is marked +allons:deprecated on %s", q.describe(), w.Text, owner),
				"The column stays in SQLite so an older binary can still read the database, but it has left\n"+
					"the Go API. Read the field that replaced it.")
		}
	}
	return nil
}

// metadataColumns maps every per-field merge column to the field that owns it.
//
// created_hlc and updated_hlc are deliberately absent: they are the model's own
// creation and update clocks, they appear in the generated read view, and
// ordering by recency is the single most common query anyone writes. It is the
// per-field registers — title_hlc, title_rep — that mean merge semantics have
// leaked upward.
func metadataColumns(models []local.Model) map[string]string {
	out := map[string]string{}
	for _, m := range models {
		for _, f := range m.Fields {
			if !f.Kind.NeedsLWWMetadata() {
				continue
			}
			owner := m.Name + "." + f.Name
			out[metaPrefix(f)+"_hlc"] = owner
			out[metaPrefix(f)+"_rep"] = owner
		}
	}
	return out
}

func deprecatedColumns(models []local.Model) map[string]string {
	out := map[string]string{}
	for _, m := range models {
		for _, f := range m.Fields {
			if f.Deprecated {
				out[f.Column] = m.Name
			}
		}
	}
	return out
}

// normalizeQuerySQL blanks every comment except sqlc's own `-- name:`
// directives, replacing them with spaces so that every byte keeps its offset.
//
// This exists because of an offset defect in sqlc's SQLite frontend: it slices
// each query out of the raw file using positions computed after comments have
// been removed, so a file whose queries carry prose emits query text rotated by
// the length of that prose — `LIMIT ?` arriving as `LIMI`, which compiles and
// then fails at runtime. Blanking rather than deleting keeps line and column
// numbers identical to the author's file, so sqlc's own diagnostics still point
// at the line they mean.
//
// The cost is that per-query prose no longer reaches the generated Go as a doc
// comment. That is the right way round: a comment that survives into
// documentation is worth less than a query whose text is the one that was
// written.
func normalizeQuerySQL(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	keepNewlines := func(s string) {
		for i := 0; i < len(s); i++ {
			if s[i] == '\n' {
				b.WriteByte('\n')
			}
		}
	}

	i := 0
	for i < len(src) {
		switch c := src[i]; {
		case c == '\'', c == '"', c == '`':
			start := i
			i++
			for i < len(src) && src[i] != c {
				i++
			}
			if i < len(src) {
				i++
			}
			b.WriteString(src[start:i])
		case c == '[':
			start := i
			for i < len(src) && src[i] != ']' {
				i++
			}
			if i < len(src) {
				i++
			}
			b.WriteString(src[start:i])
		case c == '-' && i+1 < len(src) && src[i+1] == '-':
			stop := strings.IndexByte(src[i:], '\n')
			if stop < 0 {
				stop = len(src)
			} else {
				stop += i
			}
			if reQueryName.MatchString(src[i:stop]) {
				b.WriteString(src[i:stop])
			}
			i = stop
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			start := i
			stop := strings.Index(src[i+2:], "*/")
			if stop < 0 {
				stop = len(src)
			} else {
				stop += i + 4
			}
			keepNewlines(src[start:stop])
			i = stop
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}
