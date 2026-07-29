package main

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// project is the directory the generator, the migrations, and the dev session
// all hang off. Every command that touches a project resolves one of these
// first, so "which project am I in" is answered in exactly one place
// (DESIGN.md §17.1).
type project struct {
	// Root is the absolute path of the directory holding go.mod.
	Root string
	// Module is the module path from go.mod, used to name generated imports.
	Module string
}

// projectAt treats dir as the project root because the caller named it
// explicitly with -C. An application need not be a module of its own — the
// framework's examples/notes has schema/, migrations/, and gen/ inside the
// framework's module — and an explicit override is the only safe way to reach
// one: preferring a schema/ directory over go.mod during the walk would make a
// command run three directories deep silently target whichever project it
// found first, which is precisely the guess DESIGN.md §17.1 forbids.
//
// The module path is the enclosing module's, extended by the relative path, so
// generated imports resolve exactly as the Go toolchain resolves them.
func projectAt(dir string) (*project, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	// No walk up from here: the caller stated the answer, so the diagnostic for
	// a directory that is not a project must name the directory they named.
	p := &project{Root: abs}
	outer, err := findProject(abs)
	if err != nil {
		// A project outside any module still generates; only the import paths
		// in the manifest go unnamed, and nothing this milestone does needs them.
		return p, nil
	}
	rel, err := filepath.Rel(outer.Root, abs)
	if err != nil || rel == "." {
		p.Module = outer.Module
		return p, nil
	}
	p.Module = path.Join(outer.Module, filepath.ToSlash(rel))
	return p, nil
}

// findProject walks up from dir looking for go.mod. The module root is the
// project root: `schema/`, `migrations/`, and `gen/` are all defined relative
// to it, and a command run three directories deep should still work.
func findProject(dir string) (*project, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	for {
		gomod := filepath.Join(abs, "go.mod")
		if b, err := os.ReadFile(gomod); err == nil {
			mod := modulePath(string(b))
			if mod == "" {
				return nil, &usageError{
					Cause:  fmt.Sprintf("%s has no module line", gomod),
					Action: "Repair go.mod, or run `go mod init <module>` in the project root.",
				}
			}
			return &project{Root: abs, Module: mod}, nil
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return nil, &usageError{
				Cause: "not inside an allons project — no go.mod in this directory or any parent",
				Action: "Run this from a project directory, create one with `allons new <name>`, " +
					"or name an installed application with `--app <AppID>`.",
			}
		}
		abs = parent
	}
}

// modulePath extracts the module path from go.mod's contents. A hand-rolled
// scan rather than golang.org/x/mod: the CLI needs one line out of a file it
// also writes, and a module dependency for that is a poor trade.
func modulePath(gomod string) string {
	for _, line := range strings.Split(gomod, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "module" {
			return strings.Trim(fields[1], `"`)
		}
	}
	return ""
}

// schemaDir is where the author's model declarations live.
func (p *project) schemaDir() string { return filepath.Join(p.Root, "schema") }

// rel renders path relative to the project root, for messages. An absolute
// path in a status line is noise when the reader is already standing in the
// directory it names.
func (p *project) rel(path string) string {
	r, err := filepath.Rel(p.Root, path)
	if err != nil || strings.HasPrefix(r, "..") {
		return path
	}
	return r
}
