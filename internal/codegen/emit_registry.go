package codegen

import (
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// gen/registry.go is the one generated file that carries a value peers compare
// on. The schema hash is written as a literal rather than computed at startup
// precisely so that a change to it appears in a pull request: a build that
// silently reinterprets operations is the nastiest divergence available, and
// review is the only place to catch it (DESIGN.md §5.3).

// registryData is the registry template's context.
type registryData struct {
	Models               []local.Model
	AppSchemaVersion     uint32
	AppSchemaMinReadable uint32
	Draft                bool
	Hash                 string   // Go byte-array literal
	Migrations           []string // Go composite literals, in application order
	ModelLiterals        []string

	// Packages are the generated model packages this registry imports in order
	// to register their reducers. The direction is one-way: gen imports
	// gen/<model> and never the reverse, which is the same rule DESIGN.md §5.1
	// states for projections and effects.
	Packages []modelPackage

	// Projections is what scanning projections/ found, or nil when the project
	// has none — which is the normal state until the first one is written
	// (DESIGN.md §5.1).
	Projections *projectionSet
}

// modelPackage is one generated model package as the registry imports it.
type modelPackage struct {
	Name string // the package name, which is also the table name
	Path string // the full import path
}

// fingerprintData is gen/fingerprint.go's context: the tables the write-model
// hash covers, already rendered as Go literals.
type fingerprintData struct {
	Tables []fingerprintTable
}

// fingerprintTable is one table in the write model, with the columns hashed in
// a fixed order and the key that makes row order deterministic.
type fingerprintTable struct {
	Model   string
	What    string // "the model's own state", "the observed-remove set X", …
	Table   string
	Columns []string
	Key     []string
}

func buildRegistry(p *plan, hash [32]byte, importBase string, projections *projectionSet) registryData {
	d := registryData{
		Models:               p.Desired,
		AppSchemaVersion:     p.AppSchemaVersion,
		AppSchemaMinReadable: p.AppSchemaMinReadable,
		Draft:                p.DraftSQL != "",
		Hash:                 hashLiteral(hash),
		Projections:          projections,
	}
	for _, m := range p.Desired {
		d.ModelLiterals = append(d.ModelLiterals, modelLiteral(m))
		d.Packages = append(d.Packages, modelPackage{
			Name: m.Package,
			Path: importBase + "/" + m.Package,
		})
	}
	for _, f := range p.Sealed {
		e, _ := p.Lock.entry(f.Number)
		d.Migrations = append(d.Migrations, fmt.Sprintf(
			"{Number: %d, Name: %q, SHA256: %q}", f.Number, f.Name, e.SHA256))
	}
	if p.DraftSQL != "" {
		d.Migrations = append(d.Migrations, fmt.Sprintf(
			"{Number: %d, Name: \"draft\", Draft: true}", p.DraftNumber))
	}
	return d
}

// buildFingerprint lists the tables the convergence hash covers.
//
// The write model and only the write model: materialized CRDT state and the
// merge metadata beside it. Projections are deliberately absent — DESIGN.md §7.5
// permits them to be order-dependent, so hashing one would make a perfectly
// correct activity feed fail the convergence assertion of §13.3 for doing its
// job. Views are absent for a duller reason: a view is a function of the tables
// already here, so hashing it would only slow the check down.
//
// workspace_id is absent from every column list because the hash is computed per
// workspace and the query already binds it.
func buildFingerprint(models []local.Model) fingerprintData {
	var d fingerprintData
	for _, m := range models {
		t := fingerprintTable{
			Model:   m.Name,
			What:    "the model's own state and its per-field merge metadata",
			Table:   m.Table,
			Columns: []string{"id"},
			Key:     []string{"id"},
		}
		var sides []fingerprintTable
		for _, f := range m.Fields {
			switch f.Kind {
			case local.KindID:
				continue
			case local.KindORSet:
				sides = append(sides, fingerprintTable{
					Model: m.Name,
					What:  "the observed-remove set " + m.Name + "." + f.Name,
					Table: setTable(m, f),
					// removed and hlc are hashed too: a tag that one replica
					// has marked removed and another has not is a divergence,
					// and one whose clocks disagree is a merge that did not
					// take the minimum it was supposed to.
					Columns: []string{"id", "element", "tag", "removed", "hlc"},
					Key:     []string{"id", "element", "tag"},
				})
				continue
			case local.KindCounter:
				sides = append(sides, fingerprintTable{
					Model:   m.Name,
					What:    "the per-replica accumulation of " + m.Name + "." + f.Name,
					Table:   setTable(m, f),
					Columns: []string{"id", "replica_id", "pos", "neg"},
					Key:     []string{"id", "replica_id"},
				})
				continue
			}
			// Deprecated columns are hashed like any other. The column is still
			// there, peers still merge into it, and a hash that skipped it would
			// stop noticing a divergence the moment a field left the Go API.
			t.Columns = append(t.Columns, f.Column)
			if f.Kind.NeedsLWWMetadata() {
				t.Columns = append(t.Columns, metaPrefix(f)+"_hlc", metaPrefix(f)+"_rep")
			}
		}
		d.Tables = append(d.Tables, t)
		d.Tables = append(d.Tables, sides...)
	}
	return d
}

func hashLiteral(h [32]byte) string {
	parts := make([]string, len(h))
	for i, b := range h {
		parts[i] = fmt.Sprintf("0x%02x", b)
	}
	return "[32]byte{" + strings.Join(parts, ", ") + "}"
}

func modelLiteral(m local.Model) string {
	var b strings.Builder
	fmt.Fprintf(&b, "{\nName: %q,\nPackage: %q,\nTable: %q,\nTopic: %q,\n", m.Name, m.Package, m.Table, m.Topic)
	b.WriteString("Fields: []local.Field{\n")
	for _, f := range m.Fields {
		fmt.Fprintf(&b, "{Name: %q, Column: %q, Kind: local.Kind(%q), GoType: %q, SQLType: %q",
			f.Name, f.Column, string(f.Kind), f.GoType, f.SQLType)
		if f.Elem != "" {
			fmt.Fprintf(&b, ", Elem: %q", f.Elem)
		}
		if f.Deprecated {
			b.WriteString(", Deprecated: true")
		}
		b.WriteString("},\n")
	}
	b.WriteString("},\n")
	if len(m.Indexes) > 0 {
		b.WriteString("Indexes: []local.Index{\n")
		for _, idx := range m.Indexes {
			fmt.Fprintf(&b, "{Name: %q, Table: %q, Columns: []string{", idx.Name, idx.Table)
			for i, c := range idx.Columns {
				if i > 0 {
					b.WriteString(", ")
				}
				fmt.Fprintf(&b, "%q", c)
			}
			b.WriteString("}")
			if idx.Where != "" {
				fmt.Fprintf(&b, ", Where: %q", idx.Where)
			}
			if idx.Using != "" {
				fmt.Fprintf(&b, ", Using: %q", idx.Using)
			}
			if idx.Unique {
				b.WriteString(", Unique: true")
			}
			b.WriteString("},\n")
		}
		b.WriteString("},\n")
	}
	b.WriteString("}")
	return b.String()
}

const registryTemplate = generatedHeader + `

// Package gen is this application's generated schema descriptor: its models,
// their replicated types, the forward migrations, and the hash every peer
// compares before it will exchange a single operation.
//
// Applications hand Schema() to local.Config and otherwise ignore this package.
package gen

import (
{{if .Migrations}}	"embed"
	"fmt"

{{end}}	"github.com/FelineStateMachine/allons/local"
{{if .Packages}}
{{range .Packages}}	{{quote .Path}}
{{end}}{{end}}{{if .Projections}}	{{quote .Projections.ImportPath}}
{{end}})
{{if .Migrations}}
// The migrations are embedded from a copy under gen/ rather than referenced in
// place, so that this package is self-contained and ` + "`" + `rm -rf gen && allons
// generate` + "`" + ` remains safe. migrations/ at the project root stays the reviewed
// source of truth (DESIGN.md §5.1).
//
//go:embed migrations/*.sql
var migrationFS embed.FS
{{end}}
const (
	// appSchemaVersion is the semantic version of this application's
	// operations, and what HELLO negotiates. Adding a field bumps it; adding a
	// projection or a local index does not (DESIGN.md §6.3).
	appSchemaVersion = {{.AppSchemaVersion}}

	// appSchemaMinReadable is the oldest version whose operations this build can
	// still reduce. Migrations are additive-only and unknown operations
	// quarantine, so every version this application has released stays readable
	// (DESIGN.md §5.3, §10.2).
	appSchemaMinReadable = {{.AppSchemaMinReadable}}

	// draft reports that the schema carries an unsealed draft migration. A draft
	// build advertises a hash derived from the unsealed schema, so it hard-rejects
	// against any sealed peer and can only sync with an identical draft build —
	// experimentation converges among itself and cannot reach a real workspace
	// (DESIGN.md §6.4).
	draft = {{.Draft}}
)

// schemaHash is BLAKE3 over the canonical model descriptor. Two peers claiming
// the same appSchemaVersion with different hashes is a hard reject: it means
// somebody shipped a build with edited generator output.
//
// It is a literal, not something computed at startup, so that a change to it
// shows up in review rather than in a field report (DESIGN.md §5.3).
var schemaHash = {{.Hash}}

// Schema returns the descriptor this application was generated from.
func Schema() local.Schema {
	return local.Schema{
		AppSchemaVersion:     appSchemaVersion,
		AppSchemaMinReadable: appSchemaMinReadable,
		Hash:                 schemaHash,
		Draft:                draft,
		Models:               models(),
		Migrations:           migrations{},
		Reducers:             reducers(),
{{if .Projections}}		Projections:          projectionRegistry(),
{{end}}		Fingerprint:          fingerprintTables(),
	}
}
{{if .Projections}}
// projectionRegistry is the read model (DESIGN.md §7.5).
//
// It is not called projections, because the package it registers usually is —
// a function shadowing the package it calls into is a compile error the author
// did not write.
//
// Each one is maintained inside the same transaction as the reduction that
// triggered it, so a query never observes materialized state and a projection
// out of step with each other. None of it travels over the wire, which is why
// adding or bumping one changes neither schema version and why none of it
// enters the fingerprint (DESIGN.md §6.3, §7.5).
//
// The types are discovered by method set rather than by a registration call, so
// a projection that exists is a projection that runs.
func projectionRegistry() local.Projections {
	return local.MustProjections(
{{range .Projections.Decls}}		{{.Expr}}, // {{.Flavour}}-derived
{{end}}	)
}
{{end}}

// reducers is the operation registry, one entry per kind.
//
// It is the only way materialized state changes. A repository emits an
// operation and the reducer writes it, so a local write and a remote write are
// the same event and a commit that returns has state a peer applying the same
// operations arrives at (DESIGN.md rule 2, §7.4).
//
// A kind missing from this map is not an error at startup — it is a quarantine
// at apply time, which is what lets an out-of-date peer relay operations it
// cannot interpret (DESIGN.md §10.2). MustReducers refuses two reducers for one
// kind, because a kind has exactly one owner.
func reducers() local.Reducers {
	var rs []local.Reducer
{{range .Packages}}	rs = append(rs, {{.Name}}.Reducers(appSchemaVersion, appSchemaMinReadable)...)
{{end}}	return local.MustReducers(rs...)
}

// models returns the descriptor of every replicated entity, in name order.
func models() []local.Model {
	return []local.Model{
{{range .ModelLiterals}}		{{.}},
{{end}}	}
}

{{if .Migrations}}// sealed is the migration history, with the digests recorded in
// migrations/lock.json when each one was frozen.
var sealed = []local.Migration{
{{range .Migrations}}	{{.}},
{{end}}}
{{end}}
// migrations reads the embedded forward DDL. store applies it in number order
// under an exclusive transaction before any other statement (DESIGN.md §6.3).
type migrations struct{}

// Migrations returns the ordered forward migrations.
func (migrations) Migrations() ([]local.Migration, error) {
{{if not .Migrations}}	// A schema with no models produces no DDL, so there is nothing to embed
	// and nothing to apply. This is the "allons new --minimal" project before
	// its first model — it has to compile, or the scaffold is not a starting
	// point.
	return nil, nil
{{else}}	out := make([]local.Migration, 0, len(sealed))
	for _, m := range sealed {
		b, err := migrationFS.ReadFile("migrations/" + m.Filename())
		if err != nil {
			return nil, fmt.Errorf("gen: read migration %s: %w", m.Filename(), err)
		}
		m.SQL = string(b)
		out = append(out, m)
	}
	return out, nil
{{end}}}
`

const fingerprintTemplate = generatedHeader + `

package gen

import "github.com/FelineStateMachine/allons/local"

// The canonical state hash's inputs: which tables it reads, which columns of
// each, and the order that makes the answer independent of physical layout.
//
// This is what EventuallyEqual compares (DESIGN.md §13.3). Two replicas that
// have applied the same set of operations — in any order, with any duplicates —
// must produce the same value, and a permutation test asserting it is the single
// most valuable test in the framework.
//
// # The boundary that must not blur
//
// It covers the **write model only**: materialized CRDT state and the merge
// metadata beside it. Projections are deliberately absent. DESIGN.md §7.5
// permits a projection to be order-dependent — an activity feed is supposed to
// reflect the order operations arrived in — so hashing one would make a
// perfectly correct feed fail the convergence assertion for doing its job.
// Views are absent too, for the duller reason that a view is a function of the
// tables already listed here.
//
// The tables are generated rather than discovered at runtime. A hash that
// enumerated sqlite_master would silently start covering the next table anyone
// added, including a projection's.

// fingerprintTables names the tables the write-model hash covers.
func fingerprintTables() []local.FingerprintTable {
	return []local.FingerprintTable{
{{range .Tables}}		// {{.Model}}: {{.What}}.
		{
			Table:   {{quote .Table}},
			Columns: []string{ {{range $i, $c := .Columns}}{{if $i}}, {{end}}{{quote $c}}{{end}} },
			Key:     []string{ {{range $i, $c := .Key}}{{if $i}}, {{end}}{{quote $c}}{{end}} },
		},
{{end}}	}
}
`
