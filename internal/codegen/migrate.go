package codegen

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// The draft workflow, in one sentence: the draft is always recomputed as the
// difference between the last sealed migration and what schema/ asks for right
// now, never appended to.
//
// That single rule is what makes renaming a field three times during an
// afternoon produce one migration instead of three (DESIGN.md §6.4). Nothing
// accumulates, so nothing has to be un-accumulated; the draft is a function of
// the current schema, exactly like every other generated artifact.

// Severity classifies one schema change against the peers already in the field.
type Severity string

const (
	// Compatible means peers on the previous schema keep working: the change is
	// additive, and what they do not understand they quarantine (DESIGN.md §10.2).
	Compatible Severity = "compatible"
	// RequiresBump means the change is legal but alters what an operation
	// means, so app_schema_version has to move with it.
	RequiresBump Severity = "requires-bump"
	// Forbidden means the generator refuses: the change would either drop data
	// or make two builds disagree about the same wire payload.
	Forbidden Severity = "forbidden"
)

// Change is one difference between the sealed schema and the current one,
// explained rather than merely classified — which field, why it lands where it
// does, and what to do instead (DESIGN.md §6.4).
type Change struct {
	// Target is the qualified model, e.g. "notes.Note".
	Target string
	// Field is the Go field name, empty for a model-level change.
	Field string
	// Detail is the one-line summary, e.g. "+Tags []string orset".
	Detail   string
	Severity Severity
	// Reason says why the change lands in that severity.
	Reason string
	// Suggest names the alternative. Empty when the change is fine as it is.
	Suggest string
}

func (c Change) String() string {
	s := c.Target + " " + c.Detail + "  " + string(c.Severity)
	if c.Reason != "" {
		s += "  " + c.Reason
	}
	return s
}

// ── migration files ─────────────────────────────────────────────────────────

var reMigrationFile = regexp.MustCompile(`^(\d{4})_(.+)\.sql$`)

// migrationFile is one file in migrations/.
type migrationFile struct {
	Number int
	Name   string
	Draft  bool
	Path   string
	SQL    string
}

func (m migrationFile) filename() string {
	return fmt.Sprintf("%04d_%s.sql", m.Number, m.Name)
}

// readMigrations lists migrations/ in numeric order. At most one draft may
// exist; two would mean two answers to "what has not been sealed yet".
func readMigrations(dir string) ([]migrationFile, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errf(fmt.Sprintf("cannot read %s: %v", dir, err),
			"The migrations directory is created on the first generate; check its permissions.")
	}

	var out []migrationFile
	seen := map[int]string{}
	drafts := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := reMigrationFile.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		mf := migrationFile{Number: n, Name: m[2], Draft: m[2] == "draft", Path: filepath.Join(dir, e.Name())}
		if mf.Draft {
			drafts++
		} else if prev, dup := seen[n]; dup {
			return nil, errf(
				fmt.Sprintf("migrations %s and %s share the number %04d", prev, e.Name(), n),
				"Two branches sealed the same number; run `allons schema rebase` to renumber the unreleased one.")
		} else {
			seen[n] = e.Name()
		}
		b, err := os.ReadFile(mf.Path)
		if err != nil {
			return nil, errf(fmt.Sprintf("cannot read migration %s: %v", e.Name(), err),
				"Migrations are read on every generate; check the file's permissions.")
		}
		mf.SQL = string(b)
		out = append(out, mf)
	}
	if drafts > 1 {
		return nil, errf(
			fmt.Sprintf("migrations/ holds %d draft migrations, and exactly one may exist", drafts),
			"Delete all but one; a draft is scratch space and is never committed (DESIGN.md §6.4).")
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Number != out[j].Number {
			return out[i].Number < out[j].Number
		}
		return !out[i].Draft && out[j].Draft
	})
	return out, nil
}

// ── the descriptor block ────────────────────────────────────────────────────

const (
	descriptorBegin = "-- allons:descriptor begin"
	descriptorEnd   = "-- allons:descriptor end"
)

// Every migration carries a commented copy of the model descriptor it results
// in. Without it, "did this field's CRDT kind change" would have to be inferred
// from column shapes — and lww over a bool is indistinguishable from a
// tombstone by DDL alone. Recording the answer costs a few lines per migration
// and makes protocol-check exact rather than heuristic.

func renderDescriptor(models []local.Model, version, minReadable uint32) string {
	s := local.Schema{AppSchemaVersion: version, AppSchemaMinReadable: minReadable, Models: models}
	var b strings.Builder
	b.WriteString(descriptorBegin + "\n")
	for _, line := range strings.Split(strings.TrimRight(s.Canonical(), "\n"), "\n") {
		b.WriteString("-- " + line + "\n")
	}
	b.WriteString(descriptorEnd)
	return b.String()
}

// parseDescriptor reads the block back. A migration without one predates the
// convention or was hand-written; the caller decides what that means.
func parseDescriptor(sql, file string) ([]local.Model, bool, error) {
	begin := strings.Index(sql, descriptorBegin)
	if begin < 0 {
		return nil, false, nil
	}
	end := strings.Index(sql[begin:], descriptorEnd)
	if end < 0 {
		return nil, false, at(file, 0,
			"the migration's descriptor block is not closed",
			"Regenerate the migration; the block is generator-authored and must not be edited.")
	}
	body := sql[begin+len(descriptorBegin) : begin+end]

	byName := map[string]*local.Model{}
	var order []string
	for _, raw := range strings.Split(body, "\n") {
		line, ok := strings.CutPrefix(strings.TrimSpace(raw), "-- ")
		if !ok {
			continue
		}
		parts := strings.Split(line, "\t")
		switch parts[0] {
		case "model":
			if len(parts) != 4 {
				return nil, false, descriptorMalformed(file, line)
			}
			byName[parts[1]] = &local.Model{Name: parts[1], Table: parts[2], Package: parts[2], Topic: parts[3]}
			order = append(order, parts[1])
		case "field":
			if len(parts) != 8 {
				return nil, false, descriptorMalformed(file, line)
			}
			m, ok := byName[parts[1]]
			if !ok {
				return nil, false, descriptorMalformed(file, line)
			}
			kind, err := local.ParseKind(parts[4])
			if err != nil {
				return nil, false, descriptorMalformed(file, line)
			}
			f, ferr := buildField(parts[2], kind, parts[5])
			if ferr != nil {
				return nil, false, descriptorMalformed(file, line)
			}
			f.Column = parts[3]
			f.Elem = parts[6]
			f.Deprecated = parts[7] == "true"
			m.Fields = append(m.Fields, f)
		}
	}
	out := make([]local.Model, 0, len(order))
	for _, n := range order {
		out = append(out, *byName[n])
	}
	return out, true, nil
}

func descriptorMalformed(file, line string) error {
	return at(file, 0,
		fmt.Sprintf("the migration's descriptor block has an unreadable entry: %q", line),
		"Regenerate the migration; the block is generator-authored and must not be edited.")
}

// ── lock.json ───────────────────────────────────────────────────────────────

// lockEntry is one sealed migration's record. One line per migration, sorted by
// number, so two branches that each seal a migration merge textually rather
// than conflicting (DESIGN.md §6.5).
type lockEntry struct {
	Number           int    `json:"number"`
	Name             string `json:"name"`
	SHA256           string `json:"sha256"`
	AppSchemaVersion uint32 `json:"app_schema_version"`
	// Released reports whether `allons release` has shipped this migration.
	// A released migration can never be renumbered: its number is baked into a
	// schema hash somebody's laptop is already comparing against.
	Released bool `json:"released"`
}

type lockFile struct {
	Version    int         `json:"version"`
	Migrations []lockEntry `json:"migrations"`
}

func (l lockFile) entry(number int) (lockEntry, bool) {
	for _, e := range l.Migrations {
		if e.Number == number {
			return e, true
		}
	}
	return lockEntry{}, false
}

// appSchemaVersion is the version the sealed history has reached.
func (l lockFile) appSchemaVersion() uint32 {
	var v uint32
	for _, e := range l.Migrations {
		if e.AppSchemaVersion > v {
			v = e.AppSchemaVersion
		}
	}
	return v
}

// highestReleased returns the number of the newest released migration, or 0.
func (l lockFile) highestReleased() int {
	n := 0
	for _, e := range l.Migrations {
		if e.Released && e.Number > n {
			n = e.Number
		}
	}
	return n
}

func readLock(path string) (lockFile, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return lockFile{Version: 1}, nil
	}
	if err != nil {
		return lockFile{}, errf(fmt.Sprintf("cannot read %s: %v", path, err),
			"lock.json records which migrations are frozen; restore it from version control.")
	}
	var l lockFile
	if err := json.Unmarshal(b, &l); err != nil {
		return lockFile{}, errf(fmt.Sprintf("%s is not valid JSON: %v", path, err),
			"A merge conflict was probably left in it; take either side and run `allons generate`.")
	}
	if l.Version == 0 {
		l.Version = 1
	}
	sort.Slice(l.Migrations, func(i, j int) bool { return l.Migrations[i].Number < l.Migrations[j].Number })
	return l, nil
}

// renderLock writes one migration per line by hand rather than through
// MarshalIndent, because the line-per-entry layout is the whole reason the file
// merges cleanly and an encoder's idea of indentation is not stable enough to
// rely on for that.
func renderLock(l lockFile) ([]byte, error) {
	sort.Slice(l.Migrations, func(i, j int) bool { return l.Migrations[i].Number < l.Migrations[j].Number })
	var b strings.Builder
	b.WriteString("{\n  \"version\": 1,\n  \"migrations\": [\n")
	for i, e := range l.Migrations {
		line, err := json.Marshal(e)
		if err != nil {
			return nil, fmt.Errorf("codegen: encode lock entry %d: %w", e.Number, err)
		}
		b.WriteString("    ")
		b.Write(line)
		if i < len(l.Migrations)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("  ]\n}\n")
	return []byte(b.String()), nil
}

// ── the plan ────────────────────────────────────────────────────────────────

// plan is what the generator knows after reading migrations/ and comparing the
// sealed history against what schema/ now asks for.
type plan struct {
	// Sealed is the frozen history, in order.
	Sealed []migrationFile
	// ExistingDraft is the draft found on disk, if any.
	ExistingDraft *migrationFile
	Lock          lockFile

	// BaselineModels is the descriptor the sealed history results in.
	BaselineModels []local.Model
	// ReleasedModels is the descriptor at the newest released migration, which
	// is what "a released field" means.
	ReleasedModels []local.Model
	Desired        []local.Model

	baseline *image
	desired  *image

	// DraftNumber is the number the draft takes, sealed or not.
	DraftNumber int
	// DraftSQL is the migration the current schema implies. Empty when the
	// schema is in step with the sealed history and no draft is needed.
	DraftSQL string
	// DraftStmts is the same content before it was wrapped in a header, so that
	// Seal can re-render it with the sealed header and the bumped version
	// rather than patching text.
	DraftStmts []string
	// Destructive lists the reasons the dev database cannot be carried forward.
	Destructive []string
	// Semantic reports whether sealing would bump app_schema_version.
	Semantic bool
	Changes  []Change

	// AppSchemaVersion is the version this build advertises. A draft build
	// advertises the baseline version and sets Draft, so its schema hash is
	// derived from the unsealed descriptor and can only match another draft
	// build (DESIGN.md §6.4).
	AppSchemaVersion     uint32
	AppSchemaMinReadable uint32
}

// forbidden returns the changes the generator refuses to act on.
func (p *plan) forbidden() []Change {
	var out []Change
	for _, c := range p.Changes {
		if c.Severity == Forbidden {
			out = append(out, c)
		}
	}
	return out
}

func buildPlan(root string, models []local.Model) (*plan, error) {
	migDir := filepath.Join(root, "migrations")
	files, err := readMigrations(migDir)
	if err != nil {
		return nil, err
	}
	lock, err := readLock(filepath.Join(migDir, "lock.json"))
	if err != nil {
		return nil, err
	}

	p := &plan{Lock: lock, Desired: models, desired: desiredImage(models)}
	p.baseline = newImage()
	released := lock.highestReleased()

	for _, f := range files {
		if f.Draft {
			mf := f
			p.ExistingDraft = &mf
			continue
		}
		p.Sealed = append(p.Sealed, f)

		// A sealed migration's digest is verified on read, not merely recorded on
		// write.
		//
		// Everything downstream treats sealed SQL as immutable: it is replayed to
		// build the baseline image that the next draft diffs against, its
		// descriptor block is the baseline model set, and it feeds the schema hash
		// peers compare during HELLO (DESIGN.md §10.2). Editing one by hand
		// therefore does not produce a conflict — it produces a checkout whose
		// generated code, database shape, and schema hash quietly disagree with
		// every other developer's, and with the one an already-released binary
		// expects. Recording the digest at seal time and never checking it left the
		// single file the whole compatibility story rests on protected by
		// discipline alone.
		if e, ok := lock.entry(f.Number); ok && e.SHA256 != "" {
			if got := sha256Hex([]byte(f.SQL)); got != e.SHA256 {
				return nil, at("migrations/"+f.filename(), 0,
					fmt.Sprintf("this sealed migration no longer matches the digest lock.json recorded for it"+
						"\n  recorded %s\n  actual   %s", e.SHA256, got),
					"A sealed migration is immutable: it is replayed to build the baseline the next\n"+
						"draft diffs against, and it feeds the schema hash peers compare. Restore the\n"+
						"file from version control. To change the schema, add a field and let the\n"+
						"generator write a new migration; to retire one, mark it `+allons:deprecated`.")
			}
		}

		if err := replay(p.baseline, f.SQL, "migrations/"+f.filename()); err != nil {
			return nil, err
		}
		d, ok, err := parseDescriptor(f.SQL, "migrations/"+f.filename())
		if err != nil {
			return nil, err
		}
		if ok {
			p.BaselineModels = d
			if released > 0 && f.Number <= released {
				p.ReleasedModels = d
			}
		}
	}

	p.DraftNumber = 1
	if n := len(p.Sealed); n > 0 {
		p.DraftNumber = p.Sealed[n-1].Number + 1
	}
	p.AppSchemaVersion = lock.appSchemaVersion()
	if p.AppSchemaVersion > 0 {
		// Additive-only migrations plus quarantine mean every version this
		// application has ever released is still readable, so the floor never
		// rises on its own (DESIGN.md §5.3, §10.2).
		p.AppSchemaMinReadable = 1
	}

	p.Changes = diffDescriptors(p.BaselineModels, p.Desired, p.ReleasedModels)
	p.Semantic = canonicalModels(p.BaselineModels) != canonicalModels(p.Desired)

	stmts, removals := diffImages(p.baseline, p.desired)
	for _, r := range removals {
		// Every legal removal is caught by the descriptor diff above with a
		// field-level explanation. Reaching here means the DDL and the
		// descriptor disagree, which is a hand-edited migration.
		if len(p.forbidden()) == 0 {
			p.Changes = append(p.Changes, Change{
				Target: r, Detail: "removed from the database", Severity: Forbidden,
				Reason:  "migrations are additive-only",
				Suggest: "Mark the field `+allons:deprecated` rather than removing it.",
			})
		}
	}

	if len(stmts) > 0 {
		p.DraftStmts = stmts
		p.DraftSQL = renderMigration(p.DraftNumber, "draft", stmts, p.Desired, p.AppSchemaVersion, p.AppSchemaMinReadable)
	}
	if err := p.detectDestructive(); err != nil {
		return nil, err
	}
	return p, nil
}

// detectDestructive compares the draft that was on disk — which the dev
// database was built from — against the one the schema now implies. Anything
// the old draft created that the new one does not recreate identically means
// the dev database no longer matches the code (DESIGN.md §6.4).
func (p *plan) detectDestructive() error {
	if p.ExistingDraft == nil {
		return nil
	}
	old := newImage()
	for _, f := range p.Sealed {
		if err := replay(old, f.SQL, "migrations/"+f.filename()); err != nil {
			return err
		}
	}
	file := "migrations/" + p.ExistingDraft.filename()
	if err := replay(old, p.ExistingDraft.SQL, file); err != nil {
		return err
	}
	oldModels, _, err := parseDescriptor(p.ExistingDraft.SQL, file)
	if err != nil {
		return err
	}

	// The Go-level reasons read better than column names, so they come from the
	// descriptors; the image comparison is what decides that a reset is needed.
	for _, c := range diffDescriptors(oldModels, p.Desired, nil) {
		switch c.Severity {
		case Forbidden, RequiresBump:
			p.Destructive = append(p.Destructive, c.Target+" "+c.Detail)
		}
	}
	_, removals := diffImages(old, p.desired)
	if len(removals) > 0 && len(p.Destructive) == 0 {
		p.Destructive = append(p.Destructive, removals...)
	}
	return nil
}

func canonicalModels(models []local.Model) string {
	return local.Schema{Models: models}.Canonical()
}

// ── diffing ─────────────────────────────────────────────────────────────────

// diffImages renders the additive DDL that turns from into to. Removals are
// returned rather than emitted: the generator never drops a column or a table,
// so a removal is something for the caller to refuse.
func diffImages(from, to *image) (stmts []string, removals []string) {
	for _, name := range to.tableOrder {
		want := to.tables[name]
		have, ok := from.tables[name]
		if !ok {
			stmts = append(stmts, createTable(want))
			continue
		}
		for _, c := range want.Columns {
			existing, ok := have.column(c.Name)
			if !ok {
				stmts = append(stmts, addColumn(name, c))
				continue
			}
			if existing.Type != c.Type {
				removals = append(removals, name+"."+c.Name)
			}
		}
		for _, c := range have.Columns {
			if _, ok := want.column(c.Name); !ok {
				removals = append(removals, name+"."+c.Name)
			}
		}
	}
	for _, name := range from.tableOrder {
		if _, ok := to.tables[name]; !ok {
			removals = append(removals, name)
		}
	}

	// Views, indexes, and triggers hold no data, so replacing one outright is
	// both correct and the only thing SQLite offers.
	for _, name := range to.objectOrder {
		want := to.objects[name]
		have, ok := from.objects[name]
		if ok && have.SQL == want.SQL {
			continue
		}
		if ok {
			stmts = append(stmts, dropObjectSQL(have))
		}
		stmts = append(stmts, want.SQL)
		if want.Kind == "table" {
			// An FTS5 index that was just recreated holds nothing until it is
			// told to read its content table.
			stmts = append(stmts, fmt.Sprintf("INSERT INTO %s(%s) VALUES ('rebuild')", name, name))
		}
	}
	for _, name := range from.objectOrder {
		if _, ok := to.objects[name]; !ok {
			stmts = append(stmts, dropObjectSQL(from.objects[name]))
		}
	}
	return stmts, removals
}

func dropObjectSQL(o object) string {
	kind := strings.ToUpper(o.Kind)
	return "DROP " + kind + " IF EXISTS " + o.Name
}

// diffDescriptors explains each difference between two model descriptors.
// released, when non-nil, is the descriptor at the newest released migration —
// a field present there has been in somebody's hands and its wire meaning is
// frozen.
func diffDescriptors(from, to, released []local.Model) []Change {
	var out []Change
	fromByName := map[string]local.Model{}
	for _, m := range from {
		fromByName[m.Name] = m
	}
	toByName := map[string]local.Model{}
	for _, m := range to {
		toByName[m.Name] = m
	}

	names := make([]string, 0, len(fromByName)+len(toByName))
	for n := range fromByName {
		names = append(names, n)
	}
	for n := range toByName {
		if _, dup := fromByName[n]; !dup {
			names = append(names, n)
		}
	}
	sort.Strings(names)

	wasReleased := func(model, field string) bool {
		for _, m := range released {
			if m.Name != model {
				continue
			}
			_, ok := m.Field(field)
			return ok
		}
		return false
	}

	for _, name := range names {
		old, hadOld := fromByName[name]
		cur, hasCur := toByName[name]
		switch {
		case !hadOld:
			out = append(out, Change{
				Target: cur.Package + "." + cur.Name, Detail: "+model " + cur.Table,
				Severity: Compatible, Reason: "new table, no operation kind changes meaning",
			})
			continue
		case !hasCur:
			out = append(out, Change{
				Target: old.Package + "." + old.Name, Detail: "-model " + old.Table,
				Severity: Forbidden,
				Reason:   "dropping a table would make an older binary fail rather than ignore it",
				Suggest:  "Keep the struct in schema/ and mark its fields `+allons:deprecated`.",
			})
			continue
		}

		target := cur.Package + "." + cur.Name
		if old.Table != cur.Table {
			out = append(out, Change{
				Target: target, Detail: fmt.Sprintf("table %s → %s", old.Table, cur.Table),
				Severity: Forbidden,
				Reason:   "renaming a table is a drop and a create to every peer that has not upgraded",
				Suggest:  "Keep the table name; `+allons:model table=…` is a one-time decision.",
			})
		}
		if old.Topic != cur.Topic {
			out = append(out, Change{
				Target: target, Detail: fmt.Sprintf("topic %s → %s", old.Topic, cur.Topic),
				Severity: RequiresBump,
				Reason:   "fragments subscribed to the old topic stop refreshing",
			})
		}
		out = append(out, diffFields(target, old, cur, wasReleased)...)
	}
	return out
}

func diffFields(target string, old, cur local.Model, wasReleased func(model, field string) bool) []Change {
	var out []Change
	seen := map[string]bool{}
	for _, f := range cur.Fields {
		seen[f.Name] = true
		prev, had := old.Field(f.Name)
		if !had {
			out = append(out, Change{
				Target: target, Field: f.Name,
				Detail:   fmt.Sprintf("+%s %s %s", f.Name, f.GoType, f.Kind),
				Severity: Compatible, Reason: "additive field, new op kind",
			})
			continue
		}
		out = append(out, diffField(target, cur.Name, prev, f, wasReleased)...)
	}
	for _, f := range old.Fields {
		if seen[f.Name] {
			continue
		}
		out = append(out, Change{
			Target: target, Field: f.Name,
			Detail:   fmt.Sprintf("-%s %s %s", f.Name, f.GoType, f.Kind),
			Severity: Forbidden,
			Reason:   "migrations are additive-only, so the column cannot go away",
			Suggest: "Mark the field `+allons:deprecated` instead: the column stays in SQLite, the " +
				"field leaves the generated Go API, and an older binary still reads the database.",
		})
	}
	return out
}

func diffField(target, model string, old, cur local.Field, wasReleased func(model, field string) bool) []Change {
	var out []Change
	if old.Kind != cur.Kind {
		reason := "changing a replicated type rewrites what an operation means"
		if wasReleased(model, cur.Name) {
			reason = "peers on the released schema would misread this field's payloads"
		}
		out = append(out, Change{
			Target: target, Field: cur.Name,
			Detail:   fmt.Sprintf("%s %s → %s", cur.Name, old.Kind, cur.Kind),
			Severity: Forbidden, Reason: reason,
			Suggest: "Add a new field with the type you want and mark the old one `+allons:deprecated`.",
		})
		return out
	}
	if old.Column != cur.Column {
		out = append(out, Change{
			Target: target, Field: cur.Name,
			Detail:   fmt.Sprintf("%s column %s → %s", cur.Name, old.Column, cur.Column),
			Severity: Forbidden,
			Reason:   "a column rename is a drop and an add to every peer that has not upgraded",
			Suggest:  "Add a new field and mark the old one `+allons:deprecated`.",
		})
	}
	if old.GoType != cur.GoType {
		sev, reason := RequiresBump, "the column still fits, but the operation payload changes shape"
		suggest := ""
		if old.SQLType != cur.SQLType {
			sev = Forbidden
			reason = "SQLite cannot change a column's type in place"
			suggest = "Add a new field with the type you want and mark the old one `+allons:deprecated`."
		} else if wasReleased(model, cur.Name) {
			sev = Forbidden
			reason = "peers on the released schema decode this field with the old Go type"
			suggest = "Add a new field with the type you want and mark the old one `+allons:deprecated`."
		}
		out = append(out, Change{
			Target: target, Field: cur.Name,
			Detail:   fmt.Sprintf("%s %s → %s", cur.Name, old.GoType, cur.GoType),
			Severity: sev, Reason: reason, Suggest: suggest,
		})
	}
	if old.Deprecated != cur.Deprecated {
		detail := cur.Name + " deprecated"
		reason := "the column stays; only the generated Go API loses the field"
		if !cur.Deprecated {
			detail = cur.Name + " un-deprecated"
			reason = "the column was never removed, so the field can come back"
		}
		out = append(out, Change{
			Target: target, Field: cur.Name, Detail: detail,
			Severity: Compatible, Reason: reason,
		})
	}
	return out
}

// ── rendering a migration ───────────────────────────────────────────────────

func renderMigration(number int, name string, stmts []string, models []local.Model, version, minReadable uint32) string {
	var b strings.Builder
	fmt.Fprintf(&b, "-- allons migration %04d_%s\n", number, name)
	b.WriteString("--\n")
	if name == "draft" {
		b.WriteString("-- Draft. Rewritten in place on every regeneration, never committed, and never\n")
		b.WriteString("-- applied to a real workspace. It absorbs every change since the last seal, so\n")
		b.WriteString("-- renaming a field five times still produces this one file (DESIGN.md §6.4).\n")
		b.WriteString("--\n")
		b.WriteString("-- Freeze it with: allons schema seal <name>\n")
	} else {
		b.WriteString("-- Sealed. Frozen, hashed in migrations/lock.json, and applied in number order\n")
		b.WriteString("-- before any other statement. Editing it changes a hash that peers compare\n")
		b.WriteString("-- against, so add a new migration instead (DESIGN.md §5.3).\n")
	}
	for _, s := range stmts {
		b.WriteString("\n")
		b.WriteString(s)
		b.WriteString(";\n")
	}
	b.WriteString("\n")
	b.WriteString(renderDescriptor(models, version, minReadable))
	b.WriteString("\n")
	return b.String()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
