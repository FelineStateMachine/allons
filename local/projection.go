package local

import (
	"database/sql"
	"fmt"
	"sort"
)

// The write model is narrow because it is a wire contract: every peer must
// interpret operation kinds and CRDT semantics identically, forever, and
// widening them later is a schema negotiation across a mesh that contains a
// laptop shut for six weeks. Being conservative there is what keeps
// convergence provable.
//
// The read model carries none of that cost. **Nothing about a projection
// travels over the wire.** Adding one is a purely local migration: no protocol
// bump, no peer coordination, no compatibility matrix. So projections are
// first-class, plural, versioned, and independently rebuildable, and the query
// target is not welded to the domain struct (DESIGN.md §7.5).
//
// Conflating the two is what makes local-first frameworks feel constraining.

// Projection is derived local state, maintained inside the same transaction as
// the reduction that triggered it — so a query never observes materialized
// state and a projection out of step with each other.
type Projection interface {
	// Name identifies the projection in the registry and in rebuild
	// bookkeeping. It is stable across versions.
	Name() string

	// Version is bumped to drop and rebuild. That is what lets a projection
	// bug ship as a version bump rather than as a data migration.
	Version() int

	// Migrate creates the projection's own tables. Local-only and
	// additive-only, like every other migration — but unlike the domain
	// schema, changing one costs nothing in protocol compatibility.
	Migrate(tx *sql.Tx) error
}

// StateProjection recomputes from converged CRDT state. This is the default,
// and it is correct regardless of the order operations arrived in: a
// denormalized join, a full-text index, an aggregate, a count — anything whose
// value is a function of the current state rather than of the path taken to
// reach it.
type StateProjection interface {
	Projection

	// Refresh updates the projection for the entities that just changed.
	// It is called with the rows one transaction touched, not with everything,
	// because the point of a projection is that maintaining it incrementally
	// is cheaper than recomputing it.
	//
	// A nil or empty changed slice means "recompute everything" — that is the
	// rebuild path, and a projection that cannot honour it cannot be rebuilt.
	Refresh(tx *sql.Tx, changed []EntityRef) error
}

// OpProjection sees every operation in the order this replica applied it. It
// is the escape hatch for what converged state cannot express: activity feeds,
// audit trails, per-author attribution, what changed while I was away.
//
// Two caveats belong in the documentation of anything built on one, because
// discovering them later is expensive:
//
// A retroactively-arriving operation from a long-offline peer lands in the
// *middle* of the feed, not at the end. Any UI over an op projection has to
// tolerate insertion-in-the-past.
//
// Rebuild only reaches back to the epoch floor, so an op projection's history
// has the same horizon as compaction. Below the floor the operations are gone.
// The truncation is surfaced rather than smoothed over — a feed says history
// before some date has been archived, and stops.
type OpProjection interface {
	Projection

	// Apply folds one operation into the projection. Unlike a reducer this may
	// be order-dependent, which is the entire reason the type exists — and
	// exactly why projections are excluded from the fingerprint (DESIGN.md
	// §7.5, §13.3).
	Apply(tx *sql.Tx, h OpHeader, payload []byte) error
}

// Projections is the generated registry.
type Projections []Projection

// NewProjections validates a registry, rejecting a duplicate name and a
// projection that is neither state- nor op-derived.
func NewProjections(ps ...Projection) (Projections, error) {
	seen := map[string]Projection{}
	for _, p := range ps {
		name := p.Name()
		if name == "" {
			return nil, fmt.Errorf("local: projection %T has an empty name", p)
		}
		if prev, dup := seen[name]; dup {
			return nil, fmt.Errorf(
				"local: two projections are named %q (%T and %T) — the name keys its "+
					"rebuild bookkeeping, so it has to be unique", name, prev, p)
		}
		if !isState(p) && !isOp(p) {
			return nil, fmt.Errorf(
				"local: projection %q (%T) implements neither StateProjection nor "+
					"OpProjection, so nothing would ever maintain it", name, p)
		}
		seen[name] = p
	}
	out := append(Projections(nil), ps...)
	// Sorted so that the order projections run in is a property of the schema
	// rather than of registration order. Two of them writing the same table is
	// already a bug; making the outcome depend on link order would make it an
	// intermittent one.
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

// MustProjections is NewProjections for generated code.
//
// Used by generated code.
func MustProjections(ps ...Projection) Projections {
	out, err := NewProjections(ps...)
	if err != nil {
		panic(err)
	}
	return out
}

func isState(p Projection) bool { _, ok := p.(StateProjection); return ok }
func isOp(p Projection) bool    { _, ok := p.(OpProjection); return ok }

// projectionMeta is the bookkeeping a rebuild reads: which version of each
// projection the tables were built by, and how far an op projection has been
// fed. It lives in schema_meta rather than in its own table because it is a
// handful of rows that no query joins against.
const (
	projectionVersionKey  = "projection_version:"
	projectionPositionKey = "projection_position:"
)
