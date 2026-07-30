package sync

import (
	"bytes"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/wire"
)

// These are the two pieces most likely to be wrong in a way that only shows up
// after a month offline, so they are tested without a network, a clock, or a
// database.

func replicaID(b byte) oplog.ReplicaID {
	var id oplog.ReplicaID
	id[0] = b
	return id
}

func TestWantRangesAsksOnlyForWhatIsMissing(t *testing.T) {
	alpha, bravo := replicaID(1), replicaID(2)

	got := wantRanges(
		[]Head{{Replica: alpha, Contiguous: 10}, {Replica: bravo, Contiguous: 4}},
		[]Head{{Replica: alpha, Contiguous: 7}, {Replica: bravo, Contiguous: 9}},
		DefaultMaxWantSpan,
	)

	// Nothing is asked for alpha: we are ahead of them there, and they will
	// derive the mirror-image WANT from the heads we sent. A design where both
	// sides push what they think the other lacks sends everything twice.
	if len(got) != 1 {
		t.Fatalf("ranges = %+v, want exactly one", got)
	}
	if got[0].ReplicaID != [32]byte(bravo) || got[0].FromSeq != 5 || got[0].ToSeq != 9 {
		t.Errorf("range = %+v, want bravo 5..9", got[0])
	}
}

func TestWantRangesAsksFromZeroForAnUnknownReplica(t *testing.T) {
	charlie := replicaID(3)
	got := wantRanges(nil, []Head{{Replica: charlie, Contiguous: 3}}, DefaultMaxWantSpan)
	if len(got) != 1 || got[0].FromSeq != 1 || got[0].ToSeq != 3 {
		t.Fatalf("ranges = %+v, want a single 1..3", got)
	}
}

// Requests are chunked at MaxWantSpan so a peer that has been offline for a
// year does not ask for one enormous stream (DESIGN.md §8.3).
func TestWantRangesChunkAtTheSpanLimit(t *testing.T) {
	alpha := replicaID(1)
	got := wantRanges(nil, []Head{{Replica: alpha, Contiguous: 25}}, 10)

	want := []wire.Range{
		{ReplicaID: [32]byte(alpha), FromSeq: 1, ToSeq: 10},
		{ReplicaID: [32]byte(alpha), FromSeq: 11, ToSeq: 20},
		{ReplicaID: [32]byte(alpha), FromSeq: 21, ToSeq: 25},
	}
	if len(got) != len(want) {
		t.Fatalf("ranges = %+v, want %d chunks", got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("chunk %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Every sequence number is covered exactly once. A chunker that dropped or
	// repeated a boundary would still look plausible in the shape above.
	next := uint64(1)
	for _, r := range got {
		if r.FromSeq != next {
			t.Fatalf("chunk starts at %d, want %d — the boundary is wrong", r.FromSeq, next)
		}
		next = r.ToSeq + 1
	}
}

func TestWantRangesAskForNothingWhenLevel(t *testing.T) {
	alpha := replicaID(1)
	heads := []Head{{Replica: alpha, Contiguous: 12}}
	if got := wantRanges(heads, heads, DefaultMaxWantSpan); len(got) != 0 {
		t.Fatalf("ranges = %+v, want none", got)
	}
}

// ── batching ────────────────────────────────────────────────────────────────

// DESIGN.md §8.3 bounds a batch by "≤ 256 ops or 512 KiB per batch, whichever
// first". Only the first half is obvious, and a workspace whose payloads are
// large is exactly the one that never converges if the second is missing.
func TestWriteOpsSplitsByBothCountAndBytes(t *testing.T) {
	sess := func(perFrame int) *session {
		opts := Options{MaxOpsPerFrame: perFrame}
		opts.withDefaults()
		return &session{e: &Engine{opts: opts}, maxFrame: wire.MaxFrame}
	}

	envelopes := func(n int, payload int) []oplog.Envelope {
		out := make([]oplog.Envelope, n)
		for i := range out {
			out[i] = oplog.Envelope{
				Seq:     uint64(i + 1),
				Kind:    "test.inc",
				Payload: make([]byte, payload),
			}
		}
		return out
	}

	read := func(t *testing.T, b *bytes.Buffer) []*wire.Ops {
		t.Helper()
		var got []*wire.Ops
		for b.Len() > 0 {
			f, err := wire.ReadFrame(b, wire.MaxFrame)
			if err != nil {
				t.Fatalf("read frame: %v", err)
			}
			ops, ok := f.Msg.(*wire.Ops)
			if !ok {
				t.Fatalf("frame carried %T, want *wire.Ops", f.Msg)
			}
			got = append(got, ops)
		}
		return got
	}

	t.Run("by count", func(t *testing.T) {
		var buf bytes.Buffer
		if err := sess(4).writeOps(&buf, envelopes(10, 8)); err != nil {
			t.Fatal(err)
		}
		frames := read(t, &buf)
		if len(frames) != 3 {
			t.Fatalf("%d frames, want 3 for ten operations at four per batch", len(frames))
		}
		total := 0
		for _, f := range frames {
			if len(f.Envelopes) > 4 {
				t.Errorf("a frame carried %d operations, over the limit", len(f.Envelopes))
			}
			total += len(f.Envelopes)
		}
		if total != 10 {
			t.Errorf("%d operations survived the split, want 10", total)
		}
	})

	// The other half of the split gate-a §7 asked for. A default session puts
	// two hundred operations in *one* frame, because the wire's cap is 256
	// (DESIGN.md §8.1, frozen), while the receiver applies the same two hundred
	// in chunks of MaxApplyBatch — see
	// TestTheApplyTransactionIsSmallerThanTheWireFrame, which asserts the other
	// end. Neither test alone shows the two limits are independent; together
	// they do.
	t.Run("the wire cap is not the apply batch", func(t *testing.T) {
		var buf bytes.Buffer
		s := sess(0) // defaults, as a real session has them
		if err := s.writeOps(&buf, envelopes(200, 8)); err != nil {
			t.Fatal(err)
		}
		frames := read(t, &buf)
		if len(frames) != 1 || len(frames[0].Envelopes) != 200 {
			t.Fatalf("%d frames, first carrying %d envelopes: two hundred small "+
				"operations fit in one frame at the frozen cap of %d",
				len(frames), len(frames[0].Envelopes), wire.MaxOpsPerFrame)
		}
		if s.e.opts.MaxApplyBatch >= 200 {
			t.Fatalf("MaxApplyBatch is %d, so this test cannot distinguish the two limits",
				s.e.opts.MaxApplyBatch)
		}
	})

	// A caller asking for more than the frozen cap is clamped, not obeyed. The
	// alternative is frames every shipped peer refuses, produced by a build that
	// reported no error — a workspace that never converges, with a
	// configuration file that looks fine.
	t.Run("the frozen cap cannot be raised", func(t *testing.T) {
		var buf bytes.Buffer
		if err := sess(wire.MaxOpsPerFrame*4).writeOps(&buf, envelopes(300, 8)); err != nil {
			t.Fatal(err)
		}
		for i, f := range read(t, &buf) {
			if len(f.Envelopes) > wire.MaxOpsPerFrame {
				t.Errorf("frame %d carried %d envelopes, over the frozen cap of %d",
					i, len(f.Envelopes), wire.MaxOpsPerFrame)
			}
		}
	})

	t.Run("by bytes", func(t *testing.T) {
		var buf bytes.Buffer
		// Sixteen operations of 200 KiB would be one frame by count and four
		// megabytes on the wire, which no negotiated MaxFrame accepts.
		if err := sess(256).writeOps(&buf, envelopes(16, 200<<10)); err != nil {
			t.Fatal(err)
		}
		frames := read(t, &buf)
		if len(frames) < 6 {
			t.Fatalf("%d frames, want the byte budget to have split them", len(frames))
		}
		for _, f := range frames {
			if n := len(wire.Of(f).Marshal()); n > wire.MaxFrame {
				t.Errorf("a frame is %d bytes, over MaxFrame", n)
			}
		}
	})
}

// A typo in our own advertised feature list is refused at construction.
//
// Nothing downstream can catch it: features negotiate by intersection, so an
// unknown string matches nothing on every peer, and the result is a capability
// that never turns on with no error anywhere. That is indistinguishable from
// "every peer is older than this feature", which is the diagnosis somebody would
// otherwise spend an afternoon reaching.
func TestEngineRefusesAnUnknownAdvertisedFeature(t *testing.T) {
	_, err := New(Options{Features: []string{wire.FeatureBlobs, "blobz"}})
	if err == nil {
		t.Fatal("advertising an unknown feature was accepted")
	}
	if !strings.Contains(err.Error(), "blobz") || !strings.Contains(err.Error(), wire.FeatureBlobs) {
		t.Errorf("error should name the typo and the known set, got: %v", err)
	}

	// Every frozen feature this build can honour must be advertisable, or the
	// check refuses something legitimate. These Options are otherwise empty, so
	// New still fails — on the missing log, which is the point: the complaint
	// must not be about features.
	var advertisable []string
	for _, f := range wire.Features {
		if f != wire.FeatureZstd {
			advertisable = append(advertisable, f)
		}
	}
	_, err = New(Options{Features: advertisable})
	if err == nil || strings.Contains(err.Error(), "not a known feature") {
		t.Errorf("the frozen feature set must be advertisable, got: %v", err)
	}
}

// zstd is frozen vocabulary this build must refuse to advertise, and the reason
// is not that compression is unimplemented — blobs and snapshots are equally
// unimplemented and advertisable.
//
// It is that a feature's *absence* has a defined behaviour under DESIGN.md §10.1
// ("no zstd ⇒ send uncompressed") and its false presence has none: advertising
// it invites the peer to send frames this build would have to decode with a
// decompressor bounded by §8.4's output and ratio caps, and there is no
// decompressor here at all. A capability we cannot honour is the one thing the
// additive-features rule does not survive.
func TestEngineRefusesToAdvertiseCompressionItCannotBound(t *testing.T) {
	_, err := New(Options{Features: []string{wire.FeatureZstd}})
	if err == nil {
		t.Fatal("advertising zstd with no decompressor was accepted")
	}
	if !strings.Contains(err.Error(), wire.FeatureZstd) || !strings.Contains(err.Error(), "8.4") {
		t.Errorf("the error should name the feature and the bound it is missing, got: %v", err)
	}
}
