package codegen

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The determinism lint DESIGN.md §19.1 asks for by name.
//
// Reducer non-determinism is rated high severity there for a reason that is
// worth restating: it does not fail, it diverges. A reducer that consulted the
// wall clock, or iterated a map, or compared two floats, produces state that
// depends on *where* it ran rather than on what it applied — and nothing detects
// that short of a fingerprint mismatch, possibly weeks later, on somebody else's
// laptop.
//
// The check is over the emitted reducer files rather than over the templates,
// because the templates are not what ships and a helper spliced in from
// elsewhere would not appear in them. It runs against every schema fixture, so a
// kind that only one fixture exercises is still covered.

// banned is what may not appear in a generated reducer, with the reason
// attached — a lint whose failure message is a rule number teaches nobody.
var banned = []struct {
	token  string
	reason string
}{
	{"time.", "a reducer that reads the wall clock produces different state on two machines applying the same operation"},
	{"rand.", "randomness in a merge means two replicas resolve one conflict differently"},
	{"map[", "map iteration order is unspecified in Go, so any of it that reaches a statement's order reaches the state"},
	{"float", "a float comparison is not the same on two machines, and no CRDT merge here needs one"},
	{"os.", "a reducer that reads the environment or the filesystem is merging something the operation did not carry"},
	{"sort.", "sorting inside a merge is a sign the order came from somewhere other than the payload"},
}

func TestGeneratedReducersAreDeterministic(t *testing.T) {
	for _, fixture := range []string{"notes", "minimal", "twomodels"} {
		t.Run(fixture, func(t *testing.T) {
			root := copyFixture(t, fixture)
			mustGenerate(t, root)

			files := reducerFiles(t, root)
			if len(files) == 0 {
				t.Fatal("no reducer was emitted, so this checked nothing")
			}
			for _, path := range files {
				src, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				rel, _ := filepath.Rel(root, path)
				body := withoutComments(t, path, src)
				// A lint over an empty string passes for the wrong reason.
				if !strings.Contains(body, "tx.Exec") {
					t.Fatalf("%s: the extracted code carries no statements, so nothing was checked", rel)
				}
				for _, b := range banned {
					if strings.Contains(body, b.token) {
						t.Errorf("%s contains %q — %s", rel, b.token, b.reason)
					}
				}
			}
		})
	}
}

// The same rule applies to the committed fixture, which is the one the runtime
// tests actually compile and run. Checking only freshly generated output would
// leave the file a developer can open unchecked.
func TestTheCommittedReducerIsDeterministic(t *testing.T) {
	root := filepath.Join("testdata", "build", "notes")
	files := reducerFiles(t, root)
	if len(files) == 0 {
		t.Fatal("the committed fixture has no reducer")
	}
	for _, path := range files {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		body := withoutComments(t, path, src)
		if !strings.Contains(body, "tx.Exec") {
			t.Fatalf("%s: the extracted code carries no statements, so nothing was checked", path)
		}
		for _, b := range banned {
			if strings.Contains(body, b.token) {
				t.Errorf("%s contains %q — %s", path, b.token, b.reason)
			}
		}
	}
}

// withoutComments returns the file's code with every comment removed, so that a
// doc comment explaining why there is no wall clock does not trip the check that
// there is no wall clock.
func withoutComments(t *testing.T, path string, src []byte) string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
	if err != nil {
		t.Fatalf("%s does not parse: %v", path, err)
	}
	var b strings.Builder
	ast.Inspect(f, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.Ident:
			b.WriteString(v.Name)
			b.WriteByte(' ')
		case *ast.BasicLit:
			// String literals are the merge statements. They are SQL, not Go,
			// and "float" cannot appear in one for a reason this lint is about.
			b.WriteString(v.Value)
			b.WriteByte(' ')
		case *ast.SelectorExpr:
			if pkg, ok := v.X.(*ast.Ident); ok {
				b.WriteString(pkg.Name + "." + v.Sel.Name + " ")
			}
		case *ast.MapType:
			b.WriteString("map[ ")
		}
		return true
	})
	return b.String()
}

func reducerFiles(t *testing.T, root string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(root, "gen", "*", "reducer.go"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}
