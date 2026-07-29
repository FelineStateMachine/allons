// Package codegen turns a hand-written schema/ directory into everything an
// Allons application runs on: the consolidated DDL, the numbered forward
// migrations, the schema registry, and one typed repository package per model.
//
// Three properties are load-bearing and are why this is a package rather than a
// script:
//
//   - The draft is recomputed, never appended to. It is always the difference
//     between the last sealed migration and what schema/ asks for right now, so
//     renaming a field three times in an afternoon produces one migration
//     (DESIGN.md §6.4).
//   - Migrations are additive-only, enforced. A removed field, a renamed
//     column, or a changed replicated type is refused with the alternative in
//     the message, which is what makes running an older binary against a newer
//     database a non-event (DESIGN.md §5.3).
//   - Output is atomic and mtime-stable. Everything is built in memory first,
//     and only files whose bytes changed are swapped in — otherwise every save
//     would invalidate gopls, `go test` caching, and every file watcher over
//     the whole gen/ tree (DESIGN.md §17.2).
//
// The package prints nothing. Diagnostics come back as errors in the framework's
// house style — one sentence of cause, one of action (DESIGN.md §14.6) — and
// everything else comes back in Result, so the CLI decides what reaches the
// terminal.
package codegen

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"lukechampine.com/blake3"

	"github.com/FelineStateMachine/allons/local"
)

// Options controls one generation run.
type Options struct {
	// Root is the project directory: the one holding schema/, migrations/, and
	// gen/.
	Root string
	// DryRun reports what would change and writes nothing. This is
	// `allons generate --check`, the CI gate that fails on stale output and so
	// makes committing generated code safe (DESIGN.md §5.3).
	DryRun bool
	// Progress receives one line before a step that takes noticeable time —
	// today only the first `go tool sqlc`, which compiles sqlc. The package
	// still prints nothing; the CLI decides what reaches the terminal
	// (DESIGN.md §17.2).
	Progress func(string)
}

// DraftInfo describes the unsealed migration a run left behind.
type DraftInfo struct {
	// Number is the number the draft will take when it is sealed.
	Number int
	// Path is the draft's location, relative to Root.
	Path string
	// Destructive reports that the dev database was built from a draft this one
	// does not extend, so it cannot be carried forward. The CLI turns this into
	// the "dev database reset" message; the generator deliberately prints
	// nothing itself (DESIGN.md §6.4).
	Destructive bool
	// Reasons lists the changes that made it destructive, in the shape
	// "notes.Note Pinned bool → string".
	Reasons []string
}

// Result is what one generation did.
type Result struct {
	// Written, Unchanged, and Removed are paths relative to Root. A run that
	// changed nothing reports everything as Unchanged, and every one of those
	// files still has the modification time it had before.
	Written   []string
	Unchanged []string
	Removed   []string

	// Draft is non-nil when the schema is ahead of the sealed migrations.
	Draft *DraftInfo

	// Changes explains every difference from the sealed schema, classified.
	Changes []Change

	// AppSchemaVersion is the version this build advertises, and Hash is what
	// peers compare it against.
	AppSchemaVersion uint32
	Hash             [32]byte

	// SQLC reports what the read-side step did: which queries the fence
	// checked, and whether sqlc itself ran over them.
	SQLC SQLCStatus
}

// Stale reports whether anything on disk differed from what was generated,
// which is what `--check` fails on.
func (r Result) Stale() bool { return len(r.Written) > 0 || len(r.Removed) > 0 }

// Generate reads schema/, diffs it against the sealed migrations, and writes
// gen/ and the draft migration.
//
// Nothing reaches disk unless every step succeeds, so a syntax error in
// schema/note.go leaves the previously generated code — and the application
// running on it — completely intact.
func Generate(opts Options) (Result, error) {
	models, p, err := load(opts.Root)
	if err != nil {
		return Result{}, err
	}
	if err := refuseForbidden(p); err != nil {
		return Result{}, err
	}

	genImport := genImportBase(opts.Root)

	// The read side is checked before anything is written, so a query that
	// would mutate state fails the whole generation rather than shipping
	// alongside output that looks fine (DESIGN.md §5.3).
	queries, normalized, err := checkQueries(opts.Root, p.Desired)
	if err != nil {
		return Result{}, err
	}
	projections, err := scanProjections(opts.Root, genImport)
	if err != nil {
		return Result{}, err
	}
	if err := checkProjectionPackage(projections, p.Desired); err != nil {
		return Result{}, err
	}

	hash := schemaHash(p)
	set, err := buildFileset(p, models, hash, genImport, projections)
	if err != nil {
		return Result{}, err
	}
	if len(queries) > 0 {
		set.add(sqlcConfigPath, sqlcConfig(p.Desired))
		for path, content := range normalized {
			set.add(path, content)
		}
	}

	w, err := sync(opts.Root, set, opts.DryRun)
	res := Result{
		Written:          w.Written,
		Unchanged:        w.Unchanged,
		Removed:          w.Removed,
		Changes:          p.Changes,
		AppSchemaVersion: p.AppSchemaVersion,
		Hash:             hash,
		SQLC:             SQLCStatus{Queries: queries},
	}
	if err != nil {
		return res, err
	}
	if p.DraftSQL != "" {
		res.Draft = &DraftInfo{
			Number:      p.DraftNumber,
			Path:        draftPath(p.DraftNumber),
			Destructive: len(p.Destructive) > 0,
			Reasons:     p.Destructive,
		}
	}

	// sqlc runs last, and only for real: it writes gen/db itself, so it needs
	// gen/schema.sql on disk. --check compares what allons would write, and
	// invoking a code generator is not that.
	if len(queries) > 0 && !opts.DryRun {
		status := runSQLC(opts.Root, opts.Progress)
		status.Queries = queries
		res.SQLC = status
	}
	return res, nil
}

// ProtocolCheck explains each difference between the sealed schema and the
// current one rather than merely classifying it: which field, why it is
// compatible or requires a bump or is forbidden, and what to do instead
// (DESIGN.md §6.4).
//
// It reports forbidden changes rather than failing on them — that is the whole
// point of asking.
func ProtocolCheck(root string) ([]Change, error) {
	_, p, err := load(root)
	if err != nil {
		return nil, err
	}
	return p.Changes, nil
}

// Seal freezes the draft: it takes the next number and the given name, records
// its SHA-256 in migrations/lock.json, bumps app_schema_version when the change
// is semantic, and regenerates so that gen/ reflects the sealed state
// (DESIGN.md §6.4).
func Seal(root, name string) error {
	models, p, err := load(root)
	if err != nil {
		return err
	}
	if err := refuseForbidden(p); err != nil {
		return err
	}
	if p.DraftSQL == "" {
		return errf("there is no draft migration to seal",
			"The schema is already in step with migrations/; edit schema/ and regenerate first.")
	}
	id := identifier(name)
	if id == "" || id == "draft" {
		return errf(fmt.Sprintf("%q is not a usable migration name", name),
			"Give it a short description of the change, such as `add_tags`.")
	}

	version := p.AppSchemaVersion
	minReadable := p.AppSchemaMinReadable
	if p.Semantic {
		// A new field changes what an operation means, so the version peers
		// negotiate on has to move with it. An index-only migration does not
		// (DESIGN.md §6.3).
		version++
		minReadable = 1
	}

	sql := renderMigration(p.DraftNumber, id, p.DraftStmts, models, version, minReadable)
	sealedPath := filepath.Join(root, "migrations", fmt.Sprintf("%04d_%s.sql", p.DraftNumber, id))
	if _, err := os.Stat(sealedPath); err == nil {
		return errf(fmt.Sprintf("migrations/%04d_%s.sql already exists", p.DraftNumber, id),
			"Pick a different name, or run `allons schema rebase` if a branch sealed this number first.")
	}
	if err := os.WriteFile(sealedPath, []byte(sql), 0o644); err != nil {
		return errf(fmt.Sprintf("cannot write the sealed migration: %v", err),
			"Check the migrations directory's permissions.")
	}

	lock := p.Lock
	lock.Migrations = append(lock.Migrations, lockEntry{
		Number:           p.DraftNumber,
		Name:             id,
		SHA256:           sha256Hex([]byte(sql)),
		AppSchemaVersion: version,
	})
	encoded, err := renderLock(lock)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "migrations", "lock.json"), encoded, 0o644); err != nil {
		return errf(fmt.Sprintf("cannot write migrations/lock.json: %v", err),
			"Check the migrations directory's permissions.")
	}
	if p.ExistingDraft != nil {
		if err := os.Remove(p.ExistingDraft.Path); err != nil {
			return errf(fmt.Sprintf("cannot remove the sealed draft: %v", err),
				"Delete it by hand; the sealed migration is already written.")
		}
	}

	// Regenerating is not optional: gen/registry.go carries the version and the
	// hash that just changed.
	_, err = Generate(Options{Root: root})
	return err
}

// load parses schema/ and computes the migration plan.
func load(root string) ([]local.Model, *plan, error) {
	models, err := ParseDir(filepath.Join(root, "schema"))
	if err != nil {
		return nil, nil, err
	}
	p, err := buildPlan(root, models)
	if err != nil {
		return nil, nil, err
	}
	return models, p, nil
}

// refuseForbidden turns the plan's forbidden changes into one diagnostic. Every
// one of them names the alternative, because "you cannot do that" without
// "do this instead" is where a developer's afternoon goes.
func refuseForbidden(p *plan) error {
	bad := p.forbidden()
	if len(bad) == 0 {
		return nil
	}
	var cause, action strings.Builder
	cause.WriteString("the schema change is not additive, and migrations are additive-only")
	for i, c := range bad {
		if i > 0 {
			action.WriteString("\n")
		}
		fmt.Fprintf(&action, "%s %s — %s", c.Target, c.Detail, c.Reason)
		if c.Suggest != "" {
			action.WriteString("\n  " + c.Suggest)
		}
	}
	return errf(cause.String(), action.String())
}

// schemaHash is BLAKE3 over the canonical descriptor plus the payload
// field-number assignment.
//
// The assignment is here rather than in local.Schema.Canonical because nothing
// at runtime re-derives it — the hash ships as a literal in gen/registry.go — and
// because Canonical sorts fields by name, so reordering a struct changes no
// hashed value while renumbering every payload field after the move. Two builds
// that number a payload differently must hard-reject each other rather than read
// one another's fields through the wrong names (DESIGN.md §10.2).
//
// A draft mixes its own digest in, so that a draft build cannot claim the hash
// of any sealed build. That is what makes "a draft can only sync with an
// identical draft" true by construction rather than by policy (DESIGN.md §6.4).
func schemaHash(p *plan) [32]byte {
	h := blake3.New(32, nil)
	s := local.Schema{
		AppSchemaVersion:     p.AppSchemaVersion,
		AppSchemaMinReadable: p.AppSchemaMinReadable,
		Models:               p.Desired,
	}
	h.Write([]byte(s.Canonical()))
	h.Write([]byte(payloadCanonical(p.Desired)))
	if p.DraftSQL != "" {
		h.Write([]byte("draft\t" + sha256Hex([]byte(p.DraftSQL)) + "\n"))
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// genImportBase is the Go import path of the project's gen/ directory, which
// gen/registry.go needs in order to import each model package and register its
// reducers.
//
// It is resolved here rather than passed in so that Generate works from a bare
// project root — the CLI, `go generate`, and this package's own tests all reach
// it the same way. The walk is the one in cmd/allons: the module root is the
// nearest ancestor holding go.mod, and the project's path within it extends the
// module path exactly as the Go toolchain resolves it.
//
// A project outside any module still generates. The import path is then written
// relative, which does not build — but neither does a directory that is not in a
// module, so the failure is already there and this does not add one.
func genImportBase(root string) string {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "gen"
	}
	dir := abs
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
			mod := modulePath(string(b))
			if mod == "" {
				return "gen"
			}
			rel, err := filepath.Rel(dir, abs)
			if err != nil || rel == "." {
				return mod + "/gen"
			}
			return mod + "/" + filepath.ToSlash(rel) + "/gen"
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "gen"
		}
		dir = parent
	}
}

// modulePath extracts the module path from go.mod's contents. A hand-rolled
// scan rather than golang.org/x/mod: one line out of one file is a poor trade
// for a module dependency, and the CLI already makes the same call.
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

func draftPath(number int) string {
	return fmt.Sprintf("migrations/%04d_draft.sql", number)
}

// buildFileset produces every byte of one generation. Failures here happen
// before anything is opened for writing, which is the atomicity guarantee.
func buildFileset(p *plan, models []local.Model, hash [32]byte, importBase string, projections *projectionSet) (*fileset, error) {
	set := newFileset()

	set.add("gen/schema.sql", []byte(schemaSQL(p.desired)+projectionSQL(projections)))

	registry, err := render("registry.go", registryTemplate, buildRegistry(p, hash, importBase, projections))
	if err != nil {
		return nil, err
	}
	set.add("gen/registry.go", registry)

	fingerprint, err := render("fingerprint.go", fingerprintTemplate, buildFingerprint(p.Desired))
	if err != nil {
		return nil, err
	}
	set.add("gen/fingerprint.go", fingerprint)

	for _, m := range models {
		g := build(m)
		for _, f := range []struct {
			name string
			tmpl string
		}{
			{"topic.go", topicTemplate},
			{"repo.go", repoTemplate},
			{"update.go", updateTemplate},
			{"query.go", queryTemplate},
			{"codec.go", codecTemplate},
			{"reducer.go", reducerTemplate},
		} {
			out, err := render(m.Package+"/"+f.name, f.tmpl, g)
			if err != nil {
				return nil, err
			}
			set.add("gen/"+m.Package+"/"+f.name, out)
		}
	}

	// The migrations are copied under gen/ so that registry.go's //go:embed is
	// self-contained; migrations/ at the root stays the reviewed original and is
	// never rewritten from here — a sealed migration is frozen, and silently
	// restoring one would hide the edit rather than surface it.
	for _, f := range p.Sealed {
		set.add("gen/migrations/"+f.filename(), []byte(f.SQL))
	}
	if p.DraftSQL != "" {
		name := fmt.Sprintf("%04d_draft.sql", p.DraftNumber)
		set.add("migrations/"+name, []byte(p.DraftSQL))
		set.add("gen/migrations/"+name, []byte(p.DraftSQL))
	}
	return set, nil
}
