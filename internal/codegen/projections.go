package codegen

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// projections/ appears the first time one is written, and the generator finds
// what is in it by method set rather than by filename or by a registration call
// (DESIGN.md §5.1, §5.2). A projection that exists but is not registered would
// be a table nothing maintains, and the author would discover it by reading a
// stale query result.
//
// The scan is syntactic, for the same reason ParseDir is: full type resolution
// would refuse to run whenever the package does not compile, which — during the
// edit that motivated the regeneration — is most of the time.

// projectionDecl is one discovered projection as the registry constructs it.
type projectionDecl struct {
	// Type is the Go type name, e.g. "TagFacets".
	Type string
	// Expr is the expression that constructs it, e.g. "projections.TagFacets{}"
	// or "&projections.TagFacets{}" when its methods take a pointer receiver.
	Expr string
	// Flavour is "state", "op", or "state and op", used only in the comment the
	// registry carries so a reader can see which is which without opening the
	// file.
	Flavour string
}

// projectionSet is what one scan of projections/ found.
type projectionSet struct {
	// Package is the Go package name declared in projections/, which is not
	// necessarily "projections".
	Package string
	// ImportPath is what the registry imports.
	ImportPath string
	Decls      []projectionDecl

	// DDL is the CREATE statements found in the package's string literals, in
	// declaration order. They are copied into gen/schema.sql so sqlc can type a
	// query against a projection table — DESIGN.md §5.2 says that file is
	// framework plus domain plus projection tables, and §5.3 makes it sqlc's
	// only schema input, so a projection nothing declares there is a projection
	// no query can name.
	//
	// Reading them out of the source rather than running Migrate is the only
	// option available: the generator is a separate binary and cannot import
	// the application's own package. A CREATE statement in a projections/
	// string literal is a table a projection creates; anything else in there
	// would be a literal written to look like DDL and never executed, which
	// costs a table definition sqlc ignores.
	DDL []string
}

// scanProjections reads projections/ and returns the types that implement a
// projection, sorted by name so the registry is a function of the directory's
// contents rather than of readdir order.
//
// genImport is the import path of the project's own gen/ package, which
// projections/ may not import — see the cycle check below.
func scanProjections(root, genImport string) (*projectionSet, error) {
	dir := filepath.Join(root, "projections")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errf(fmt.Sprintf("cannot read the projections directory %s: %v", dir, err),
			"Check the directory's permissions, or remove it if the application has no projections.")
	}

	fset := token.NewFileSet()
	var files []*ast.File
	var paths []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, parseSyntaxError(err, path)
		}
		files = append(files, f)
		paths = append(paths, path)
	}
	if len(files) == 0 {
		return nil, nil
	}

	set := &projectionSet{
		Package:    files[0].Name.Name,
		ImportPath: strings.TrimSuffix(genImport, "/gen") + "/projections",
	}
	for i, f := range files {
		if f.Name.Name != set.Package {
			return nil, at(rel(paths[i]), 1,
				fmt.Sprintf("projections/ declares two packages, %s and %s", set.Package, f.Name.Name),
				"One directory is one package; move the odd file out or rename its package clause.")
		}
		if err := refuseGenImport(fset, rel(paths[i]), f, genImport); err != nil {
			return nil, err
		}
	}

	for _, f := range files {
		set.DDL = append(set.DDL, projectionDDL(f)...)
	}

	structs, methods := declaredTypes(fset, files, paths)
	names := make([]string, 0, len(methods))
	for name := range methods {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		decl, err := classify(set.Package, name, structs, methods)
		if err != nil {
			return nil, err
		}
		if decl != nil {
			set.Decls = append(set.Decls, *decl)
		}
	}
	if len(set.Decls) == 0 {
		return nil, nil
	}
	return set, nil
}

// checkProjectionPackage refuses a package name the registry already uses for
// something else. gen/registry.go imports `local`, the embedded migrations, and
// one package per model; a projections package sharing one of those names
// produces a generated file that does not compile, and the error would name a
// line the author never wrote (DESIGN.md §14.6).
func checkProjectionPackage(set *projectionSet, models []local.Model) error {
	if set == nil {
		return nil
	}
	taken := map[string]string{
		"local": "the framework package the registry is built from",
		"gen":   "the generated registry package itself",
		"embed": "the standard library package holding the migrations",
		"fmt":   "the standard library package the registry reports migration errors with",
	}
	for _, m := range models {
		taken[m.Package] = "the generated repository for " + m.Name
	}
	if what, clash := taken[set.Package]; clash {
		return errf(
			fmt.Sprintf("projections/ declares `package %s`, which the generated registry already uses for %s",
				set.Package, what),
			"Rename the package clause — the directory keeps its name, and nothing else refers to it.")
	}
	return nil
}

// refuseGenImport enforces the one import rule DESIGN.md §5.1's layout creates:
// projections/ may import gen/<model>, but never gen itself.
//
// The registry imports projections/ in order to register them, so the reverse
// direction cycles. Left to `go build`, that surfaces as an import-cycle trace
// naming four packages and no fix; caught here, it names the file and the line.
func refuseGenImport(fset *token.FileSet, file string, f *ast.File, genImport string) error {
	if genImport == "" {
		return nil
	}
	for _, spec := range f.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || path != genImport {
			continue
		}
		return at(file, fset.Position(spec.Pos()).Line,
			fmt.Sprintf("projections/ imports %s, and gen imports projections/ back", genImport),
			"A projection may import gen/<model> — the typed repository for one model — but never gen\n"+
				"itself: the registry is what registers projections, so the dependency runs one way only.")
	}
	return nil
}

// method is one declared method, reduced to what the interface check needs.
type method struct {
	Params  int
	Results []string
	Pointer bool
	Line    int
	File    string
}

// declaredTypes collects the struct type names and every method declared on a
// named type in the package.
func declaredTypes(fset *token.FileSet, files []*ast.File, paths []string) (map[string]bool, map[string]map[string]method) {
	structs := map[string]bool{}
	methods := map[string]map[string]method{}

	for i, f := range files {
		file := rel(paths[i])
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok != token.TYPE {
					continue
				}
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					if _, isStruct := ts.Type.(*ast.StructType); isStruct {
						structs[ts.Name.Name] = true
					}
				}
			case *ast.FuncDecl:
				if d.Recv == nil || len(d.Recv.List) != 1 {
					continue
				}
				name, pointer := receiverType(d.Recv.List[0].Type)
				if name == "" {
					continue
				}
				if methods[name] == nil {
					methods[name] = map[string]method{}
				}
				methods[name][d.Name.Name] = method{
					Params:  fieldCount(d.Type.Params),
					Results: typeNames(d.Type.Results),
					Pointer: pointer,
					Line:    fset.Position(d.Pos()).Line,
					File:    file,
				}
			}
		}
	}
	return structs, methods
}

func receiverType(e ast.Expr) (string, bool) {
	switch t := e.(type) {
	case *ast.StarExpr:
		name, _ := receiverType(t.X)
		return name, true
	case *ast.Ident:
		return t.Name, false
	case *ast.IndexExpr: // a generic receiver, which a projection cannot be
		name, ptr := receiverType(t.X)
		return name, ptr
	}
	return "", false
}

func fieldCount(fl *ast.FieldList) int {
	if fl == nil {
		return 0
	}
	n := 0
	for _, f := range fl.List {
		if len(f.Names) == 0 {
			n++
			continue
		}
		n += len(f.Names)
	}
	return n
}

// typeNames renders a result list as bare type names. Only the leaf identifier
// matters here — `error`, `string`, `int` — because a projection's method
// signatures are fixed by the interface and nothing else can appear.
func typeNames(fl *ast.FieldList) []string {
	var out []string
	if fl == nil {
		return out
	}
	for _, f := range fl.List {
		name := "?"
		switch t := f.Type.(type) {
		case *ast.Ident:
			name = t.Name
		case *ast.SelectorExpr:
			name = t.Sel.Name
		case *ast.StarExpr:
			if sel, ok := t.X.(*ast.SelectorExpr); ok {
				name = "*" + sel.Sel.Name
			}
		}
		count := len(f.Names)
		if count == 0 {
			count = 1
		}
		for range count {
			out = append(out, name)
		}
	}
	return out
}

func (m method) matches(params int, result string) bool {
	return m.Params == params && len(m.Results) == 1 && m.Results[0] == result
}

// classify decides whether one type is a projection, and refuses one that is
// obviously meant to be but is not.
//
// The trigger is Migrate plus Refresh or Apply: nothing else in an application
// has that shape, so a type carrying it and missing Name or Version is a
// projection with a hole in it rather than an unrelated helper. Silently
// skipping it would leave a table nothing maintains.
func classify(pkg, name string, structs map[string]bool, methods map[string]map[string]method) (*projectionDecl, error) {
	ms := methods[name]
	migrate, hasMigrate := ms["Migrate"]
	refresh, hasRefresh := ms["Refresh"]
	apply, hasApply := ms["Apply"]

	isState := hasRefresh && refresh.matches(2, "error")
	isOp := hasApply && apply.matches(3, "error")
	if !hasMigrate || !migrate.matches(1, "error") || (!isState && !isOp) {
		return nil, nil
	}

	var missing []string
	nameM, hasName := ms["Name"]
	if !hasName || !nameM.matches(0, "string") {
		missing = append(missing, "Name() string")
	}
	versionM, hasVersion := ms["Version"]
	if !hasVersion || !versionM.matches(0, "int") {
		missing = append(missing, "Version() int")
	}
	if len(missing) > 0 {
		return nil, at(migrate.File, migrate.Line,
			fmt.Sprintf("%s has a projection's Migrate but not %s", name, strings.Join(missing, " or ")),
			"Every projection is named and versioned: the name keys its rebuild bookkeeping and the\n"+
				"version is what a bug ships as — bump it and the tables are dropped and recomputed.")
	}
	if !structs[name] {
		return nil, at(migrate.File, migrate.Line,
			fmt.Sprintf("the projection %s is not a struct type", name),
			"The registry constructs each projection from its zero value, so it has to be a struct.\n"+
				"Put configuration in fields the zero value can carry.")
	}

	pointer := migrate.Pointer ||
		(isState && refresh.Pointer) || (isOp && apply.Pointer) ||
		nameM.Pointer || versionM.Pointer
	expr := pkg + "." + name + "{}"
	if pointer {
		expr = "&" + expr
	}

	flavour := "state"
	switch {
	case isState && isOp:
		flavour = "state and op"
	case isOp:
		flavour = "op"
	}
	return &projectionDecl{Type: name, Expr: expr, Flavour: flavour}, nil
}

// reProjectionDDL matches a string literal that creates a database object. It
// is anchored, so a SELECT that merely mentions CREATE is not collected.
var reProjectionDDL = regexp.MustCompile(`(?is)^\s*CREATE\s+(VIRTUAL\s+TABLE|TABLE|UNIQUE\s+INDEX|INDEX|VIEW|TRIGGER)\b`)

// projectionDDL pulls the CREATE statements out of one file's string literals.
func projectionDDL(f *ast.File) []string {
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		text, err := strconv.Unquote(lit.Value)
		if err != nil || !reProjectionDDL.MatchString(text) {
			return true
		}
		out = append(out, strings.TrimRight(strings.TrimSpace(text), ";"))
		return true
	})
	return out
}

// projectionSQL renders the projection tables' DDL for gen/schema.sql.
//
// They are appended rather than merged into the image because they are not
// migrations: a projection's tables are created by its own Migrate at open, are
// dropped and rebuilt on a version bump, and are never diffed against the
// sealed history. Putting them through the additive-only machinery would make a
// projection bump a schema migration, which is precisely what DESIGN.md §6.3
// says it is not.
func projectionSQL(set *projectionSet) string {
	if set == nil || len(set.DDL) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n-- ── projections ─────────────────────────────────────────────────────────\n")
	b.WriteString("--\n")
	b.WriteString("-- Local read model, maintained inside the transaction that reduced the\n")
	b.WriteString("-- operation (DESIGN.md §7.5). None of it travels over the wire, none of it\n")
	b.WriteString("-- enters the fingerprint, and none of it is migrated: each projection's own\n")
	b.WriteString("-- Migrate creates these at open, and a version bump drops and rebuilds them.\n")
	b.WriteString("-- They appear here so that a query can name one and sqlc can type it.\n")
	for _, stmt := range set.DDL {
		b.WriteString("\n")
		b.WriteString(stmt)
		b.WriteString(";\n")
	}
	return b.String()
}
