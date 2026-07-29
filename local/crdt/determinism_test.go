package crdt

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestPackageIsDeterministic is the lint DESIGN.md §19.1 asks for, applied to
// this package's own source. "Reducer non-determinism sneaks in" is rated a
// high risk there — map iteration, time.Now, float, locale collation — and this
// package is where a reducer's merge rules are decided, so a violation here
// would be inherited by every generated reducer at once.
//
// It reads the source rather than reasoning about behaviour because that is
// what §19.1 specifies and what a lint can actually enforce: it fails when
// someone adds the import, not when that import first changes an answer. Test
// files are excluded — the tests are allowed a seeded PRNG and a frozen clock,
// and use both.
func TestPackageIsDeterministic(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	files := parsePackageSource(t, fset)

	// bannedImports are the packages whose use in a merge rule would make two
	// replicas disagree: wall time, randomness, and locale-aware collation.
	bannedImports := map[string]string{
		"time":                      "a merge that reads wall time orders operations by the reader's clock rather than the writer's; DESIGN.md §7.2's HLC is the only clock a merge may consult",
		"math/rand":                 "randomness in a merge rule is divergence by construction",
		"math/rand/v2":              "randomness in a merge rule is divergence by construction",
		"crypto/rand":               "randomness in a merge rule is divergence by construction",
		"golang.org/x/text/collate": "locale-aware comparison sorts differently per machine; replica ids compare by memcmp",
	}

	// bannedSelectors catches the same calls reached through an alias, which
	// the import check alone would miss.
	bannedSelectors := map[string]string{
		"time.Now":  "wall time in a merge rule",
		"rand.Int":  "randomness in a merge rule",
		"rand.IntN": "randomness in a merge rule",
		"rand.Intn": "randomness in a merge rule",
		"rand.Read": "randomness in a merge rule",
	}

	for name, file := range files {
		for _, imp := range file.Imports {
			path := importPath(t, name, imp)
			if why, banned := bannedImports[path]; banned {
				t.Errorf("%s imports %q: %s", name, path, why)
			}
		}

		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.MapType:
				// Ranging a map yields a different order on every run, and a
				// merge that builds a statement or picks a winner from one is
				// exactly §19.1's failure mode. Banning the type rather than
				// only the range is stricter than strictly needed and costs
				// nothing here: nothing in this package wants a map.
				t.Errorf("%s:%d declares a map; iteration order is not stable across runs (DESIGN.md §19.1)",
					name, fset.Position(node.Pos()).Line)
			case *ast.Ident:
				if node.Name == "float32" || node.Name == "float64" {
					// NaN compares false against everything including itself,
					// so floats have no total order — and a comparison that
					// cannot name a winner cannot converge.
					t.Errorf("%s:%d uses %s; floating point has no total order, so it cannot decide a merge",
						name, fset.Position(node.Pos()).Line, node.Name)
				}
			case *ast.SelectorExpr:
				x, ok := node.X.(*ast.Ident)
				if !ok {
					return true
				}
				sel := x.Name + "." + node.Sel.Name
				if why, banned := bannedSelectors[sel]; banned {
					t.Errorf("%s:%d calls %s: %s", name, fset.Position(node.Pos()).Line, sel, why)
				}
			}
			return true
		})
	}
}

// TestNoForbiddenFrameworkImports enforces DESIGN.md §2's dependency table for
// this package: crdt may import stdlib and the identifier types from local, and
// nothing else in the framework. The rule is what lets store, auth, and sync
// all depend on the merge rules without a cycle, and one stray import would
// close that door quietly.
func TestNoForbiddenFrameworkImports(t *testing.T) {
	t.Parallel()

	const modulePrefix = "github.com/FelineStateMachine/allons/"
	allowed := map[string]bool{modulePrefix + "local": true}

	fset := token.NewFileSet()
	for name, file := range parsePackageSource(t, fset) {
		for _, imp := range file.Imports {
			path := importPath(t, name, imp)
			if !strings.HasPrefix(path, modulePrefix) {
				continue // stdlib
			}
			if !allowed[path] {
				t.Errorf("%s imports %q, which DESIGN.md §2 forbids to crdt", name, path)
			}
		}
	}
}

// parsePackageSource returns this package's non-test files, keyed by base name.
// It fails rather than returning nothing if there are none, so neither lint can
// pass by finding no source to check.
func parsePackageSource(t *testing.T, fset *token.FileSet) map[string]*ast.File {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	out := make(map[string]*ast.File)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		out[name] = f
	}
	if len(out) == 0 {
		t.Fatal("no non-test source files found; the lint would pass vacuously")
	}
	return out
}

func importPath(t *testing.T, file string, imp *ast.ImportSpec) string {
	t.Helper()
	path, err := strconv.Unquote(imp.Path.Value)
	if err != nil {
		t.Fatalf("%s: unquote import %s: %v", file, imp.Path.Value, err)
	}
	return path
}
