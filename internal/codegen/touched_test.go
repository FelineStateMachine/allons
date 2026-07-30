package codegen_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/events"
)

// What a generated reducer reports having written.
//
// A state-derived projection can only be maintained incrementally if something
// says which rows moved. On the local path a generated repository says so through
// tx.Notify; on the remote path there is no repository call, so until reducers
// reported, StateProjection.Refresh was handed an empty set on every remote apply
// and its contract reads that as *recompute everything* — once per transaction,
// over a growing table. That is what made catch-up quadratic (docs/gate-a.md
// §4.4, §7.1).
//
// The claim under test is therefore not "the emitted code compiles". It is that
// the report names the right model, the right id, and the right field names — and
// that those field names are the ones the repository reports for the same
// operation, because a local write and a remote write that hand a projection
// different changed sets mean DESIGN.md rule 2's single reducer has stopped being
// true of the read model.
//
// Nothing here asserts on emitted text. local.Touched's contents are unexported
// on purpose, so the only way to read a reducer's report is the way a projection
// reads it: from inside Refresh, in the transaction that reduced the operation.

// touchedSpy is a state-derived projection that records what it was refreshed
// for and maintains nothing. It has no tables, so a rebuild of it is free and
// nothing else in the fixture can observe it.
type touchedSpy struct {
	mu    sync.Mutex
	calls [][]local.EntityRef
}

func (s *touchedSpy) Name() string            { return "touched_spy" }
func (s *touchedSpy) Version() int            { return 1 }
func (s *touchedSpy) Migrate(_ *sql.Tx) error { return nil }

// Refresh keeps one entry per call rather than a flattened union, because
// per-transaction granularity is exactly what the local and remote paths differ
// in and a flattened log would hide it.
func (s *touchedSpy) Refresh(_ *sql.Tx, changed []local.EntityRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// nil is the caller's signal for "recompute everything", so it must survive
	// the copy as nil rather than as an empty slice.
	var cp []local.EntityRef
	if changed != nil {
		cp = make([]local.EntityRef, len(changed))
		for i, e := range changed {
			cp[i] = local.EntityRef{Model: e.Model, ID: e.ID, Fields: append([]string(nil), e.Fields...)}
		}
	}
	s.calls = append(s.calls, cp)
	return nil
}

// take returns the calls since the last take and forgets them, so each
// assertion starts from a known position and the bootstrap's own reductions do
// not leak into the first one.
func (s *touchedSpy) take() [][]local.EntityRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.calls
	s.calls = nil
	return out
}

// withSpy returns the fixture's registry plus the spy. Projections are absent
// from the schema hash and from the fingerprint (DESIGN.md §6.3, §7.5), so
// adding one changes nothing a peer can observe — which is what makes this a
// legitimate way to watch the real path rather than a mock of it.
func withSpy(ps local.Projections, spy *touchedSpy) local.Projections {
	return local.MustProjections(append(append(local.Projections(nil), ps...), spy)...)
}

func spyWorkspace(t *testing.T) (*local.Workspace, *local.App, *touchedSpy, context.Context) {
	t.Helper()
	ctx := context.Background()

	spy := &touchedSpy{}
	schema := gen.Schema()
	schema.Projections = withSpy(schema.Projections, spy)

	app, err := local.Open(ctx, local.Config{
		AppID:   "dev.allons.codegen.fixture",
		DataDir: t.TempDir(),
		Schema:  schema,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("open the fixture application: %v", err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })

	ws, ok := app.Active()
	if !ok {
		t.Fatal("the default bootstrap should have created and activated a workspace")
	}
	return ws, app, spy, ctx
}

// oneRefreshFor asserts that the transaction refreshed the spy exactly once, for
// exactly one entity, and returns that entity's report.
func oneRefreshFor(t *testing.T, spy *touchedSpy, id local.ID) local.EntityRef {
	t.Helper()
	calls := spy.take()
	if len(calls) != 1 {
		t.Fatalf("the projection was refreshed %d times, want once per transaction: %v", len(calls), calls)
	}
	changed := calls[0]
	if changed == nil {
		t.Fatal("the projection was handed a nil set — some reducer reported it could not " +
			"enumerate what it wrote, which costs a full recompute")
	}
	if len(changed) != 1 {
		t.Fatalf("the refresh named %d entities, want 1: %v", len(changed), changed)
	}
	got := changed[0]
	if got.Model != "notes" {
		t.Errorf("the report names the model %q, want %q — a projection keys on the parent model",
			got.Model, "notes")
	}
	if got.ID != id {
		t.Errorf("the report names the entity %s, want %s", got.ID, id)
	}
	return got
}

func fieldsOf(refs []local.EntityRef) string {
	var all []string
	for _, r := range refs {
		all = append(all, r.Fields...)
	}
	sort.Strings(all)
	return strings.Join(all, ",")
}

// The exact field names, per operation kind, on the path a local write takes.
//
// The names are the Go field names — Title, Tags, Views, Deleted — because that
// is what the repository's own change feed reports and the two have to agree. A
// reducer reporting column names would pass a test that only counted them.
func TestAGeneratedReducerReportsTheFieldsItsPayloadCarried(t *testing.T) {
	t.Parallel()
	ws, _, spy, ctx := spyWorkspace(t)

	seed, err := notes.Of(ws).Create(ctx, notes.SetTitle("seed"), notes.AddTags("keep"))
	if err != nil {
		t.Fatalf("create the entity the update cases edit: %v", err)
	}
	spy.take()

	for _, tc := range []struct {
		name string
		call func() (local.ID, error)
		want string
	}{
		{
			// A register, a set and a counter in one create: three distinct
			// merges, one entity, one report.
			name: "create with a register, a set and a counter",
			call: func() (local.ID, error) {
				n, err := notes.Of(ws).Create(ctx,
					notes.SetTitle("t"), notes.AddTags("a", "b"), notes.IncViews(2))
				return n.ID(), err
			},
			want: "Tags,Title,Views",
		},
		{
			// The degenerate create. It carries no field at all, and the row it
			// materialized is still a row a projection has to account for — so
			// the report is an entity with no fields, which is a different
			// statement from "I do not know what I wrote".
			name: "create carrying no field",
			call: func() (local.ID, error) {
				n, err := notes.Of(ws).Create(ctx)
				return n.ID(), err
			},
			want: "",
		},
		{
			name: "update one register",
			call: func() (local.ID, error) {
				_, err := notes.Of(ws).Update(ctx, seed.ID(), notes.SetBody("b"))
				return seed.ID(), err
			},
			want: "Body",
		},
		{
			// A remove is a write to the set even though it adds nothing, and it
			// writes the side table rather than the model's own — the report is
			// still the parent entity and the parent's field name.
			name: "update removing a set element",
			call: func() (local.ID, error) {
				_, err := notes.Of(ws).Update(ctx, seed.ID(), notes.RemoveTags("keep"))
				return seed.ID(), err
			},
			want: "Tags",
		},
		{
			// A counter writes only its side table too.
			name: "update incrementing a counter",
			call: func() (local.ID, error) {
				_, err := notes.Of(ws).Update(ctx, seed.ID(), notes.IncViews(-1))
				return seed.ID(), err
			},
			want: "Views",
		},
		{
			// The delete flag travels as its own operation, so this exercises
			// the third reducer rather than a branch of the second.
			name: "delete",
			call: func() (local.ID, error) {
				_, err := notes.Of(ws).Update(ctx, seed.ID(), notes.Delete())
				return seed.ID(), err
			},
			want: "Deleted",
		},
		{
			name: "restore",
			call: func() (local.ID, error) {
				_, err := notes.Of(ws).Update(ctx, seed.ID(), notes.Restore())
				return seed.ID(), err
			},
			want: "Deleted",
		},
		{
			// Two operations in one transaction, one entity. The projection is
			// refreshed once, for the union — which is most of what makes the
			// incremental path worth having.
			name: "an edit and a delete in one call",
			call: func() (local.ID, error) {
				_, err := notes.Of(ws).Update(ctx, seed.ID(), notes.SetTitle("gone"), notes.Delete())
				return seed.ID(), err
			},
			want: "Deleted,Title",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := tc.call()
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			got := oneRefreshFor(t, spy, id)
			if fieldsOf([]local.EntityRef{got}) != tc.want {
				t.Errorf("the reducer reported fields %v, want [%s]", got.Fields, tc.want)
			}
		})
	}
}

// The invariant the whole change is for: the reducer's report and the
// repository's own change feed name the same fields for the same call.
//
// The repository fills its report from u.touch as the options run; the reducer
// derives its own from which payload members arrived. Nothing but this test keeps
// the two spellings together, and if they drift a projection maintained
// incrementally will disagree with the UI about what changed.
func TestTheReducerReportsTheSameFieldsTheRepositoryDoes(t *testing.T) {
	t.Parallel()
	ws, app, spy, ctx := spyWorkspace(t)

	feed, cancel := app.Events().Subscribe(notes.TopicChanged)
	defer cancel()

	seed, err := notes.Of(ws).Create(ctx, notes.SetTitle("seed"), notes.AddTags("keep"))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		opts []notes.Option
	}{
		{"a register", []notes.Option{notes.SetTitle("x")}},
		{"every replicated type at once", []notes.Option{
			notes.SetTitle("x"), notes.SetBody("y"), notes.SetPinned(true),
			notes.SetRank(0.5), notes.SetCover(local.Blob{Hash: [32]byte{0x1}}),
			notes.AddTags("n"), notes.IncViews(4),
		}},
		{"a set removal alone", []notes.Option{notes.RemoveTags("keep")}},
		{"a delete", []notes.Option{notes.Delete()}},
		{"an edit and a delete together", []notes.Option{notes.SetBody("z"), notes.Restore()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The bus coalesces per topic until something flushes it, so the
			// previous case's event has to be delivered and discarded before
			// this one is published or the two would merge into a union that
			// names fields this call never wrote.
			app.Events().Flush()
			drain(feed)
			spy.take()

			if _, err := notes.Of(ws).Update(ctx, seed.ID(), tc.opts...); err != nil {
				t.Fatalf("update: %v", err)
			}

			var reducer []local.EntityRef
			for _, call := range spy.take() {
				if call == nil {
					t.Fatal("a reducer reported that it could not enumerate what it wrote")
				}
				reducer = append(reducer, call...)
			}
			if len(reducer) == 0 {
				t.Fatal("no reducer reported anything, so there is nothing to compare")
			}

			// The repository's half arrives on the bus, coalesced per topic and
			// already sorted and de-duplicated — the same normalization
			// changedEntities applies, so the two are directly comparable.
			app.Events().Flush()
			ev, ok := next(feed)
			if !ok {
				t.Fatal("the repository published no change event")
			}
			if len(ev.Detail.Entities) != 1 || ev.Detail.Entities[0] != seed.ID().String() {
				t.Errorf("the change event names %v, want just %s", ev.Detail.Entities, seed.ID())
			}

			if got, want := fieldsOf(reducer), strings.Join(ev.Detail.Fields, ","); got != want {
				t.Errorf("the reducer reported [%s] and the repository reported [%s] for the same call —"+
					" the two write paths have drifted", got, want)
			}
		})
	}
}

// And the same operation applied from a peer reports the same fields it reported
// on the replica that authored it. This is the path that had no report at all.
func TestTheRemotePathReportsWhatTheLocalPathReported(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ws, spies := spyReplicas(t, 2)
	a, b := ws[0], ws[1]

	// Opening a replica builds the spy for the first time, and a build is a
	// refresh. Nothing has been authored yet, so drop it.
	for _, s := range spies {
		s.take()
	}

	note, err := notes.Of(a).Create(ctx,
		notes.SetTitle("t"), notes.AddTags("x"), notes.IncViews(3), notes.SetRank(0.25))
	if err != nil {
		t.Fatal(err)
	}
	// A second transaction carrying two operations, so the union is built from
	// more than one reducer.
	if _, err := notes.Of(a).Update(ctx, note.ID(), notes.SetBody("body"), notes.Delete()); err != nil {
		t.Fatal(err)
	}

	authored := spies[0].take()
	if len(authored) != 2 {
		t.Fatalf("the author's projection was refreshed %d times, want once per transaction", len(authored))
	}

	for _, env := range operations(t, a) {
		deliver(t, b, env)
	}
	received := spies[1].take()
	if len(received) == 0 {
		t.Fatal("the receiver's projection was never refreshed, so the remote path reported nothing")
	}

	// Per entity rather than per call. The author wrote two operations in one
	// transaction and the receiver applies each in its own, so the granularity
	// legitimately differs; the changed set for the entity must not.
	if got, want := unionByEntity(received), unionByEntity(authored); got != want {
		t.Errorf("the remote path reported\n  %s\nand the local path reported\n  %s", got, want)
	}
	if !strings.Contains(unionByEntity(received), note.ID().String()) {
		t.Errorf("the receiver's report does not name the entity that was created: %s", unionByEntity(received))
	}
}

// unionByEntity folds every call into one line per entity, sorted, so a
// disagreement is a diff rather than a boolean.
func unionByEntity(calls [][]local.EntityRef) string {
	byEntity := map[string]map[string]bool{}
	for _, call := range calls {
		for _, r := range call {
			key := r.Model + "/" + r.ID.String()
			if byEntity[key] == nil {
				byEntity[key] = map[string]bool{}
			}
			for _, f := range r.Fields {
				byEntity[key][f] = true
			}
		}
	}
	keys := make([]string, 0, len(byEntity))
	for k := range byEntity {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var out []string
	for _, k := range keys {
		fields := make([]string, 0, len(byEntity[k]))
		for f := range byEntity[k] {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		out = append(out, fmt.Sprintf("%s [%s]", k, strings.Join(fields, ",")))
	}
	return strings.Join(out, "; ")
}

// spyReplicas builds n replicas of one workspace, each with a recording
// projection of its own, so what a reducer reported can be read back per replica.
func spyReplicas(t *testing.T, n int) ([]*local.Workspace, []*touchedSpy) {
	t.Helper()
	spies := make([]*touchedSpy, n)
	ws := newReplicasWith(t, n, func(i int, dir string) local.Config {
		spies[i] = &touchedSpy{}
		cfg := fixtureConfig(dir)
		cfg.Schema.Projections = withSpy(cfg.Schema.Projections, spies[i])
		return cfg
	})
	return ws, spies
}

func drain(ch <-chan events.Event) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func next(ch <-chan events.Event) (events.Event, bool) {
	select {
	case ev, ok := <-ch:
		return ev, ok
	default:
		return events.Event{}, false
	}
}
