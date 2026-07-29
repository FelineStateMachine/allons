package sync

import (
	"bytes"
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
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

// ── negotiation ─────────────────────────────────────────────────────────────

func testHello(t *testing.T, mutate func(*wire.Hello)) (localHello, *wire.Hello) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var us, them transport.EndpointID
	us[0], them[0] = 'a', 'b'

	local := localHello{
		desc: Descriptor{
			WorkspaceID:       oplog.WorkspaceID{9},
			SchemaVersion:     4,
			SchemaMinReadable: 2,
			SchemaHash:        [32]byte{7},
		},
		maxFrame: wire.MaxFrame,
		features: []string{wire.FeatureBlobs, wire.FeatureZstd},
		binding:  channelBinding(them, us),
	}

	remoteBinding := channelBinding(them, us)
	h := &wire.Hello{
		WorkspaceID:     [32]byte(local.desc.WorkspaceID),
		ChannelBinding:  remoteBinding[:],
		Proof:           helloProof(priv, remoteBinding),
		ProtocolVersion: wire.Version,
		ProtocolMin:     wire.VersionMin,
		SchemaVersion:   4,
		SchemaMinRead:   2,
		SchemaHash:      local.desc.SchemaHash[:],
		Features:        []string{wire.FeatureZstd, wire.FeatureSnapshots},
		MaxFrame:        64 << 10,
		ReplicaClass:    wire.ReplicaClassFull,
	}
	copy(h.ReplicaID[:], pub)
	if mutate != nil {
		mutate(h)
	}
	return local, h
}

func TestNegotiateAcceptsAMatchingPeer(t *testing.T) {
	local, remote := testHello(t, nil)
	n, ack := negotiate(local, remote)
	if !ack.Accepted {
		t.Fatalf("handshake refused: %s", ack.Reason)
	}
	if n.MaxFrame != 64<<10 {
		t.Errorf("max_frame = %d, want the smaller of the two", n.MaxFrame)
	}
	if len(n.Features) != 1 || n.Features[0] != wire.FeatureZstd {
		t.Errorf("features = %v, want the intersection", n.Features)
	}
	if n.Degraded || n.RefuseTheirOps {
		t.Error("equal schema versions are neither degraded nor unreadable")
	}
}

// The proof ties the workspace identity to *this* connection. A hello whose
// proof was produced for another one is not a hello for us.
func TestNegotiateRefusesAProofForAnotherConnection(t *testing.T) {
	local, remote := testHello(t, nil)
	local.binding[0] ^= 0xff

	_, ack := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("a proof over the wrong binding was accepted")
	}
	if ack.Code != transport.CloseBadProof {
		t.Errorf("code = %d, want CloseBadProof", ack.Code)
	}
}

func TestNegotiateRefusesAnotherWorkspace(t *testing.T) {
	local, remote := testHello(t, func(h *wire.Hello) { h.WorkspaceID[1] = 0xff })
	_, ack := negotiate(local, remote)
	if ack.Accepted || ack.Code != transport.CloseNotAMember {
		t.Fatalf("accepted=%v code=%d, want a NotAMember refusal", ack.Accepted, ack.Code)
	}
}

// Equal schema version with a different hash means somebody shipped edited
// generator output. Two of those diverge while reporting success, so it is the
// one hard reject in DESIGN.md §10.2.
func TestNegotiateHardRejectsASchemaHashMismatch(t *testing.T) {
	local, remote := testHello(t, func(h *wire.Hello) {
		hash := make([]byte, 32)
		hash[0] = 0xaa
		h.SchemaHash = hash
	})
	_, ack := negotiate(local, remote)
	if ack.Accepted || ack.Code != transport.CloseSchemaHashMismatch {
		t.Fatalf("accepted=%v code=%d, want a SchemaHashMismatch refusal", ack.Accepted, ack.Code)
	}
}

// A newer peer is quarantined and forwarded, not refused: an old peer is still
// a useful relay (DESIGN.md §10.2).
func TestNegotiateAcceptsANewerSchemaAsDegraded(t *testing.T) {
	local, remote := testHello(t, func(h *wire.Hello) {
		h.SchemaVersion = 9
		h.SchemaHash = nil
	})
	n, ack := negotiate(local, remote)
	if !ack.Accepted {
		t.Fatalf("a newer peer must still sync: %s", ack.Reason)
	}
	if !n.Degraded {
		t.Error("a newer peer's operations are stored unapplied, which is degraded")
	}
}

// A peer too old to interpret: we refuse its operations but still serve ours.
func TestNegotiateRefusesOpsFromAnUnreadableSchema(t *testing.T) {
	local, remote := testHello(t, func(h *wire.Hello) {
		h.SchemaVersion = 1
		h.SchemaHash = nil
	})
	n, ack := negotiate(local, remote)
	if !ack.Accepted {
		t.Fatalf("we still serve our operations to an old peer: %s", ack.Reason)
	}
	if !n.RefuseTheirOps {
		t.Error("operations below min-readable cannot be reduced and must not be requested")
	}
}

func TestNegotiateReportsWhichSideMustUpgrade(t *testing.T) {
	t.Run("remote is too old", func(t *testing.T) {
		local, remote := testHello(t, func(h *wire.Hello) { h.ProtocolVersion = wire.VersionMin - 1 })
		_, ack := negotiate(local, remote)
		if ack.Accepted || ack.Code != transport.CloseUpgradeRequiredRemote {
			t.Fatalf("accepted=%v code=%d", ack.Accepted, ack.Code)
		}
	})
	t.Run("we are too old", func(t *testing.T) {
		local, remote := testHello(t, func(h *wire.Hello) { h.ProtocolMin = wire.Version + 1 })
		_, ack := negotiate(local, remote)
		if ack.Accepted || ack.Code != transport.CloseUpgradeRequiredLocal {
			t.Fatalf("accepted=%v code=%d", ack.Accepted, ack.Code)
		}
	})
}

// "full" is the only legal replica_class in v1. The field exists so leaf
// replicas can arrive as a negotiation rather than as a protocol break, which
// only works if this build refuses one instead of guessing.
func TestNegotiateRefusesAnUnknownReplicaClass(t *testing.T) {
	local, remote := testHello(t, func(h *wire.Hello) { h.ReplicaClass = "leaf" })
	_, ack := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("a replica class this version cannot serve was accepted")
	}
}

// ── batching ────────────────────────────────────────────────────────────────

// DESIGN.md §8.3 bounds a batch by "≤ 256 ops or 512 KiB per batch, whichever
// first". Only the first half is obvious, and a workspace whose payloads are
// large is exactly the one that never converges if the second is missing.
func TestWriteOpsSplitsByBothCountAndBytes(t *testing.T) {
	sess := func(perBatch int) *session {
		opts := Options{MaxOpsPerBatch: perBatch}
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

	// Every frozen feature must be advertisable, or the check refuses something
	// legitimate. These Options are otherwise empty, so New still fails — on the
	// missing log, which is the point: the complaint must not be about features.
	_, err = New(Options{Features: wire.Features})
	if err == nil || strings.Contains(err.Error(), "not a known feature") {
		t.Errorf("the frozen feature set must be advertisable, got: %v", err)
	}
}
