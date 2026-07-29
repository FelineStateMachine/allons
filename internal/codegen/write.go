package codegen

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Regeneration is atomic, last-known-good, and mtime-stable (DESIGN.md §17.2).
//
// Atomic and last-known-good come from building every byte in memory first: a
// typo in schema/note.go fails before anything is opened for writing, so the
// previously generated code — and the app running on it — survive untouched.
//
// mtime-stable is the one that is easy to get wrong and expensive to get wrong.
// Rewriting a file with identical contents still moves its modification time,
// and that invalidates gopls, `go test`'s cache, and every file watcher over
// the whole gen/ tree. On a save-triggered regeneration that happens several
// times a minute. So only files whose bytes actually changed are swapped in;
// the rest are not opened at all.

// fileset is one generation's complete output, keyed by path relative to the
// project root.
type fileset struct {
	files map[string][]byte
	order []string
}

func newFileset() *fileset {
	return &fileset{files: map[string][]byte{}}
}

func (f *fileset) add(rel string, content []byte) {
	rel = filepath.ToSlash(rel)
	if _, dup := f.files[rel]; !dup {
		f.order = append(f.order, rel)
	}
	f.files[rel] = content
}

func (f *fileset) paths() []string {
	out := append([]string(nil), f.order...)
	sort.Strings(out)
	return out
}

// writeResult reports what the swap did, so the CLI can print "generated 8
// files" and `--check` can fail on anything at all.
type writeResult struct {
	Written   []string
	Unchanged []string
	Removed   []string
}

// sync swaps the fileset into place under root. dryRun computes everything and
// writes nothing, which is `allons generate --check` — the CI gate that makes
// committing generated code safe (DESIGN.md §5.3).
func sync(root string, set *fileset, dryRun bool) (writeResult, error) {
	var res writeResult

	for _, rel := range set.paths() {
		want := set.files[rel]
		have, err := os.ReadFile(filepath.Join(root, rel))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			res.Written = append(res.Written, rel)
		case err != nil:
			return res, errf(fmt.Sprintf("cannot read the existing %s: %v", rel, err),
				"Generation compares against what is already there; check the file's permissions.")
		case bytes.Equal(have, want):
			res.Unchanged = append(res.Unchanged, rel)
		default:
			res.Written = append(res.Written, rel)
		}
	}

	orphans, err := findOrphans(root, set)
	if err != nil {
		return res, err
	}
	res.Removed = orphans

	if dryRun {
		return res, nil
	}

	// Everything below this line is disk work. It runs only after every byte
	// has been produced, so a failure here is a disk failure rather than a
	// schema mistake — and the staging directory means a failure part-way
	// leaves the previous generation whole.
	stage, err := os.MkdirTemp(root, ".allons-stage-")
	if err != nil {
		return res, errf(fmt.Sprintf("cannot create a staging directory under %s: %v", root, err),
			"Generation stages its output before swapping it in; check the directory's permissions.")
	}
	defer os.RemoveAll(stage)

	for _, rel := range res.Written {
		path := filepath.Join(stage, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return res, errf(fmt.Sprintf("cannot stage %s: %v", rel, err), "Check the directory's permissions.")
		}
		if err := os.WriteFile(path, set.files[rel], 0o644); err != nil {
			return res, errf(fmt.Sprintf("cannot stage %s: %v", rel, err), "Check the directory's permissions.")
		}
	}

	for _, rel := range res.Written {
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return res, errf(fmt.Sprintf("cannot create the directory for %s: %v", rel, err),
				"Check the project directory's permissions.")
		}
		// Same filesystem, because the staging directory is inside the project,
		// so the rename is atomic and a reader sees either the old file or the
		// new one — never half of either.
		if err := os.Rename(filepath.Join(stage, filepath.FromSlash(rel)), dst); err != nil {
			return res, errf(fmt.Sprintf("cannot write %s: %v", rel, err),
				"Check the project directory's permissions.")
		}
	}

	for _, rel := range res.Removed {
		if err := os.Remove(filepath.Join(root, filepath.FromSlash(rel))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return res, errf(fmt.Sprintf("cannot remove the stale %s: %v", rel, err),
				"It is no longer produced by the current schema; delete it by hand and regenerate.")
		}
	}
	pruneEmptyDirs(filepath.Join(root, "gen"))
	return res, nil
}

// findOrphans lists generated files the current schema no longer produces — a
// deleted model's package, say — so that gen/ never accumulates code nothing
// refers to.
//
// It only ever proposes a file it can prove the generator wrote, by looking for
// the generated marker. Anything else under gen/, however unlikely, is left
// alone: deleting a file the author put there would be a far worse failure than
// leaving a stale one behind.
func findOrphans(root string, set *fileset) ([]string, error) {
	var out []string
	scan := func(dir string, isOwned func(rel string, content []byte) bool) error {
		base := filepath.Join(root, dir)
		return filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".allons-stage-") {
					return filepath.SkipDir
				}
				return nil
			}
			relPath, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			rel := filepath.ToSlash(relPath)
			if _, produced := set.files[rel]; produced {
				return nil
			}
			content, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			if isOwned(rel, content) {
				out = append(out, rel)
			}
			return nil
		})
	}

	if err := scan("gen", func(rel string, content []byte) bool {
		// gen/queries holds comment-stripped copies of queries/, and they carry
		// no marker: the marker would itself be a comment, and a comment is the
		// thing those copies exist to remove. The directory is generated by
		// construction — nothing hand-written may live under gen/ (DESIGN.md
		// §5.1) — so ownership follows from the path.
		return isGenerated(content) || strings.HasPrefix(rel, "gen/queries/")
	}); err != nil {
		return nil, errf(fmt.Sprintf("cannot scan gen/ for stale files: %v", err),
			"Check the directory's permissions.")
	}
	// migrations/ is append-only and reviewed, so the only file there the
	// generator may remove is a draft — and only when its number has moved or
	// the schema no longer needs one.
	if err := scan("migrations", func(rel string, content []byte) bool {
		return strings.HasSuffix(rel, "_draft.sql")
	}); err != nil {
		return nil, errf(fmt.Sprintf("cannot scan migrations/ for stale drafts: %v", err),
			"Check the directory's permissions.")
	}
	sort.Strings(out)
	return out, nil
}

// isGenerated reports whether the content opens with the stdlib-recognised
// marker, in either Go's or SQL's comment syntax, or is a generated migration
// copy.
func isGenerated(content []byte) bool {
	line, _, _ := bytes.Cut(content, []byte("\n"))
	s := strings.TrimSpace(string(line))
	return s == generatedHeader ||
		s == "-- Code generated by allons. DO NOT EDIT." ||
		s == "# Code generated by allons. DO NOT EDIT." ||
		strings.HasPrefix(s, "-- allons migration ")
}

// pruneEmptyDirs removes directories a deleted model left behind, deepest
// first. It stops at anything non-empty, so it can never remove a directory
// holding something it does not own.
func pruneEmptyDirs(root string) {
	var dirs []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && path != root {
			dirs = append(dirs, path)
		}
		return nil
	})
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err == nil && len(entries) == 0 {
			_ = os.Remove(dir)
		}
	}
}
