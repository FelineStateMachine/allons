package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Every inspecting or repairing command needs the same four answers — which
// app, which directory, which replica, which workspace — so they resolve
// identically, and the flags are spelled the same way on every command
// (DESIGN.md §17.1).
//
// The load-bearing rule is the last one: **ambiguity is an error, never a
// guess.** Two candidates and no flag produces a list and a non-zero exit. A
// coin flip here means a developer inspects one replica while debugging
// another, and nothing in the output says so.

// manifestName is the project-local file `new` and `dev` write.
const manifestName = "dev.json"

// manifestDir is the project-local directory holding dev state. It is under
// the project root rather than os.UserConfigDir() on purpose: dev data is
// disposable, and a dev database that lives next to a real workspace is one
// mistaken `--fresh` away from being a support incident (DESIGN.md §6.4).
const manifestDir = ".allons"

// manifest is `.allons/dev.json`. It exists so that `allons dev` inside a
// project needs no flags at all, and so that a second command run later
// targets what the first one created rather than re-deriving it.
type manifest struct {
	// AppID is the reverse-DNS identifier from the scaffolded Config.
	AppID string `json:"app_id"`
	// Module is the Go module path, recorded so a tool reading the manifest
	// does not have to parse go.mod as well.
	Module string `json:"module"`
	// DataDir is the dev data root, relative to the project root.
	DataDir string `json:"data_dir"`
	// Session names a persistent dev session. Empty means ephemeral.
	Session string `json:"session,omitempty"`
	// Replicas are the named dev replicas, in the order they were created.
	// A single-replica project lists exactly one, so resolution is never
	// ambiguous until `--replicas` makes it so at v0.1.0.
	Replicas []string `json:"replicas"`
	// Workspaces are the workspace names last seen in this project. Recorded
	// so that "two workspaces open and no --workspace" can produce the list
	// DESIGN.md §17.1 requires rather than a guess.
	Workspaces []string `json:"workspaces,omitempty"`
}

// targetFlags are the four overrides, spelled identically on every command.
type targetFlags struct {
	dataDir   string
	workspace string
	replica   string
	session   string
	app       string
}

// target is the resolved answer.
type target struct {
	// Project is nil when resolution fell back to an installed app.
	Project *project
	// AppID names the application, from the manifest or from --app.
	AppID string
	// DataDir is the absolute directory holding this replica's state.
	DataDir string
	// Replica is the dev replica's name, e.g. "alice".
	Replica string
	// Workspace is the selected workspace name, empty when the project has
	// at most one and none was requested.
	Workspace string
	// Session is the dev session name, empty for an ephemeral session.
	Session string
}

// defaultReplica is the name a single-replica dev session uses. Named rather
// than numbered because `--replicas 3` gives Alice, Bob, and Carol at v0.1.0,
// and a session that starts as "alice" grows into that without renaming its
// directory (DESIGN.md §17.2).
const defaultReplica = "alice"

// manifestPath returns the manifest's location for a project root.
func manifestPath(root string) string {
	return filepath.Join(root, manifestDir, manifestName)
}

// readManifest loads `.allons/dev.json`. A missing manifest is not an error:
// a project cloned from git has no `.allons/` at all, and the defaults are
// exactly what `new` would have written.
func readManifest(root string) (manifest, error) {
	m := manifest{DataDir: filepath.Join(manifestDir, "dev"), Replicas: []string{defaultReplica}}
	b, err := os.ReadFile(manifestPath(root))
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return m, fmt.Errorf("cannot read %s: %w", manifestPath(root), err)
	}
	var onDisk manifest
	if err := json.Unmarshal(b, &onDisk); err != nil {
		// A corrupt manifest is a broken project, not a bad invocation: it was
		// written by a tool, so a human editing it wrong is not the likely
		// cause and "delete it" is not obviously safe advice.
		return m, &usageError{
			Cause:  fmt.Sprintf("%s is not valid JSON: %v", filepath.Join(manifestDir, manifestName), err),
			Action: "Delete it and run `allons dev` — it is regenerated, and holds no data.",
		}
	}
	if onDisk.DataDir == "" {
		onDisk.DataDir = m.DataDir
	}
	if len(onDisk.Replicas) == 0 {
		onDisk.Replicas = m.Replicas
	}
	return onDisk, nil
}

// writeManifest saves the manifest, creating `.allons/` if needed.
func writeManifest(root string, m manifest) error {
	dir := filepath.Join(root, manifestDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("cannot create %s: %w", dir, err)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot encode the dev manifest: %w", err)
	}
	return os.WriteFile(manifestPath(root), append(b, '\n'), 0o644)
}

// resolveTarget answers all four questions for one invocation.
//
// The order is fixed: an explicit flag always wins, the project manifest
// answers what no flag did, and `--app` is the fallback for running outside a
// project entirely. Anything left with more than one candidate is an error
// carrying the list.
func resolveTarget(c *cmdFlags, e *env) (*target, error) {
	tf := c.target
	if tf.app != "" {
		return installedTarget(tf)
	}

	// The project is resolved before the manifest is read, so that -C selects
	// which `.allons/dev.json` applies (DESIGN.md §17.1).
	proj, err := c.project(e)
	if err != nil {
		return nil, err
	}
	m, err := readManifest(proj.Root)
	if err != nil {
		return nil, err
	}

	t := &target{Project: proj, AppID: m.AppID, Session: m.Session}
	if tf.session != "" {
		t.Session = tf.session
	}

	t.Replica, err = pick("replica", tf.replica, m.Replicas)
	if err != nil {
		return nil, err
	}
	t.Workspace, err = pick("workspace", tf.workspace, m.Workspaces)
	if err != nil {
		return nil, err
	}

	base := tf.dataDir
	if base == "" {
		base = m.DataDir
		if t.Session != "" {
			// A named session is a sibling of the ephemeral one, so switching
			// between them never touches the other's databases.
			base = filepath.Join(base, "sessions", t.Session)
		}
	}
	if !filepath.IsAbs(base) {
		base = filepath.Join(proj.Root, base)
	}
	t.DataDir = filepath.Join(base, t.Replica)
	return t, nil
}

// installedTarget resolves `--app <AppID>` for a command run outside a
// project. It mirrors local.Open's own default so that the CLI inspects the
// directory the application actually uses.
func installedTarget(tf targetFlags) (*target, error) {
	t := &target{AppID: tf.app, Replica: tf.replica, Workspace: tf.workspace, Session: tf.session}
	t.DataDir = tf.dataDir
	if t.DataDir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return nil, &usageError{
				Cause:  fmt.Sprintf("cannot locate the user configuration directory: %v", err),
				Action: "Name the directory explicitly with `--data-dir`.",
			}
		}
		t.DataDir = filepath.Join(base, tf.app)
	}
	if !filepath.IsAbs(t.DataDir) {
		abs, err := filepath.Abs(t.DataDir)
		if err != nil {
			return nil, fmt.Errorf("cannot resolve %s: %w", t.DataDir, err)
		}
		t.DataDir = abs
	}
	return t, nil
}

// pick applies the one rule that matters: an explicit choice wins, one
// candidate needs no choice, and anything else is an error carrying the list
// (DESIGN.md §17.1).
func pick(what, explicit string, candidates []string) (string, error) {
	if explicit != "" {
		if len(candidates) > 0 && !contains(candidates, explicit) {
			return "", &usageError{
				Cause:  fmt.Sprintf("no %s named %q in this project", what, explicit),
				Action: "Available:\n" + list(candidates),
			}
		}
		return explicit, nil
	}
	switch len(candidates) {
	case 0:
		return "", nil
	case 1:
		return candidates[0], nil
	default:
		return "", &usageError{
			Cause:  fmt.Sprintf("this project has %d %ss and none was named", len(candidates), what),
			Action: fmt.Sprintf("Pass --%s with one of:\n", what) + list(candidates),
		}
	}
}

// list renders candidates one per line, sorted, for an ambiguity message.
func list(candidates []string) string {
	sorted := append([]string(nil), candidates...)
	sort.Strings(sorted)
	var b strings.Builder
	for i, c := range sorted {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("  " + c)
	}
	return b.String()
}

func contains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}
