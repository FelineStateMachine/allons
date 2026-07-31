package local

import (
	"fmt"
	"sort"
	"strings"
)

// Kind is the replicated type of one field — the choice that decides how two
// concurrent writes merge (DESIGN.md §7.3).
//
// Getting this right before shipping matters: changing a field's kind after
// release is a versioned migration of everyone's data, and the generator
// refuses it (DESIGN.md §6.4).
type Kind string

const (
	// KindID marks the entity's primary key. Exactly one per model.
	KindID Kind = "id"
	// KindLWW is a last-writer-wins register — the right default for scalars.
	KindLWW Kind = "lww"
	// KindORSet is an observed-remove set: concurrent add and remove leave the
	// element present.
	KindORSet Kind = "orset"
	// KindCounter is a PN-counter accumulated per replica. It has no Set verb,
	// because setting a counter is not a commutative operation.
	KindCounter Kind = "counter"
	// KindTombstone is a soft-delete flag: LWW over a boolean where delete
	// wins an exact tie.
	KindTombstone Kind = "tombstone"
	// KindBlob references an attachment by content hash, merged as LWW.
	KindBlob Kind = "blob"
	// KindCreated is set once from the creating operation's HLC.
	KindCreated Kind = "created"
	// KindUpdated is the maximum HLC of every operation applied to the entity.
	KindUpdated Kind = "updated"
	// KindCustom is merged by a hand-written reducer declared with
	// +allons:op, which must pass the framework's determinism property test.
	KindCustom Kind = "custom"
)

// AllKinds is the complete set, in the order the CLI prints them.
var AllKinds = []Kind{
	KindID, KindLWW, KindORSet, KindCounter, KindTombstone,
	KindBlob, KindCustom, KindCreated, KindUpdated,
}

// ParseKind validates a `local:` struct tag value. The error names every legal
// kind, because a typo here is the single most common schema mistake and a
// bare "invalid kind" leaves the author guessing.
func ParseKind(s string) (Kind, error) {
	for _, k := range AllKinds {
		if Kind(s) == k {
			return k, nil
		}
	}
	names := make([]string, len(AllKinds))
	for i, k := range AllKinds {
		names[i] = string(k)
	}
	return "", fmt.Errorf("unknown CRDT kind %q\n  valid kinds: %s", s, strings.Join(names, " "))
}

// Replicated reports whether the kind produces merge metadata that travels
// over the wire. The bookkeeping kinds — id, created, updated — do not.
func (k Kind) Replicated() bool {
	switch k {
	case KindLWW, KindORSet, KindCounter, KindTombstone, KindBlob, KindCustom:
		return true
	default:
		return false
	}
}

// NeedsLWWMetadata reports whether the kind stores per-field (hlc, replica)
// columns alongside its value, which is every register-shaped kind.
func (k Kind) NeedsLWWMetadata() bool {
	switch k {
	case KindLWW, KindTombstone, KindBlob:
		return true
	default:
		return false
	}
}

// SideTable reports whether the kind materializes into its own table rather
// than into columns on the model's table — ORSet elements and per-replica
// counter pairs both do.
func (k Kind) SideTable() bool { return k == KindORSet || k == KindCounter }

// ── descriptors ─────────────────────────────────────────────────────────────

// Field describes one field of one model. The generator produces these from
// `local:` struct tags; nothing reads struct tags at runtime.
type Field struct {
	Name       string // Go field name, e.g. "Title"
	Column     string // SQL column name, e.g. "title"
	Kind       Kind
	GoType     string // Go type as written, e.g. "string", "[]string", "local.Blob"
	SQLType    string // STRICT-table column type: TEXT, INTEGER, REAL, BLOB
	Elem       string // element Go type for orset fields; empty otherwise
	Deprecated bool   // +allons:deprecated — column retained, hidden from the Go API
}

// Model describes one replicated entity type.
type Model struct {
	Name    string // Go type name, e.g. "Note"
	Package string // generated package name, e.g. "notes"
	Table   string // e.g. "notes"
	Topic   string // change-event topic, e.g. "local:notes-changed"
	Fields  []Field
	Indexes []Index
}

// Index is a +allons:index directive.
type Index struct {
	Name    string
	Table   string
	Columns []string
	Where   string // partial-index predicate; empty for a full index
	Using   string // "fts5" for a full-text index; empty for a b-tree
	Unique  bool
}

// Field returns the named field. The bool is false when the model has no such
// field, which is a generator bug rather than a runtime condition.
func (m Model) Field(name string) (Field, bool) {
	for _, f := range m.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

// IDField returns the field tagged `id`.
func (m Model) IDField() (Field, bool) {
	for _, f := range m.Fields {
		if f.Kind == KindID {
			return f, true
		}
	}
	return Field{}, false
}

// Schema is the generated descriptor of an application's data model. It is the
// single value an application hands to Config, and it is what the schema hash
// in HELLO is computed over (DESIGN.md §5.2).
type Schema struct {
	// AppSchemaVersion is the semantic version of this application's
	// operations. It is what HELLO negotiates. Adding a field bumps it;
	// adding a projection or a local index does not (DESIGN.md §6.3).
	AppSchemaVersion uint32

	// AppSchemaMinReadable is the oldest AppSchemaVersion whose operations
	// this build can still reduce. Older peers' operations are refused;
	// newer ones are quarantined and forwarded (DESIGN.md §10.2).
	AppSchemaMinReadable uint32

	// Hash is BLAKE3 over the canonical descriptor below. Two peers claiming
	// the same AppSchemaVersion with different hashes is a hard reject: it
	// means someone shipped a build with edited generator output, which is
	// the nastiest class of silent divergence there is.
	Hash [32]byte

	// Draft is true when the schema has an unsealed draft migration. A draft
	// build advertises a hash derived from the unsealed schema, so it can only
	// sync with identical draft builds — experimentation converges among
	// itself and cannot poison a real workspace (DESIGN.md §6.4).
	Draft bool

	Models []Model

	// Migrations is the embedded forward DDL, in application order.
	Migrations MigrationSource

	// Reducers is the generated registry, one per operation kind. It is the
	// only way materialized state changes: a repository emits an operation and
	// the reducer writes, so a local write and a remote write are the same
	// event (DESIGN.md rule 2, §7.4).
	Reducers Reducers

	// Projections is the generated read-model registry (DESIGN.md §7.5). It is
	// maintained inside the same transaction as the reduction that triggered
	// it, and it is deliberately absent from Fingerprint below: adding or
	// bumping one changes neither schema version, because nothing about a
	// projection travels over the wire (DESIGN.md §6.3).
	Projections Projections

	// Effects is the generated registry of work an operation triggers but is
	// not part of. Effects are local-only and never replicated, so like
	// projections they cost nothing in protocol compatibility — but unlike
	// projections one of them may reach the outside world, which is why scope
	// is explicit rather than defaulted (DESIGN.md §7.6).
	Effects Effects

	// Fingerprint names the tables and columns the write-model hash covers.
	// Projections are deliberately absent — they are permitted to be
	// order-dependent, and hashing one would make a correct activity feed fail
	// a convergence assertion (DESIGN.md §7.5, §13.3).
	Fingerprint []FingerprintTable
}

// reducerRegistry is the registry the framework actually dispatches on: the
// application's generated reducers, plus the framework's own.
//
// # Why there has to be a union at all
//
// Reducers is generated by the application, from the application's schema
// directory, and until v0.2.0 that was the whole registry because every reducer
// was an application's. The framework now has seven of its own (auth_reduce.go)
// and they cannot come from the generator: `auth.grant` is not a model an author
// declares, the generator would have to emit it into every application
// identically, and an application that regenerated against an older framework
// would ship a build whose membership reducers were a version behind its
// authorization.
//
// # Why the union happens here and lives on appImpl
//
// This method is pure: schema in, registry out, no state touched. What it must
// not do is edit Schema.Reducers, and the reason is that Schema is a value an
// application hands over and a test hands around. A registry that contained the
// framework's reducers after some function had been called on it, and not
// before, would be a value whose meaning depends on its history — and the
// generated schema's registry is exactly what `Reducers.Kinds()` reports and
// what internal/codegen asserts against.
//
// So the union is computed once, at Open, and the result is appImpl.reducers,
// which is already documented as built once and never mutated. Everything that
// dispatches — tx.apply, the quarantine drain, the inspector's implemented-kind
// list — reads that one map.
//
// # What happens on a collision
//
// It fails, loudly, at Open, naming the kind and the type that claimed it.
// Neither of the two quiet alternatives is acceptable. If the framework silently
// won, an application would ship a reducer that never runs and would discover it
// when membership behaved unlike its tests. If the application silently won, a
// peer's `auth.grant` would be reduced by application code, which is a
// privilege-escalation path that looks exactly like a working feature — and
// tx.Emit's refusal to *author* framework vocabulary would still hold, so the
// hole would open only for operations that arrived from elsewhere.
//
// The refusal covers every reserved namespace and not only the seven kinds that
// have reducers today (local/vocabulary.go's ReservedNamespaces). A reducer for
// `epoch.cut` collides with nothing right now and would collide with v0.5.0.
func (s Schema) reducerRegistry() (Reducers, error) {
	fw := frameworkReducers()
	out := make(Reducers, len(s.Reducers)+len(fw))
	for _, r := range fw {
		out[r.Kind()] = r
	}

	for kind, r := range s.Reducers {
		switch {
		case kind == "":
			return nil, fmt.Errorf("local: reducer %T is registered under an empty kind", r)
		case r == nil:
			return nil, fmt.Errorf("local: the reducer registered for %q is nil", kind)
		case r.Kind() != kind:
			// The generated registry is keyed by Kind(), so this is a generator
			// fault or a hand-edited registry. It matters because dispatch uses
			// the key and everything else uses the method: the operation that
			// arrives as `notes.update` would be reduced by something that
			// believes it is reducing something else.
			return nil, fmt.Errorf(
				"local: the reducer registered for kind %q declares kind %q (%T) — "+
					"dispatch uses the key and the reducer uses its own answer, so an "+
					"operation would be reduced by code that thinks it is reducing another kind",
				kind, r.Kind(), r)
		case FrameworkKind(kind):
			return nil, fmt.Errorf(
				"local: this application registers a reducer for %q (%T), which is framework "+
					"vocabulary\n  The %s namespace belongs to the framework and its reducers "+
					"are built in (see `allons protocol-check --vocabulary`).\n  An application "+
					"reducer for a reserved kind would reduce membership operations arriving "+
					"from peers.\n  Rename the model, or the operation kind, so it is outside "+
					"%v.",
				kind, r, KindNamespace(kind), ReservedNamespaces())
		}
		out[kind] = r
	}
	return out, nil
}

// Model returns the named model.
func (s Schema) Model(name string) (Model, bool) {
	for _, m := range s.Models {
		if m.Name == name {
			return m, true
		}
	}
	return Model{}, false
}

// Topics returns every change-event topic this schema publishes, framework
// topics included. The bridge JS subscribes to exactly this list.
func (s Schema) Topics() []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range FrameworkTopics {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, m := range s.Models {
		if m.Topic != "" && !seen[m.Topic] {
			seen[m.Topic] = true
			out = append(out, m.Topic)
		}
	}
	return out
}

// Canonical renders the descriptor in the stable, whitespace-insensitive form
// the schema hash is computed over. Two builds generated from the same
// schema/ directory must produce byte-identical output here regardless of map
// iteration order or field declaration order, so everything is sorted.
func (s Schema) Canonical() string {
	var b strings.Builder
	fmt.Fprintf(&b, "allons.schema.v1\nversion\t%d\nmin_readable\t%d\n", s.AppSchemaVersion, s.AppSchemaMinReadable)

	models := append([]Model(nil), s.Models...)
	sort.Slice(models, func(i, j int) bool { return models[i].Name < models[j].Name })
	for _, m := range models {
		fmt.Fprintf(&b, "model\t%s\t%s\t%s\n", m.Name, m.Table, m.Topic)
		fields := append([]Field(nil), m.Fields...)
		sort.Slice(fields, func(i, j int) bool { return fields[i].Name < fields[j].Name })
		for _, f := range fields {
			// Deprecation is deliberately part of the hash: a field hidden
			// from the Go API on one peer and visible on another is exactly
			// the mismatch this value exists to catch.
			fmt.Fprintf(&b, "field\t%s\t%s\t%s\t%s\t%s\t%s\t%t\n",
				m.Name, f.Name, f.Column, f.Kind, f.GoType, f.Elem, f.Deprecated)
		}
	}
	return b.String()
}

// MigrationSource supplies the forward DDL that store applies before any other
// statement. It is an interface so that the framework's own migrations and the
// application's generated ones compose without either importing the other.
type MigrationSource interface {
	// Migrations returns the ordered forward migrations. Implementations must
	// return them in ascending Number with no gaps.
	Migrations() ([]Migration, error)
}

// Migration is one numbered, immutable-once-released forward DDL step.
// Migrations are additive-only: the generator rejects DROP COLUMN, DROP TABLE,
// and renames, which is what makes running an older binary against a newer
// database a non-event (DESIGN.md §5.3).
type Migration struct {
	Number int
	Name   string // e.g. "add_tags"; "draft" for the unsealed one
	SQL    string
	Draft  bool
	// SHA256 is the hex digest recorded in migrations/lock.json when the
	// migration was sealed. Empty for a draft.
	SHA256 string
}

// Filename is the migration's name on disk.
func (m Migration) Filename() string {
	if m.Draft {
		return fmt.Sprintf("%04d_draft.sql", m.Number)
	}
	return fmt.Sprintf("%04d_%s.sql", m.Number, m.Name)
}

// MigrationList is the trivial MigrationSource, used by tests and by the
// framework's own embedded schema.
type MigrationList []Migration

func (l MigrationList) Migrations() ([]Migration, error) { return l, nil }
