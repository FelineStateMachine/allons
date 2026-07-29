package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/FelineStateMachine/allons/internal/codegen"
	"github.com/FelineStateMachine/allons/local"
)

// The draft-migration workflow is the one a developer touches more than any
// other, so its two verbs are deliberately small: `seal` freezes, `--status`
// reports, and nothing else in the CLI can create or destroy a migration
// (DESIGN.md §6.4).

func cmdSchema(e *env, args []string) int {
	if len(args) == 0 {
		u := &ui{out: e.Out, err: e.Err}
		return u.failWith(&usageError{
			Cause:  "allons schema needs a subcommand",
			Action: "seal [name]   freeze the draft migration\nexplain <field>   which CRDT kind fits, and what the alternatives cost",
		}, exitUsage)
	}
	switch args[0] {
	case "seal":
		return cmdSchemaSeal(e, args[1:])
	case "explain":
		return cmdSchemaExplain(e, args[1:])
	case "rebase":
		// DESIGN.md §6.5. Rebasing renumbers *unreleased* migrations, and the
		// released/unreleased distinction is recorded by `allons release`,
		// which does not exist yet.
		return notImplemented(&ui{out: e.Out, err: e.Err}, "schema rebase", "the release workflow at v1.0.0")
	default:
		u := &ui{out: e.Out, err: e.Err}
		return u.failWith(usagef("unknown schema subcommand %q", args[0]), exitUsage)
	}
}

// ── seal ────────────────────────────────────────────────────────────────────

func cmdSchemaSeal(e *env, args []string) int {
	c := newFlags(e, "schema seal")
	status := c.Bool("status", false, "show the current draft and what it would become")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	proj, err := c.project(e)
	if err != nil {
		return u.failWith(err, exitCodeFor(err))
	}

	if *status {
		return schemaStatus(u, proj)
	}
	if c.NArg() > 1 {
		return u.failWith(&usageError{
			Cause:  "allons schema seal takes at most one argument, the migration's name",
			Action: "Try `allons schema seal add_tags`.",
		}, exitUsage)
	}

	// A dry run first, so that "there is nothing to seal" is a sentence rather
	// than a stack trace from the sealer.
	res, err := codegen.Generate(codegen.Options{Root: proj.Root, DryRun: true})
	if err != nil {
		return u.fail(err)
	}
	if res.Draft == nil {
		return u.failWith(&usageError{
			Cause: "there is no draft migration to seal",
			Action: "Edit schema/ and run `allons generate` first, " +
				"or run `allons schema seal --status` to confirm.",
		}, exitFailed)
	}
	before, number := res.AppSchemaVersion, res.Draft.Number

	if err := codegen.Seal(proj.Root, c.Arg(0)); err != nil {
		return u.fail(err)
	}

	// Re-read rather than predict: seal assigns the migration's real name and
	// decides whether the change was semantic, and reporting what it actually
	// did is the only version of this line that cannot drift.
	after, err := codegen.Generate(codegen.Options{Root: proj.Root, DryRun: true})
	if err != nil {
		return u.fail(err)
	}
	sealed := sealedName(proj, number)
	parts := []string{"sealed", sealed}
	fields := map[string]any{"migration": sealed, "number": number, "app_schema": after.AppSchemaVersion}
	if after.AppSchemaVersion != before {
		parts = append(parts, fmt.Sprintf("app_schema %d → %d", before, after.AppSchemaVersion))
		fields["app_schema_was"] = before
	}
	u.note("sealed", fields, parts...)
	return exitOK
}

// schemaStatus renders the draft and what sealing would make of it.
func schemaStatus(u *ui, proj *project) int {
	res, err := codegen.Generate(codegen.Options{Root: proj.Root, DryRun: true})
	if err != nil {
		return u.fail(err)
	}
	if res.Draft == nil {
		u.note("clean", map[string]any{"app_schema": res.AppSchemaVersion},
			"no draft", fmt.Sprintf("app_schema %d", res.AppSchemaVersion))
		return exitOK
	}
	d := res.Draft
	if u.asJSON {
		u.emit("draft", map[string]any{
			"path": d.Path, "number": d.Number, "semantic": semantic(res),
			"app_schema": res.AppSchemaVersion, "destructive": d.Destructive,
			"reasons": d.Reasons, "changes": changeFields(res.Changes),
		})
		return exitOK
	}

	rows := []kv{
		{"draft", d.Path},
		{"seals as", fmt.Sprintf("migrations/%04d_<name>.sql", d.Number)},
	}
	if semantic(res) {
		rows = append(rows, kv{"app_schema", fmt.Sprintf("%d → %d", res.AppSchemaVersion, res.AppSchemaVersion+1)})
	} else {
		rows = append(rows, kv{"app_schema", fmt.Sprintf("%d — unchanged, the draft carries no model change", res.AppSchemaVersion)})
	}
	for i, ch := range res.Changes {
		key := ""
		if i == 0 {
			key = "changes"
		}
		// Parenthesised rather than column-aligned: renderKV wraps on words, so
		// a second column would come apart on a narrow terminal.
		rows = append(rows, kv{key, ch.Target + " " + ch.Detail + " (" + severityLabel(ch.Severity) + ")"})
	}
	if d.Destructive {
		for i, reason := range d.Reasons {
			key := ""
			if i == 0 {
				key = "resets"
			}
			rows = append(rows, kv{key, reason})
		}
	}
	fmt.Fprint(u.out, renderKV(rows))
	return exitOK
}

// semantic reports whether sealing this draft moves app_schema_version. Any
// difference in the model descriptor does; a draft that only adds a local
// index changes storage without changing what an operation means, and costs
// nothing in protocol compatibility (DESIGN.md §6.3).
func semantic(res codegen.Result) bool { return len(res.Changes) > 0 }

// sealedName finds the migration that took number, so the status line names
// the file that now exists rather than the one that used to.
func sealedName(proj *project, number int) string {
	prefix := fmt.Sprintf("%04d_", number)
	entries, err := os.ReadDir(filepath.Join(proj.Root, "migrations"))
	if err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), prefix) && strings.HasSuffix(entry.Name(), ".sql") {
				return filepath.ToSlash(filepath.Join("migrations", entry.Name()))
			}
		}
	}
	return fmt.Sprintf("migrations/%04d_*.sql", number)
}

// ── explain ─────────────────────────────────────────────────────────────────

func cmdSchemaExplain(e *env, args []string) int {
	c := newFlags(e, "schema explain")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	if c.NArg() != 1 {
		return u.failWith(&usageError{
			Cause:  "allons schema explain takes one argument, the field to explain",
			Action: "Try `allons schema explain schema.Note.Tags`.",
		}, exitUsage)
	}
	ref := c.Arg(0)
	modelName, fieldName, err := parseFieldRef(ref)
	if err != nil {
		return u.failWith(err, exitUsage)
	}

	proj, err := c.project(e)
	if err != nil {
		return u.failWith(err, exitCodeFor(err))
	}
	models, err := codegen.ParseDir(proj.schemaDir())
	if err != nil {
		return u.fail(err)
	}

	model, ok := findModel(models, modelName)
	if !ok {
		return u.failWith(&usageError{
			Cause:  fmt.Sprintf("no model named %s in schema/", modelName),
			Action: "Declared models:\n" + list(modelNames(models)),
		}, exitUsage)
	}
	field, ok := model.Field(fieldName)
	if !ok {
		return u.failWith(&usageError{
			Cause:  fmt.Sprintf("%s has no field named %s", model.Name, fieldName),
			Action: "Fields on " + model.Name + ":\n" + list(fieldNames(model)),
		}, exitUsage)
	}

	a := adviseKind(field)
	if u.asJSON {
		u.emit("explain", map[string]any{
			"field": ref, "model": model.Name, "name": field.Name,
			"go_type": field.GoType, "declared": string(field.Kind),
			"suggested": string(a.Suggested), "why": a.Why,
			"instead": a.Instead, "also": a.Also,
		})
		return exitOK
	}
	fmt.Fprint(u.out, renderKV([]kv{
		{"suggested", string(a.Suggested)},
		{"why", a.Why},
		{"instead", a.Instead},
		{"also", a.Also},
	}))
	return exitOK
}

// parseFieldRef reads `schema.Note.Tags`, `Note.Tags`, or any longer package
// qualification. Only the last two components carry meaning, so a developer
// can paste whatever their editor gave them.
func parseFieldRef(ref string) (model, field string, err error) {
	parts := strings.Split(ref, ".")
	if len(parts) < 2 || parts[len(parts)-1] == "" || parts[len(parts)-2] == "" {
		return "", "", &usageError{
			Cause:  fmt.Sprintf("%q does not name a field", ref),
			Action: "Write it as Model.Field, for example `schema.Note.Tags`.",
		}
	}
	return parts[len(parts)-2], parts[len(parts)-1], nil
}

func findModel(models []local.Model, name string) (local.Model, bool) {
	for _, m := range models {
		if m.Name == name {
			return m, true
		}
	}
	return local.Model{}, false
}

func modelNames(models []local.Model) []string {
	out := make([]string, len(models))
	for i, m := range models {
		out[i] = m.Name
	}
	return out
}

func fieldNames(m local.Model) []string {
	out := make([]string, len(m.Fields))
	for i, f := range m.Fields {
		out[i] = f.Name
	}
	return out
}
