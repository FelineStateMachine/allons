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
}

func buildRegistry(p *plan, hash [32]byte) registryData {
	d := registryData{
		Models:               p.Desired,
		AppSchemaVersion:     p.AppSchemaVersion,
		AppSchemaMinReadable: p.AppSchemaMinReadable,
		Draft:                p.DraftSQL != "",
		Hash:                 hashLiteral(hash),
	}
	for _, m := range p.Desired {
		d.ModelLiterals = append(d.ModelLiterals, modelLiteral(m))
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
)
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
	}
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
