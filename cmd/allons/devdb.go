package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// A destructive draft change resets the dev database, and says so — never
// silently (DESIGN.md §6.4). Three things make that acceptable rather than
// alarming: the dev data directory is isolated from any real workspace, the
// previous database is kept as a one-generation backup, and the exact path is
// printed. `--keep-data` fails the regeneration instead, for when the dev
// database holds a reproduction worth more than the schema edit.

// devDBName is the file local.Workspace opens inside each workspace directory.
const devDBName = "app.db"

// backupSuffix marks the one-generation backup. One generation, not many: a
// dev database is disposable, and a directory filling with app.db.prev.prev
// would be worse than the problem it solves.
const backupSuffix = ".prev"

// sqliteSidecars are the files SQLite keeps beside a database. They move with
// it, because a stale WAL next to a fresh database is a corrupt database and a
// backup without its WAL is missing its most recent writes.
var sqliteSidecars = []string{"-wal", "-shm"}

// dbReset is one database that was, or would be, reset.
type dbReset struct {
	// Path is the database, as printed — relative to the project root.
	Path string
	// Backup is where the previous generation went.
	Backup string
}

// findDevDatabases lists every workspace database under a replica's data
// directory, in a stable order. A replica that has never run has none, which
// is not an error: there is nothing to reset.
func findDevDatabases(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() && d.Name() == devDBName {
			out = append(out, p)
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot scan the dev data directory %s: %w", dir, err)
	}
	sort.Strings(out)
	return out, nil
}

// resetDevDatabases moves each database aside, replacing any previous backup,
// and returns what moved where so the caller can print it.
func resetDevDatabases(paths []string) ([]dbReset, error) {
	var out []dbReset
	for _, p := range paths {
		backup := p + backupSuffix
		if err := replace(p, backup); err != nil {
			return out, err
		}
		for _, sidecar := range sqliteSidecars {
			// Missing sidecars are the normal case for a cleanly closed
			// database, so their absence is not worth reporting.
			if err := replace(p+sidecar, backup+sidecar); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return out, err
			}
		}
		out = append(out, dbReset{Path: p, Backup: backup})
	}
	return out, nil
}

// replace moves from over to, removing whatever was there.
func replace(from, to string) error {
	if _, err := os.Stat(from); err != nil {
		return err
	}
	if err := os.RemoveAll(to); err != nil {
		return fmt.Errorf("cannot remove the previous backup %s: %w", to, err)
	}
	if err := os.Rename(from, to); err != nil {
		return fmt.Errorf("cannot move %s aside: %w", from, err)
	}
	return nil
}

// renderReset builds the block DESIGN.md §6.4 specifies, verbatim. It is a
// pure function so the message can be tested against the design document
// rather than against whatever the code happens to print.
func renderReset(reason string, resets []dbReset) string {
	var b strings.Builder
	fmt.Fprintf(&b, "schema changed%s%s\n", sep, reason)
	for _, r := range resets {
		fmt.Fprintf(&b, "dev database reset%s%s\n", sep, r.Path)
		fmt.Fprintf(&b, "  backup: %s\n", r.Backup)
		fmt.Fprintf(&b, "  keep your data instead with: allons dev --keep-data\n")
	}
	return b.String()
}

// renderRefusal is the `--keep-data` half: the change is not applied, the
// database is untouched, and the developer is told both.
func renderRefusal(reason string, paths []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "schema changed%s%s\n", sep, reason)
	fmt.Fprintf(&b, "regeneration refused%sthe dev database cannot carry this change forward\n", sep)
	fmt.Fprintf(&b, "  --keep-data is set, so nothing was reset and the generated code is unchanged.\n")
	if len(paths) > 0 {
		fmt.Fprintf(&b, "  Drop --keep-data to reset %s, or revert the change in schema/.\n", strings.Join(paths, " "))
	} else {
		fmt.Fprintf(&b, "  Drop --keep-data to reset the dev database, or revert the change in schema/.\n")
	}
	return b.String()
}
