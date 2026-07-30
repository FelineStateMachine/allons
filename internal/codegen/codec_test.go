package codegen_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
)

// The payload codec, exercised against the committed fixture — whose model
// carries one field of every replicated type the generator supports, so that
// "round-trips" means all of them and not just the two the example happens to
// use.
//
// A payload is a signature input (DESIGN.md §7.1), so these are not tests of a
// convenience: two peers that disagree about these bytes disagree about op_id,
// and therefore about which operations they have.

func ptr[T any](v T) *T { return &v }

// assertPayloadEqual compares field by field rather than with reflect.DeepEqual,
// so a failure names the field that did not survive instead of printing two
// structs and leaving the reader to diff them.
func assertPayloadEqual(t *testing.T, got, want notes.Payload) {
	t.Helper()
	if got.ID != want.ID {
		t.Errorf("ID = %s, want %s", got.ID, want.ID)
	}
	equalPtr(t, "Title", got.Title, want.Title)
	equalPtr(t, "Body", got.Body, want.Body)
	equalPtr(t, "Pinned", got.Pinned, want.Pinned)
	equalPtr(t, "Rank", got.Rank, want.Rank)
	equalPtr(t, "Views", got.Views, want.Views)
	equalPtr(t, "Legacy", got.Legacy, want.Legacy)
	switch {
	case (got.Cover == nil) != (want.Cover == nil):
		t.Errorf("Cover presence = %v, want %v", got.Cover != nil, want.Cover != nil)
	case got.Cover != nil && got.Cover.Hash != want.Cover.Hash:
		t.Errorf("Cover = %s, want %s", got.Cover, want.Cover)
	}
	if strings.Join(got.AddTags, ",") != strings.Join(want.AddTags, ",") {
		t.Errorf("AddTags = %v, want %v", got.AddTags, want.AddTags)
	}
	if len(got.RemoveTags) != len(want.RemoveTags) {
		t.Fatalf("RemoveTags has %d entries, want %d", len(got.RemoveTags), len(want.RemoveTags))
	}
	for i := range got.RemoveTags {
		g, w := got.RemoveTags[i], want.RemoveTags[i]
		if g.Element != w.Element {
			t.Errorf("RemoveTags[%d].Element = %q, want %q", i, g.Element, w.Element)
		}
		if len(g.Tags) != len(w.Tags) {
			t.Fatalf("RemoveTags[%d] carries %d tags, want %d", i, len(g.Tags), len(w.Tags))
		}
		for j := range g.Tags {
			if !bytes.Equal(g.Tags[j], w.Tags[j]) {
				t.Errorf("RemoveTags[%d].Tags[%d] = %x, want %x", i, j, g.Tags[j], w.Tags[j])
			}
		}
	}
}

func equalPtr[T comparable](t *testing.T, name string, got, want *T) {
	t.Helper()
	switch {
	case (got == nil) != (want == nil):
		t.Errorf("%s presence = %v, want %v", name, got != nil, want != nil)
	case got != nil && *got != *want:
		t.Errorf("%s = %v, want %v", name, *got, *want)
	}
}

// Every field, set to a value, must survive the round trip unchanged.
func TestPayloadRoundTrip(t *testing.T) {
	t.Parallel()

	id := local.NewID()
	want := notes.Payload{
		ID:         id,
		Title:      ptr("a title"),
		Body:       ptr("a body"),
		AddTags:    []string{"one", "two"},
		RemoveTags: []notes.SetRemoval{{Element: "gone", Tags: [][]byte{{1, 2, 3}, {4}}}},
		Pinned:     ptr(true),
		Rank:       ptr(-2.5),
		Views:      ptr(int64(-7)),
		Cover:      ptr(local.Blob{Hash: [32]byte{0xaa, 0xbb}}),
		Legacy:     ptr("still on the wire"),
	}

	got, err := notes.DecodePayload(want.Encode())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertPayloadEqual(t, got, want)

	// Encoding is a function of the value, not of the moment: the same payload
	// twice must be the same bytes, or op_id would not be a content hash.
	if !bytes.Equal(want.Encode(), got.Encode()) {
		t.Error("re-encoding a decoded payload produced different bytes")
	}
}

// An absent field and a field set to its zero value are different operations,
// and the difference has to survive both directions.
//
// This is the property that makes "clear the title" expressible at all. If the
// encoder skipped a zero the way proto3 does, clearing a title and not touching
// one would be the same bytes, and the merge for a field nobody wrote would run
// anyway — overwriting a concurrent edit with a value nobody chose.
func TestAbsentIsNotZeroForEveryFieldKind(t *testing.T) {
	t.Parallel()

	id := local.NewID()
	empty := notes.Payload{ID: id}
	emptyBytes := empty.Encode()

	for _, tc := range []struct {
		kind    string
		zero    notes.Payload
		present func(notes.Payload) bool
	}{
		{"lww string", notes.Payload{ID: id, Title: ptr("")},
			func(p notes.Payload) bool { return p.Title != nil && *p.Title == "" }},
		{"lww bool", notes.Payload{ID: id, Pinned: ptr(false)},
			func(p notes.Payload) bool { return p.Pinned != nil && !*p.Pinned }},
		{"lww float", notes.Payload{ID: id, Rank: ptr(0.0)},
			func(p notes.Payload) bool { return p.Rank != nil && *p.Rank == 0 }},
		{"counter", notes.Payload{ID: id, Views: ptr(int64(0))},
			func(p notes.Payload) bool { return p.Views != nil && *p.Views == 0 }},
		{"blob", notes.Payload{ID: id, Cover: ptr(local.Blob{})},
			func(p notes.Payload) bool { return p.Cover != nil && p.Cover.IsZero() }},
		{"deprecated lww", notes.Payload{ID: id, Legacy: ptr("")},
			func(p notes.Payload) bool { return p.Legacy != nil && *p.Legacy == "" }},
		{"orset add", notes.Payload{ID: id, AddTags: []string{""}},
			func(p notes.Payload) bool { return len(p.AddTags) == 1 && p.AddTags[0] == "" }},
		{"orset remove", notes.Payload{ID: id, RemoveTags: []notes.SetRemoval{{Element: ""}}},
			func(p notes.Payload) bool { return len(p.RemoveTags) == 1 && p.RemoveTags[0].Element == "" }},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			encoded := tc.zero.Encode()
			if bytes.Equal(encoded, emptyBytes) {
				t.Fatalf("a zero-valued %s encodes identically to an absent one", tc.kind)
			}
			got, err := notes.DecodePayload(encoded)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !tc.present(got) {
				t.Errorf("a zero-valued %s decoded as absent", tc.kind)
			}
		})
	}

	// And the other direction: nothing set decodes as nothing set.
	got, err := notes.DecodePayload(emptyBytes)
	if err != nil {
		t.Fatalf("decode an id-only payload: %v", err)
	}
	if got.ID != id {
		t.Errorf("ID = %s, want %s", got.ID, id)
	}
	if got.Title != nil || got.Pinned != nil || got.Rank != nil || got.Views != nil ||
		got.Cover != nil || got.Legacy != nil || got.Body != nil ||
		len(got.AddTags) != 0 || len(got.RemoveTags) != 0 {
		t.Errorf("an id-only payload decoded with fields set: %+v", got)
	}
}

func TestDeletePayloadRoundTrip(t *testing.T) {
	t.Parallel()

	for _, deleted := range []bool{true, false} {
		want := notes.DeletePayload{ID: local.NewID(), Deleted: deleted}
		got, err := notes.DecodeDeletePayload(want.Encode())
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got != want {
			t.Errorf("round trip = %+v, want %+v", got, want)
		}
	}
	// A delete that omitted the flag would default to a value nobody signed.
	if _, err := notes.DecodeDeletePayload(notes.Payload{ID: local.NewID()}.Encode()); err == nil {
		t.Error("a delete payload with no flag was accepted")
	}
}

// The decoder refuses everything the encoder would not have produced. Each case
// below is a byte sequence a hostile or buggy peer can send, and none of them
// may be skipped, defaulted, or interpreted generously — a payload with two
// readings is an operation with two meanings.
func TestDecoderIsStrict(t *testing.T) {
	t.Parallel()

	id := local.NewID()
	valid := notes.Payload{ID: id, Title: ptr("x"), Pinned: ptr(true)}.Encode()

	for _, tc := range []struct {
		name  string
		bytes []byte
	}{
		{"empty", nil},
		{"no id", notes.Payload{ID: id}.Encode()[18:]},
		{"trailing byte", append(append([]byte(nil), valid...), 0x00)},
		{"truncated", valid[:len(valid)-1]},
		{"unknown field number", append(append([]byte(nil), valid...), 0xfa, 0x01, 0x01)},
		{"wrong wire type", func() []byte {
			// Field 2 (Title) declared as a varint rather than bytes.
			b := append([]byte(nil), valid[:18]...)
			return append(b, 2<<3|0, 0x01)
		}()},
		{"repeated scalar", append(append([]byte(nil), valid...), valid[18:21]...)},
		{"length overruns", append(append([]byte(nil), valid[:18]...), 2<<3|2, 0x7f, 'a')},
		{"non-minimal varint", append(append([]byte(nil), valid[:18]...), 2<<3|2, 0x80, 0x00)},
		{"boolean is 2", func() []byte {
			b := append([]byte(nil), notes.Payload{ID: id}.Encode()...)
			return append(b, 6<<3|0, 0x02)
		}()},
		{"short id", func() []byte {
			b := []byte{1<<3 | 2, 15}
			return append(b, make([]byte, 15)...)
		}()},
		{"field 0", []byte{0x00, 0x00}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := notes.DecodePayload(tc.bytes)
			if err == nil {
				t.Fatalf("accepted %s: %+v", tc.name, p)
			}
			if !strings.Contains(err.Error(), "malformed payload") {
				t.Errorf("error = %q, want it to name the fault", err)
			}
		})
	}
}

// A malformed payload reaching a reducer must come back as one machine-readable
// reason, so that support greps a single field rather than prose
// (DESIGN.md §7.4, §14.2).
func TestAMalformedPayloadIsRejectedByReason(t *testing.T) {
	t.Parallel()
	ws := newReplicas(t, 1)[0]

	for kind, reducer := range gen.Schema().Reducers {
		err := ws.Commit(context.Background(), func(tx *local.Tx) error {
			// The report on a failure path is discarded here deliberately: a
			// reducer that refused wrote nothing, and what it claims to have
			// touched is not the subject of this test.
			_, err := reducer.Apply(tx, local.OpHeader{
				WorkspaceID: ws.ID(),
				Kind:        kind,
			}, []byte{0xff, 0xff, 0xff})
			return err
		})
		var reject *local.RejectError
		if !asReject(err, &reject) {
			t.Errorf("%s: err = %v, want a *local.RejectError", kind, err)
			continue
		}
		if reject.Reason != local.ReasonMalformedPayload {
			t.Errorf("%s: reason = %q, want %q", kind, reject.Reason, local.ReasonMalformedPayload)
		}
	}
}

func asReject(err error, target **local.RejectError) bool {
	for err != nil {
		if r, ok := err.(*local.RejectError); ok {
			*target = r
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
