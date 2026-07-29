package codegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// projections/ appears the first time one is written and the generator finds
// what is in it by method set, so the failure modes are all about discovery:
// a projection that exists and is not registered, a package that will not
// compile once it is, and the import cycle DESIGN.md §5.1's layout creates.

// withProjections stages a project with a projections/ package and returns its
// root.
func withProjections(t *testing.T, files map[string]string) string {
	t.Helper()
	root := project(t, noteWithDeprecated)
	dir := filepath.Join(root, "projections")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const stateProjection = `package projections

import (
	"database/sql"

	"github.com/FelineStateMachine/allons/local"
)

type TagFacets struct{}

func (TagFacets) Name() string { return "tag_facets" }
func (TagFacets) Version() int { return 1 }

func (TagFacets) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec("CREATE TABLE IF NOT EXISTS tag_facets (tag TEXT NOT NULL, n INTEGER NOT NULL) STRICT")
	return err
}

func (TagFacets) Refresh(tx *sql.Tx, changed []local.EntityRef) error { return nil }
`

const opProjection = `package projections

import (
	"database/sql"

	"github.com/FelineStateMachine/allons/local"
)

// Activity keeps state on the value, so its methods take a pointer receiver and
// the registry has to construct it with an ampersand.
type Activity struct{ seen int }

func (a *Activity) Name() string { return "activity" }
func (a *Activity) Version() int { return 2 }

func (a *Activity) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec("CREATE TABLE IF NOT EXISTS activity (hlc INTEGER NOT NULL) STRICT")
	return err
}

func (a *Activity) Apply(tx *sql.Tx, h local.OpHeader, payload []byte) error { return nil }
`

func generatedRegistry(t *testing.T, root string) string {
	t.Helper()
	if _, err := Generate(Options{Root: root}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "gen", "registry.go"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTheRegistryPicksUpBothFlavoursByMethodSet(t *testing.T) {
	root := withProjections(t, map[string]string{
		"tag_facets.go": stateProjection,
		"activity.go":   opProjection,
	})
	src := generatedRegistry(t, root)

	if !strings.Contains(src, "Projections:          projectionRegistry()") {
		t.Errorf("Schema() does not carry the projection registry:\n%s", src)
	}
	// A value receiver constructs from the zero value; a pointer receiver has to
	// be addressed, or the type does not implement the interface at all.
	if !strings.Contains(src, "projections.TagFacets{}, // state-derived") {
		t.Errorf("the state projection is missing or mis-constructed:\n%s", src)
	}
	if !strings.Contains(src, "&projections.Activity{}, // op-derived") {
		t.Errorf("the pointer-receiver projection is not addressed:\n%s", src)
	}
	// Registration order is a property of the schema, not of readdir order.
	if strings.Index(src, "Activity{}") > strings.Index(src, "TagFacets{}") {
		t.Error("the registry is not in type-name order")
	}
}

// The projection's own DDL reaches gen/schema.sql, because DESIGN.md §5.3 makes
// that file sqlc's only schema input — so a projection absent from it is a
// projection no query can name.
func TestAProjectionsTablesReachTheConsolidatedSchema(t *testing.T) {
	root := withProjections(t, map[string]string{"tag_facets.go": stateProjection})
	if _, err := Generate(Options{Root: root}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "gen", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "CREATE TABLE IF NOT EXISTS tag_facets") {
		t.Errorf("gen/schema.sql does not declare the projection's table:\n%s", b)
	}
}

// The import rule DESIGN.md §5.1 names, caught with a message rather than left
// to go build's cycle trace.
func TestAProjectionImportingGenIsRefused(t *testing.T) {
	root := project(t, noteWithDeprecated)
	genImport := genImportBase(root)

	src := strings.Replace(stateProjection,
		`"github.com/FelineStateMachine/allons/local"`,
		"\"github.com/FelineStateMachine/allons/local\"\n\t\""+genImport+"\"", 1)
	dir := filepath.Join(root, "projections")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tag_facets.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := Generate(Options{Root: root, DryRun: true})
	if err == nil {
		t.Fatal("a projection importing gen was accepted; go build would report a cycle instead")
	}
	msg := err.Error()
	if !strings.Contains(msg, "projections/tag_facets.go") {
		t.Errorf("the error does not name the file: %s", msg)
	}
	if !strings.Contains(msg, genImport) {
		t.Errorf("the error does not name the import: %s", msg)
	}
	if !strings.Contains(msg, "gen/<model>") {
		t.Errorf("the error does not say what is allowed instead: %s", msg)
	}
}

// Importing one model's generated package is exactly what §5.1 permits, so it
// must not trip the cycle check.
func TestAProjectionMayImportOneModelsPackage(t *testing.T) {
	root := project(t, noteWithDeprecated)
	if _, err := Generate(Options{Root: root}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	src := strings.Replace(stateProjection,
		`"github.com/FelineStateMachine/allons/local"`,
		"\"github.com/FelineStateMachine/allons/local\"\n\t\""+genImportBase(root)+"/notes\"", 1)

	dir := filepath.Join(root, "projections")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tag_facets.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(Options{Root: root, DryRun: true}); err != nil {
		t.Fatalf("importing gen/notes was refused: %v", err)
	}
}

// A type with a projection's Migrate and Refresh but no Name is a projection
// with a hole in it. Skipping it silently would leave a table nothing
// maintains, which the author would discover by reading a stale query result.
func TestAHalfWrittenProjectionIsRefused(t *testing.T) {
	root := withProjections(t, map[string]string{
		"half.go": strings.Replace(stateProjection,
			"func (TagFacets) Name() string { return \"tag_facets\" }\n", "", 1),
	})
	_, err := Generate(Options{Root: root, DryRun: true})
	if err == nil {
		t.Fatal("a projection with no Name was accepted")
	}
	if !strings.Contains(err.Error(), "Name() string") {
		t.Errorf("the error does not say what is missing: %v", err)
	}
}

// A package name the registry already uses produces generated Go that does not
// compile, and the compiler's error would name a line the author never wrote.
func TestAProjectionsPackageMayNotShadowTheRegistrysImports(t *testing.T) {
	root := withProjections(t, map[string]string{
		"clash.go": strings.Replace(stateProjection, "package projections", "package notes", 1),
	})
	_, err := Generate(Options{Root: root, DryRun: true})
	if err == nil {
		t.Fatal("a projections package named after a model package was accepted")
	}
	if !strings.Contains(err.Error(), "package notes") {
		t.Errorf("the error does not name the clash: %v", err)
	}
}

// A helper type in projections/ is not a projection, and treating one as such
// would register something with no tables.
func TestOrdinaryTypesInProjectionsAreIgnored(t *testing.T) {
	root := withProjections(t, map[string]string{
		"tag_facets.go": stateProjection,
		"helper.go": `package projections

type Row struct{ Tag string }

func (r Row) Name() string { return r.Tag }
`,
	})
	src := generatedRegistry(t, root)
	if strings.Contains(src, "projections.Row{}") {
		t.Errorf("a helper type was registered as a projection:\n%s", src)
	}
}

// A project with no projections/ is the normal state until the first one is
// written, and its registry must not grow an import of a package that does not
// exist (DESIGN.md §5.1).
func TestNoProjectionsMeansNoRegistry(t *testing.T) {
	root := project(t, noteWithDeprecated)
	src := generatedRegistry(t, root)
	if strings.Contains(src, "projectionRegistry") {
		t.Errorf("a project with no projections got a projection registry:\n%s", src)
	}
}
