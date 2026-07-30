package codegen_test

import (
	"context"
	"sort"
	"testing"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
)

// FuzzReducerApply is DESIGN.md §13.4's per-model reducer fuzzer.
//
// The payload is the one part of an operation that is attacker-chosen and that
// generated code parses. Everything upstream of it is fixed-shape and already
// fuzzed in local/oplog; everything downstream is SQL with bound parameters. So
// this is the surface, and the assertions are the three §13.4 asks for: no
// panic, no unbounded allocation, and a state that is still readable afterwards.
//
// Random bytes into every reducer, not just one: the create and update reducers
// share a decoder, but the delete reducer has its own, and a model with no
// delete flag would have neither.
func FuzzReducerApply(f *testing.F) {
	id := local.NewID()

	// Seeds: valid payloads first, so the fuzzer starts from bytes that reach
	// the SQL rather than from bytes that die in the first tag.
	f.Add(notes.Payload{ID: id}.Encode())
	f.Add(notes.Payload{
		ID:      id,
		Title:   ptr("seed"),
		AddTags: []string{"a", "a", "b"},
		Views:   ptr(int64(-3)),
		Rank:    ptr(1.5),
		Cover:   ptr(local.Blob{Hash: [32]byte{0x01}}),
	}.Encode())
	f.Add(notes.Payload{
		ID:         id,
		RemoveTags: []notes.SetRemoval{{Element: "a", Tags: [][]byte{{0xde, 0xad}}}},
	}.Encode())
	f.Add(notes.DeletePayload{ID: id, Deleted: true}.Encode())
	// And the shapes that historically break hand-written decoders.
	f.Add([]byte{})
	f.Add([]byte{0x00})
	f.Add([]byte{0x0a, 0xff, 0xff, 0xff, 0xff, 0x0f})       // a length that overruns
	f.Add([]byte{0x08, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80}) // a truncated varint
	f.Add([]byte{0x0a, 0x10})                               // a declared id with no bytes behind it

	ws := newReplicas(f, 1)[0]
	ctx := context.Background()

	kinds := make([]string, 0, len(gen.Schema().Reducers))
	for kind := range gen.Schema().Reducers {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds) // the fuzzer is allowed to be random; the test is not

	f.Fuzz(func(t *testing.T, payload []byte) {
		for _, kind := range kinds {
			reducer := gen.Schema().Reducers[kind]
			h := local.OpHeader{
				WorkspaceID: ws.ID(),
				Kind:        kind,
				HLC:         local.PackHLC(1, 1),
			}
			// A failure is expected and fine — the reducer is entitled to
			// refuse. Committing through the real transaction path means a
			// refusal also rolls back, which is the property that keeps a
			// half-applied operation from existing.
			_ = ws.Commit(ctx, func(tx *local.Tx) error {
				_, err := reducer.Apply(tx, h, payload)
				return err
			})
		}

		// Still readable, and still answering. A reducer that had corrupted the
		// row would surface here rather than three tests later.
		if _, err := notes.Of(ws).Query().Count(ctx); err != nil {
			t.Fatalf("the model table is unreadable after applying %x: %v", payload, err)
		}
		if _, err := ws.Fingerprint(ctx, gen.Schema().Fingerprint); err != nil {
			t.Fatalf("the fingerprint is not computable after applying %x: %v", payload, err)
		}
	})
}
