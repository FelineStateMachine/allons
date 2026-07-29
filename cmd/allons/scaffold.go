package main

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
)

// The scaffold is a file tree rather than a wall of Go string literals, so the
// code a developer will read on day one is itself readable, gofmt-able, and
// diffable in review. Substitution uses `{{%` and `%}}` rather than the default
// delimiters because half of these files are html/template sources whose own
// `{{.Title}}` must survive scaffolding untouched.
//
//go:embed all:scaffold
var scaffoldFS embed.FS

// scaffoldRoot is the embedded prefix, stripped from every destination path.
const scaffoldRoot = "scaffold"

// scaffoldData is what the templates see.
type scaffoldData struct {
	// Name is the project directory's base name, e.g. "notes".
	Name string
	// Title is Name capitalized, used for the window and page titles.
	Title string
	// Module is the Go module path.
	Module string
	// AppID is the reverse-DNS application identifier.
	AppID string
	// GoVersion is the language version written into go.mod.
	GoVersion string
	// FrameworkVersion is the allons release the scaffold requires.
	FrameworkVersion string
}

// variant selects which half of the scaffold is written alongside common/.
type variant string

const (
	// variantFull includes the example domain model, handler, and template.
	variantFull variant = "full"
	// variantMinimal omits the example domain entirely (--minimal).
	variantMinimal variant = "minimal"
)

// scaffoldFile is one rendered file waiting to be written.
type scaffoldFile struct {
	// Path is relative to the project root, in slash form.
	Path string
	// Content is the rendered bytes.
	Content []byte
}

// renderScaffold produces every file the project starts with. Rendering
// happens before anything is written so that a template bug cannot leave half
// a project on disk — the same discipline the generator applies to gen/
// (DESIGN.md §17.2).
func renderScaffold(v variant, data scaffoldData) ([]scaffoldFile, error) {
	var out []scaffoldFile
	for _, dir := range []string{"common", string(v)} {
		files, err := renderTree(path.Join(scaffoldRoot, dir), data)
		if err != nil {
			return nil, err
		}
		out = append(out, files...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// renderTree walks one embedded subtree.
func renderTree(root string, data scaffoldData) ([]scaffoldFile, error) {
	var out []scaffoldFile
	err := fs.WalkDir(scaffoldFS, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := scaffoldFS.ReadFile(p)
		if err != nil {
			return err
		}
		dest := destPath(strings.TrimPrefix(strings.TrimPrefix(p, root), "/"))
		if strings.HasSuffix(p, ".tmpl") {
			raw, err = renderTemplate(p, raw, data)
			if err != nil {
				return err
			}
		}
		out = append(out, scaffoldFile{Path: dest, Content: raw})
		return nil
	})
	return out, err
}

// renderTemplate substitutes the scaffold's own delimiters.
func renderTemplate(name string, raw []byte, data scaffoldData) ([]byte, error) {
	t, err := template.New(path.Base(name)).Delims("{{%", "%}}").Option("missingkey=error").Parse(string(raw))
	if err != nil {
		return nil, fmt.Errorf("scaffold template %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("scaffold template %s: %w", name, err)
	}
	return buf.Bytes(), nil
}

// destPath maps an embedded name to its place in the project. Dotfiles are
// stored undotted because `go:embed` skips names beginning with a dot, and
// `.tmpl` is a scaffolding marker rather than part of the result.
func destPath(p string) string {
	p = strings.TrimSuffix(p, ".tmpl")
	switch p {
	case "gitignore":
		return ".gitignore"
	case "gitattributes":
		return ".gitattributes"
	}
	return p
}

// writeScaffold puts the rendered tree on disk under root.
//
// Files land before any toolchain check runs, because a missing Go toolchain
// is advice and a half-written project is not (DESIGN.md §17).
func writeScaffold(root string, files []scaffoldFile) error {
	for _, f := range files {
		dest := filepath.Join(root, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return fmt.Errorf("cannot create %s: %w", filepath.Dir(dest), err)
		}
		if err := os.WriteFile(dest, f.Content, 0o644); err != nil {
			return fmt.Errorf("cannot write %s: %w", dest, err)
		}
	}
	return nil
}
