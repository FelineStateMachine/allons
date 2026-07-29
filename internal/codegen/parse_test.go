package codegen

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
)

// Every diagnostic here is checked for the same three things: that it fires,
// that it names schema/note.go and the offending line, and that it says what to
// do instead. A generator that reports "invalid schema" and stops has moved the
// author's problem rather than solved it (DESIGN.md §14.6, §17.2).

// parseSource writes one schema file and parses it.
func parseSource(t *testing.T, source string) ([]local.Model, error) {
	t.Helper()
	root := project(t, source)
	return ParseDir(filepath.Join(root, "schema"))
}

// lineOf finds the 1-based line holding marker, so the expected position is
// derived from the fixture rather than hard-coded next to it.
func lineOf(t *testing.T, source, marker string) int {
	t.Helper()
	for i, line := range strings.Split(source, "\n") {
		if strings.Contains(line, marker) {
			return i + 1
		}
	}
	t.Fatalf("fixture does not contain %q", marker)
	return 0
}

// requireDiagnostic asserts the error names schema/note.go at marker's line and
// contains each fragment.
func requireDiagnostic(t *testing.T, source string, err error, marker string, fragments ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a diagnostic, got none")
	}
	msg := err.Error()
	want := fmt.Sprintf("schema/note.go:%d", lineOf(t, source, marker))
	if !strings.Contains(msg, want) {
		t.Errorf("diagnostic does not name %s:\n%s", want, msg)
	}
	for _, f := range fragments {
		if !strings.Contains(msg, f) {
			t.Errorf("diagnostic is missing %q:\n%s", f, msg)
		}
	}
	if !strings.Contains(msg, "\n") {
		t.Errorf("diagnostic has no action line, only a cause:\n%s", msg)
	}
}

func wrap(fields string) string {
	return "package schema\n\nimport \"github.com/FelineStateMachine/allons/local\"\n\ntype Note struct {\n" +
		fields + "}\n"
}

func TestValidationDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fields    string
		marker    string
		fragments []string
	}{
		{
			name:      "unknown kind",
			fields:    "\tID    local.ID `local:\"id\"`\n\tTitle string   `local:\"set\"`\n",
			marker:    "local:\"set\"",
			fragments: []string{`unknown CRDT kind "set"`, "valid kinds:", "orset"},
		},
		{
			name:      "orset is not a slice",
			fields:    "\tID   local.ID `local:\"id\"`\n\tTags string   `local:\"orset\"`\n",
			marker:    "local:\"orset\"",
			fragments: []string{"Tags", "not a slice", "[]string"},
		},
		{
			name:      "orset of the wrong element type",
			fields:    "\tID   local.ID `local:\"id\"`\n\tTags []int    `local:\"orset\"`\n",
			marker:    "local:\"orset\"",
			fragments: []string{"Tags", "element type int"},
		},
		{
			name:      "counter is not int64",
			fields:    "\tID    local.ID `local:\"id\"`\n\tViews int      `local:\"counter\"`\n",
			marker:    "local:\"counter\"",
			fragments: []string{"Views", "`counter`", "int64"},
		},
		{
			name:      "tombstone is not bool",
			fields:    "\tID      local.ID `local:\"id\"`\n\tDeleted string   `local:\"tombstone\"`\n",
			marker:    "local:\"tombstone\"",
			fragments: []string{"Deleted", "`tombstone`", "bool"},
		},
		{
			name:      "blob is not local.Blob",
			fields:    "\tID    local.ID `local:\"id\"`\n\tCover string   `local:\"blob\"`\n",
			marker:    "local:\"blob\"",
			fragments: []string{"Cover", "`blob`", "local.Blob"},
		},
		{
			name:      "created is not an HLC",
			fields:    "\tID local.ID `local:\"id\"`\n\tAt string   `local:\"created\"`\n",
			marker:    "local:\"created\"",
			fragments: []string{"At", "`created`", "local.HLC"},
		},
		{
			name:      "updated is not an HLC",
			fields:    "\tID local.ID `local:\"id\"`\n\tAt int64    `local:\"updated\"`\n",
			marker:    "local:\"updated\"",
			fragments: []string{"At", "`updated`", "local.HLC"},
		},
		{
			name:      "id is not a local.ID",
			fields:    "\tID string `local:\"id\"`\n",
			marker:    "local:\"id\"",
			fragments: []string{"ID", "`id`", "local.ID"},
		},
		{
			name:      "lww over an unmappable type",
			fields:    "\tID   local.ID       `local:\"id\"`\n\tData map[string]int `local:\"lww\"`\n",
			marker:    "local:\"lww\"",
			fragments: []string{"Data", "no STRICT column type", "orset"},
		},
		{
			name:      "custom needs a reducer",
			fields:    "\tID   local.ID `local:\"id\"`\n\tOdd  string   `local:\"custom\"`\n",
			marker:    "local:\"custom\"",
			fragments: []string{"Odd", "hand-written reducer", "lww"},
		},
		{
			name:      "two identifiers",
			fields:    "\tID    local.ID `local:\"id\"`\n\tOther local.ID `local:\"id\"`\n",
			marker:    "Other local.ID",
			fragments: []string{"2 fields tagged `id`", "Exactly one"},
		},
		{
			name:      "two creation clocks",
			fields:    "\tID local.ID  `local:\"id\"`\n\tA  local.HLC `local:\"created\"`\n\tB  local.HLC `local:\"created\"`\n",
			marker:    "B  local.HLC",
			fragments: []string{"2 fields tagged `created`", "created_hlc"},
		},
		{
			name:      "two update clocks",
			fields:    "\tID local.ID  `local:\"id\"`\n\tA  local.HLC `local:\"updated\"`\n\tB  local.HLC `local:\"updated\"`\n",
			marker:    "B  local.HLC",
			fragments: []string{"2 fields tagged `updated`", "updated_hlc"},
		},
		{
			name:      "two delete flags",
			fields:    "\tID local.ID `local:\"id\"`\n\tA  bool     `local:\"tombstone\"`\n\tB  bool     `local:\"tombstone\"`\n",
			marker:    "B  bool",
			fragments: []string{"2 fields tagged `tombstone`", "One delete flag"},
		},
		{
			name:      "a field name the generated package already uses",
			fields:    "\tID    local.ID `local:\"id\"`\n\tQuery string   `local:\"lww\"`\n",
			marker:    "Query string",
			fragments: []string{"Query", "generated repository", "Rename"},
		},
		{
			// A blob stores its content hash under <field>_hash, so it can
			// collide with an ordinary field spelled that way.
			name:      "two fields, one column",
			fields:    "\tID        local.ID   `local:\"id\"`\n\tCover     local.Blob `local:\"blob\"`\n\tCoverHash string     `local:\"lww\"`\n",
			marker:    "CoverHash string",
			fragments: []string{"both map to the column cover_hash"},
		},
		{
			name:      "deprecating the identifier",
			fields:    "\t// +allons:deprecated\n\tID local.ID `local:\"id\"`\n",
			marker:    "local:\"id\"",
			fragments: []string{"+allons:deprecated", "structural"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := wrap(tc.fields)
			_, err := parseSource(t, source)
			requireDiagnostic(t, source, err, tc.marker, tc.fragments...)
		})
	}
}

func TestModelWithoutAnIdentifier(t *testing.T) {
	source := wrap("\tTitle string `local:\"lww\"`\n")
	_, err := parseSource(t, source)
	requireDiagnostic(t, source, err, "type Note struct", "no field tagged `id`", "local.ID")
}

// A syntax error must point at the line rather than at the package, because the
// author is mid-keystroke and the next save is what fixes it (DESIGN.md §17.2).
func TestASyntaxErrorNamesTheFileAndLine(t *testing.T) {
	source := "package schema\n\ntype Note struct {\n\tID local.ID\n"
	_, err := parseSource(t, source)
	if err == nil {
		t.Fatal("expected a syntax diagnostic")
	}
	if !strings.Contains(err.Error(), "schema/note.go:") {
		t.Errorf("diagnostic does not name the file and line:\n%v", err)
	}
}

func TestAnEmptySchemaDirectoryIsExplained(t *testing.T) {
	root := t.TempDir()
	if _, err := ParseDir(filepath.Join(root, "schema")); err == nil {
		t.Fatal("a missing schema directory must be reported")
	} else if !strings.Contains(err.Error(), "schema") {
		t.Errorf("diagnostic does not name the directory:\n%v", err)
	}
}

func TestTwoModelsCannotShareATable(t *testing.T) {
	source := "package schema\n\nimport \"github.com/FelineStateMachine/allons/local\"\n\n" +
		"type Note struct {\n\tID local.ID `local:\"id\"`\n}\n\n" +
		"// +allons:model table=notes\n" +
		"type Memo struct {\n\tID local.ID `local:\"id\"`\n}\n"
	_, err := parseSource(t, source)
	if err == nil {
		t.Fatal("two models mapping to one table must be reported")
	}
	if !strings.Contains(err.Error(), "both map to the table notes") {
		t.Errorf("diagnostic = %v", err)
	}
}

// ── the parse that succeeds ─────────────────────────────────────────────────

func TestDefaultsAndDirectives(t *testing.T) {
	source := "package schema\n\nimport \"github.com/FelineStateMachine/allons/local\"\n\n" +
		"// Note is the default-everything model.\n" +
		"type Note struct {\n" +
		"\tID    local.ID   `local:\"id\"`\n" +
		"\tTitle string     `local:\"lww\"`\n" +
		"\tTags  []string   `local:\"orset\"`\n" +
		"\tViews int64      `local:\"counter\"`\n" +
		"\tCover local.Blob `local:\"blob\"`\n" +
		"\t// +allons:deprecated\n" +
		"\tOld   string     `local:\"lww\"`\n" +
		"\tAt    local.HLC  `local:\"created\"`\n" +
		"}\n\n" +
		"// +allons:model table=archive topic=local:boxes-changed\n" +
		"type Box struct {\n" +
		"\tID local.ID `local:\"id\"`\n" +
		"}\n\n" +
		"// Helper carries no local tags and is not a model.\n" +
		"type Helper struct{ N int }\n\n" +
		"// +allons:index notes(title) where views > 0\n"

	models, err := parseSource(t, source)
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("parsed %d models, want 2 (Helper is not one)", len(models))
	}

	box, ok := modelNamed(models, "Box")
	if !ok {
		t.Fatal("Box is missing")
	}
	if box.Table != "archive" || box.Topic != "local:boxes-changed" || box.Package != "archive" {
		t.Errorf("+allons:model was not applied: %+v", box)
	}

	note, _ := modelNamed(models, "Note")
	if note.Table != "notes" || note.Topic != local.TopicFor("notes") {
		t.Errorf("defaults not applied: table=%q topic=%q", note.Table, note.Topic)
	}
	for _, tc := range []struct{ field, column, sqlType string }{
		{"ID", "id", "BLOB"},
		{"Title", "title", "TEXT"},
		{"Views", "views", "INTEGER"},
		{"Cover", "cover_hash", "BLOB"},
		{"At", "created_hlc", "INTEGER"},
	} {
		f, ok := note.Field(tc.field)
		if !ok {
			t.Errorf("field %s is missing", tc.field)
			continue
		}
		if f.Column != tc.column || f.SQLType != tc.sqlType {
			t.Errorf("%s → column %q type %q, want %q/%q", tc.field, f.Column, f.SQLType, tc.column, tc.sqlType)
		}
	}
	if old, _ := note.Field("Old"); !old.Deprecated {
		t.Error("+allons:deprecated was not recorded")
	}
	if len(note.Indexes) != 1 {
		t.Fatalf("parsed %d indexes, want 1", len(note.Indexes))
	}
	idx := note.Indexes[0]
	if idx.Name != "notes_title" || idx.Where != "views > 0" || idx.Table != "notes" {
		t.Errorf("index = %+v", idx)
	}
}

func TestPluralisationRule(t *testing.T) {
	for _, tc := range []struct{ name, table string }{
		{"Note", "notes"},
		{"Entry", "entries"},
		{"Box", "boxes"},
		{"Dish", "dishes"},
		{"Address", "addresses"},
		{"Day", "days"},
		{"TagFacet", "tag_facets"},
	} {
		if got := pluralize(snake(tc.name)); got != tc.table {
			t.Errorf("%s → %q, want %q", tc.name, got, tc.table)
		}
	}
}

func TestSnakeCaseHandlesAcronyms(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"ID", "id"},
		{"Title", "title"},
		{"CreatedAt", "created_at"},
		{"HTTPServer", "http_server"},
		{"NoteID", "note_id"},
	} {
		if got := snake(tc.in); got != tc.want {
			t.Errorf("snake(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIndexDirectiveForms(t *testing.T) {
	for _, tc := range []struct {
		name  string
		line  string
		check func(t *testing.T, idx local.Index)
	}{
		{
			name: "columns with directions and a predicate",
			line: "+allons:index notes(pinned DESC, updated_hlc DESC) where deleted = 0",
			check: func(t *testing.T, idx local.Index) {
				if len(idx.Columns) != 2 || idx.Columns[0] != "pinned DESC" {
					t.Errorf("columns = %v", idx.Columns)
				}
				if idx.Where != "deleted = 0" {
					t.Errorf("where = %q", idx.Where)
				}
				// The name drops the directions, so flipping one does not
				// rename the index and churn a migration.
				if idx.Name != "notes_pinned_updated_hlc" {
					t.Errorf("name = %q", idx.Name)
				}
			},
		},
		{
			name: "unique",
			line: "+allons:index unique notes(title)",
			check: func(t *testing.T, idx local.Index) {
				if !idx.Unique || idx.Name != "notes_u_title" {
					t.Errorf("index = %+v", idx)
				}
			},
		},
		{
			name: "full text",
			line: "+allons:index notes_fts(title) using fts5",
			check: func(t *testing.T, idx local.Index) {
				if idx.Using != "fts5" || idx.Name != "notes_fts" || idx.Table != "notes" {
					t.Errorf("index = %+v", idx)
				}
			},
		},
		{
			name: "full text named by its content table",
			line: "+allons:index notes(title) using fts5",
			check: func(t *testing.T, idx local.Index) {
				if idx.Name != "notes_fts" {
					t.Errorf("name = %q, want the derived virtual table name", idx.Name)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := "package schema\n\nimport \"github.com/FelineStateMachine/allons/local\"\n\n" +
				"type Note struct {\n" +
				"\tID      local.ID  `local:\"id\"`\n" +
				"\tTitle   string    `local:\"lww\"`\n" +
				"\tPinned  bool      `local:\"lww\"`\n" +
				"\tDeleted bool      `local:\"tombstone\"`\n" +
				"\tSeen    local.HLC `local:\"updated\"`\n" +
				"}\n\n// " + tc.line + "\n"
			models, err := parseSource(t, source)
			if err != nil {
				t.Fatalf("ParseDir: %v", err)
			}
			if len(models[0].Indexes) != 1 {
				t.Fatalf("parsed %d indexes", len(models[0].Indexes))
			}
			tc.check(t, models[0].Indexes[0])
		})
	}
}

func TestMalformedIndexDirectives(t *testing.T) {
	for _, tc := range []struct{ name, line, want string }{
		{"no columns", "+allons:index notes", "no column list"},
		{"unclosed", "+allons:index notes(title", "unclosed"},
		{"unknown table", "+allons:index widgets(title)", "which no model declares"},
		{"unknown column", "+allons:index notes(nope)", "does not have"},
		{"unsupported method", "+allons:index notes(title) using brin", "unsupported method"},
		{"trailing junk", "+allons:index notes(title) sideways", "trailing text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := "package schema\n\nimport \"github.com/FelineStateMachine/allons/local\"\n\n" +
				"type Note struct {\n\tID local.ID `local:\"id\"`\n\tTitle string `local:\"lww\"`\n}\n\n// " + tc.line + "\n"
			_, err := parseSource(t, source)
			if err == nil {
				t.Fatalf("expected a diagnostic for %q", tc.line)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("diagnostic = %v, want it to mention %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "schema/note.go:") {
				t.Errorf("diagnostic does not name the file and line:\n%v", err)
			}
		})
	}
}

func modelNamed(models []local.Model, name string) (local.Model, bool) {
	for _, m := range models {
		if m.Name == name {
			return m, true
		}
	}
	return local.Model{}, false
}
