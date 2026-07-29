package codegen

import (
	"fmt"
	"regexp"
	"strings"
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
