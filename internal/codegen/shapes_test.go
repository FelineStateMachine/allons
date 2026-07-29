package codegen_test

import (
	"context"
	"testing"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/bags"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/pings"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/tallies"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/widgets"
	"github.com/FelineStateMachine/allons/local"
)

// The model shapes the example application does not have, driven end to end.
//
// Everything here goes the long way round: a repository call builds a payload,
// Emit signs and appends it, the reducer writes, and the assertion reads the
// reduced row back. A value that survives that is a value whose encoding, whose
// merge, and whose column type all agree — which is three separate things a
// compile check does not settle.

// Every Go type a register accepts, written through the operation path and read
// back. A narrow integer that lost its sign in zigzag, or a float that went
// through a decimal rendering, fails here and nowhere else.
func TestEveryRegisterTypeSurvivesTheOperationPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pair := newReplicas(t, 2)
	ws, peer := pair[0], pair[1]

	ref := local.NewID()
	attn := local.Blob{Hash: [32]byte{0xfe, 0xed}}
	seen := local.PackHLC(1_700_000_000_000, 42)

	w, err := widgets.Of(ws).Create(ctx,
		widgets.SetStr("text"),
		widgets.SetFlag(true),
		widgets.SetN(-1),
		widgets.SetN8(-128),
		widgets.SetN16(-32768),
		widgets.SetN32(-2147483648),
		widgets.SetN64(-9223372036854775808),
		widgets.SetU8(255),
		widgets.SetU16(65535),
		widgets.SetU32(4294967295),
		widgets.SetF32(-0.5),
		widgets.SetF64(1e300),
		widgets.SetRef(ref),
		widgets.SetSeen(seen),
		widgets.SetRaw([]byte{0x00, 0x01, 0xff}),
		widgets.SetAttn(attn),
	)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// Read it back on a replica that has only ever seen the operation, so the
	// assertion is about the payload rather than about anything the author kept
	// in memory.
	for _, env := range operations(t, ws) {
		deliver(t, peer, env)
	}
	got, err := widgets.Of(peer).Get(ctx, w.ID())
	if err != nil {
		t.Fatalf("the peer did not materialize the widget: %v", err)
	}

	for _, c := range []struct {
		field string
		got   any
		want  any
	}{
		{"Str", got.Str(), "text"},
		{"Flag", got.Flag(), true},
		{"N", got.N(), int(-1)},
		{"N8", got.N8(), int8(-128)},
		{"N16", got.N16(), int16(-32768)},
		{"N32", got.N32(), int32(-2147483648)},
		{"N64", got.N64(), int64(-9223372036854775808)},
		{"U8", got.U8(), uint8(255)},
		{"U16", got.U16(), uint16(65535)},
		{"U32", got.U32(), uint32(4294967295)},
		{"F32", got.F32(), float32(-0.5)},
		{"F64", got.F64(), 1e300},
		{"Ref", got.Ref(), ref},
		{"Seen", got.Seen(), seen},
		{"Attn", got.Attn().Hash, attn.Hash},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.field, c.got, c.want)
		}
	}
	if raw := got.Raw(); len(raw) != 3 || raw[0] != 0 || raw[1] != 1 || raw[2] != 0xff {
		t.Errorf("Raw = %x, want 0001ff", raw)
	}

	if fa, fb := fingerprint(t, ws), fingerprint(t, peer); fa != fb {
		t.Errorf("the two replicas disagree: %s vs %s",
			local.FingerprintHex(fa), local.FingerprintHex(fb))
	}
}

// The three degenerate shapes. Each of them emitted code that parsed and
// gofmt'd but did not compile at some point during this milestone, and each
// runs a merge with a different subset of the header available to it.
func TestDegenerateModelsRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pair := newReplicas(t, 2)
	ws, peer := pair[0], pair[1]

	// A counter-only model: the merge names the replica and never the clock.
	tally, err := tallies.Of(ws).Create(ctx, tallies.IncHits(5))
	if err != nil {
		t.Fatalf("create a tally: %v", err)
	}
	if _, err := tallies.Of(ws).Update(ctx, tally.ID(), tallies.IncHits(-2)); err != nil {
		t.Fatal(err)
	}

	// A set-only model: the merge names the clock and never the replica.
	bag, err := bags.Of(ws).Create(ctx, bags.AddItems("a", "b"))
	if err != nil {
		t.Fatalf("create a bag: %v", err)
	}
	if _, err := bags.Of(ws).Update(ctx, bag.ID(), bags.RemoveItems("a")); err != nil {
		t.Fatal(err)
	}

	// An identifier and nothing else. The create carries no fields at all,
	// which is still an operation — it is what brings the entity into being.
	ping, err := pings.Of(ws).Create(ctx)
	if err != nil {
		t.Fatalf("create a ping: %v", err)
	}

	for _, env := range operations(t, ws) {
		deliver(t, peer, env)
	}

	if got, err := tallies.Of(peer).Get(ctx, tally.ID()); err != nil || got.Hits() != 3 {
		t.Errorf("Hits = %v (err %v), want 3", got.Hits(), err)
	}
	if got, err := bags.Of(peer).Get(ctx, bag.ID()); err != nil || len(got.Items()) != 1 || got.Items()[0] != "b" {
		t.Errorf("Items = %v (err %v), want [b]", got.Items(), err)
	}
	if _, err := pings.Of(peer).Get(ctx, ping.ID()); err != nil {
		t.Errorf("the peer did not materialize a field-less entity: %v", err)
	}

	if fa, fb := fingerprint(t, ws), fingerprint(t, peer); fa != fb {
		t.Errorf("the two replicas disagree: %s vs %s",
			local.FingerprintHex(fa), local.FingerprintHex(fb))
	}
}

// One registry, several models. MustReducers refuses a duplicate kind, so this
// also checks that four models did not collide on one vocabulary
// (DESIGN.md §10.2).
func TestTheRegistryCoversEveryKindOfEveryModel(t *testing.T) {
	t.Parallel()

	want := []string{
		"bags.create", "bags.update",
		"notes.create", "notes.delete", "notes.update",
		"pings.create", "pings.update",
		"tallies.create", "tallies.update",
		"widgets.create", "widgets.delete", "widgets.update",
	}
	got := gen.Schema().Reducers.Kinds()
	if len(got) != len(want) {
		t.Fatalf("registered kinds = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("kind %d = %s, want %s", i, got[i], want[i])
		}
	}
	// A model with no delete flag has no delete kind, rather than one that
	// would quarantine on every peer that received it.
	for _, absent := range []string{"bags.delete", "pings.delete", "tallies.delete"} {
		if _, ok := gen.Schema().Reducers[absent]; ok {
			t.Errorf("%s is registered, but the model has no delete flag", absent)
		}
	}
}
