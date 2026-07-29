package oplog

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// ── the golden vector ───────────────────────────────────────────────────────

// goldenBodyHex is the canonical body of goldenEnvelope, written out literally.
//
// CHANGING THIS CONSTANT BREAKS EVERY SIGNATURE THIS PROJECT HAS EVER
// PRODUCED. It is not a snapshot to re-record when the encoder changes; it is
// the encoder's specification. An operation signed by a peer in 2026 must still
// verify on a replica built in 2036, and the only thing standing between those
// two builds is that both produce these bytes. If this test fails, the change
// that broke it is a protocol version bump (DESIGN.md §10.1), not a fix here.
//
// Read left to right:
//
//	12 20 <32B>   field 2 workspace_id
//	1a 20 <32B>   field 3 replica_id
//	20 2a         field 4 seq        = 42
//	28 87…01      field 5 hlc        = 111411200000000007
//	30 03         field 6 schema_ver = 3
//	3a 20 <32B>   field 7 epoch_id
//	42 0c "notes.update"
//	4a 04 deadbeef
//
// Fields 1 and 10 are absent because neither op_id nor the signature can cover
// itself (DESIGN.md §7.1).
const goldenBodyHex = "1220000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f" +
	"1a20202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f" +
	"202a" +
	"28878080c0d6fcf3c501" +
	"3003" +
	"3a20404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f" +
	"420c6e6f7465732e757064617465" +
	"4a04deadbeef"

// goldenOpIDHex is BLAKE3("allons.op.v1" ‖ goldenBody). Same warning applies:
// op_id is the primary key of the operation log on every replica.
const goldenOpIDHex = "024f73c288c463f2fc10b5e1ee678ad97028abeebdf05fe91fef5170e9241e7e"

// goldenEnvelope uses ascending byte patterns for the three 32-byte fields so
// that a transposition of workspace_id, replica_id, and epoch_id shows up as a
// diff rather than as three identical blocks.
func goldenEnvelope() Envelope {
	var ws WorkspaceID
	var rep ReplicaID
	var ep [32]byte
	for i := range 32 {
		ws[i] = byte(i)
		rep[i] = byte(0x20 + i)
		ep[i] = byte(0x40 + i)
	}
	return Envelope{
		WorkspaceID: ws,
		ReplicaID:   rep,
		Seq:         42,
		HLC:         PackHLC(1_700_000_000_000, 7),
		SchemaVer:   3,
		EpochID:     ep,
		Kind:        "notes.update",
		Payload:     []byte{0xde, 0xad, 0xbe, 0xef},
	}
}

func TestGoldenCanonicalBody(t *testing.T) {
	got := hex.EncodeToString(goldenEnvelope().CanonicalBody())
	if got != goldenBodyHex {
		t.Fatalf("canonical body changed\n got %s\nwant %s", got, goldenBodyHex)
	}
}

func TestGoldenOpID(t *testing.T) {
	if got := goldenEnvelope().ComputeOpID().String(); got != goldenOpIDHex {
		t.Fatalf("op_id changed\n got %s\nwant %s", got, goldenOpIDHex)
	}
}

// TestCanonicalBodyOmitsOpIDAndSignature pins the "fields 1 and 10 omitted"
// half of the rule: populating them must not move a single byte, or the
// signature would depend on values produced after signing.
func TestCanonicalBodyOmitsOpIDAndSignature(t *testing.T) {
	base := goldenEnvelope()
	filled := goldenEnvelope()
	for i := range 32 {
		filled.OpID[i] = 0xaa
	}
	for i := range 64 {
		filled.Signature[i] = 0xbb
	}
	if !bytes.Equal(base.CanonicalBody(), filled.CanonicalBody()) {
		t.Fatal("canonical body depends on op_id or signature")
	}
}

// TestZeroFieldsAreStillEmitted is the "omit nothing" rule. proto3's default
// marshaller would drop every one of these; two implementations disagreeing
// about which zeros to drop is exactly the divergence this rule prevents.
func TestZeroFieldsAreStillEmitted(t *testing.T) {
	// The three 32-byte identifiers are arrays, so their zero value is 32 zero
	// bytes rather than an absent field; seq, hlc, schema_ver, kind, and
	// payload are all genuinely empty and are emitted anyway.
	zeros := make([]byte, 32)
	var want []byte
	want = append(want, 0x12, 0x20) // 2 workspace_id
	want = append(want, zeros...)
	want = append(want, 0x1a, 0x20) // 3 replica_id
	want = append(want, zeros...)
	want = append(want, 0x20, 0x00) // 4 seq = 0
	want = append(want, 0x28, 0x00) // 5 hlc = 0
	want = append(want, 0x30, 0x00) // 6 schema_ver = 0
	want = append(want, 0x3a, 0x20) // 7 epoch_id
	want = append(want, zeros...)
	want = append(want, 0x42, 0x00) // 8 kind, empty
	want = append(want, 0x4a, 0x00) // 9 payload, empty

	if body := (Envelope{}).CanonicalBody(); !bytes.Equal(body, want) {
		t.Fatalf("zero envelope body\n got %x\nwant %x", body, want)
	}
}

// ── round trip ──────────────────────────────────────────────────────────────

func testKey(t *testing.T, seed byte) ed25519.PrivateKey {
	t.Helper()
	s := make([]byte, ed25519.SeedSize)
	for i := range s {
		s[i] = seed
	}
	return ed25519.NewKeyFromSeed(s)
}

// signed clears replica_id first so Sign fills it from the key: goldenEnvelope
// carries a readable byte pattern there, not a real public key.
func signed(t *testing.T, e Envelope) Envelope {
	t.Helper()
	e.ReplicaID = ReplicaID{}
	if err := e.Sign(testKey(t, 7)); err != nil {
		t.Fatalf("sign: %v", err)
	}
	return e
}

func equalEnvelopes(a, b Envelope) bool {
	return a.OpID == b.OpID &&
		a.WorkspaceID == b.WorkspaceID &&
		a.ReplicaID == b.ReplicaID &&
		a.Seq == b.Seq &&
		a.HLC == b.HLC &&
		a.SchemaVer == b.SchemaVer &&
		a.EpochID == b.EpochID &&
		a.Kind == b.Kind &&
		bytes.Equal(a.Payload, b.Payload) &&
		a.Signature == b.Signature
}

func TestRoundTrip(t *testing.T) {
	big := make([]byte, MaxPayload) // exactly 256 KiB: the limit is inclusive
	for i := range big {
		big[i] = byte(i * 31)
	}

	cases := []struct {
		name string
		env  Envelope
	}{
		{"golden", goldenEnvelope()},
		{"zero", Envelope{}},
		{"empty payload", func() Envelope { e := goldenEnvelope(); e.Payload = nil; return e }()},
		{"max seq and hlc", func() Envelope {
			e := goldenEnvelope()
			e.Seq = ^uint64(0)
			e.HLC = HLC(^uint64(0))
			e.SchemaVer = ^uint32(0)
			return e
		}()},
		{"multibyte kind", func() Envelope { e := goldenEnvelope(); e.Kind = "笔记.更新"; return e }()},
		{"256 KiB payload", func() Envelope { e := goldenEnvelope(); e.Payload = big; return e }()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.env.Marshal()
			got, err := Unmarshal(b)
			if err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !equalEnvelopes(got, tc.env) {
				t.Fatalf("round trip differs\n got %+v\nwant %+v", got.Header(), tc.env.Header())
			}
			if !bytes.Equal(got.Marshal(), b) {
				t.Fatal("re-marshal produced different bytes")
			}
		})
	}
}

// TestPayloadAliasing: Unmarshal must copy, because the caller's buffer is a
// reused read buffer in every real caller.
func TestUnmarshalCopiesPayload(t *testing.T) {
	e := goldenEnvelope()
	b := e.Marshal()
	got, err := Unmarshal(b)
	if err != nil {
		t.Fatal(err)
	}
	for i := range b {
		b[i] = 0
	}
	if !bytes.Equal(got.Payload, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("payload aliased the input buffer: %x", got.Payload)
	}
}

func TestPayloadLimit(t *testing.T) {
	e := goldenEnvelope()
	e.Payload = make([]byte, MaxPayload+1)
	if err := e.Sign(testKey(t, 1)); !errors.Is(err, ErrPayloadTooBig) {
		t.Fatalf("Sign: got %v, want ErrPayloadTooBig", err)
	}

	// Marshal cannot refuse — it has no error return, and a stored envelope
	// must always be re-encodable. The decoder is where the limit binds.
	e.ReplicaID = ReplicaID{}
	if _, err := Unmarshal(e.Marshal()); !errors.Is(err, ErrPayloadTooBig) {
		t.Fatalf("Unmarshal: got %v, want ErrPayloadTooBig", err)
	}
	if _, err := UnmarshalLimit(e.Marshal(), MaxPayload+1); err != nil {
		t.Fatalf("UnmarshalLimit with a raised limit: %v", err)
	}
}

// ── determinism ─────────────────────────────────────────────────────────────

func TestDeterministic(t *testing.T) {
	t.Run("same value twice", func(t *testing.T) {
		e := signed(t, goldenEnvelope())
		if !bytes.Equal(e.Marshal(), e.Marshal()) {
			t.Fatal("Marshal is not a function of its input")
		}
		if !bytes.Equal(e.CanonicalBody(), e.CanonicalBody()) {
			t.Fatal("CanonicalBody is not a function of its input")
		}
	})

	t.Run("independently constructed equals", func(t *testing.T) {
		// Built twice from scratch, with the payload slice allocated
		// separately, so nothing is shared between the two values.
		a := signed(t, goldenEnvelope())
		b := signed(t, goldenEnvelope())
		if !bytes.Equal(a.Marshal(), b.Marshal()) {
			t.Fatal("equal envelopes encode differently")
		}
		if a.OpID != b.OpID {
			t.Fatal("equal envelopes hash differently")
		}
		if a.Signature != b.Signature {
			t.Fatal("ed25519 signing is not deterministic here, which it must be")
		}
	})
}

// ── sign and verify ─────────────────────────────────────────────────────────

func TestSignVerify(t *testing.T) {
	e := signed(t, goldenEnvelope())
	if err := e.Verify(); err != nil {
		t.Fatalf("freshly signed envelope: %v", err)
	}
	if e.OpID != e.ComputeOpID() {
		t.Fatal("Sign did not fill op_id")
	}
	pub := testKey(t, 7).Public().(ed25519.PublicKey)
	if !bytes.Equal(e.ReplicaID[:], pub) {
		t.Fatal("Sign did not fill replica_id from the key")
	}
}

// TestSignRefusesForeignReplicaID: signing an envelope that names a different
// replica produces something no peer will ever accept, and the failure would
// otherwise surface only as a remote rejection.
func TestSignRefusesForeignReplicaID(t *testing.T) {
	e := goldenEnvelope() // replica_id is 0x20…0x3f, not a real public key
	if err := e.Sign(testKey(t, 7)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("got %v, want ErrMalformed", err)
	}
}

func TestVerifyRejectsTampering(t *testing.T) {
	base := signed(t, goldenEnvelope())

	t.Run("flipped bit in the body", func(t *testing.T) {
		// Every byte of the canonical body, one at a time. There is no
		// interesting subset: the point of the claim is that the whole body is
		// covered, so the whole body gets checked.
		body := base.CanonicalBody()
		for i := range body {
			e := signed(t, goldenEnvelope())
			raw := e.Marshal()
			// Field 1 occupies the first 34 bytes of the frame; the body
			// follows it, so offset i in the body is offset i+34 in the frame.
			raw[34+i] ^= 0x01
			got, err := Unmarshal(raw)
			if err != nil {
				continue // some flips break framing, which is also a rejection
			}
			if err := got.Verify(); err == nil {
				t.Fatalf("flipping body byte %d still verified", i)
			}
		}
	})

	t.Run("flipped bit in the signature", func(t *testing.T) {
		for i := range 64 {
			e := base
			e.Signature[i] ^= 0x80
			if err := e.Verify(); !errors.Is(err, ErrBadSignature) {
				t.Fatalf("signature byte %d: got %v, want ErrBadSignature", i, err)
			}
		}
	})

	t.Run("substituted replica_id", func(t *testing.T) {
		e := base
		other := testKey(t, 9).Public().(ed25519.PublicKey)
		copy(e.ReplicaID[:], other)
		if err := e.Verify(); !errors.Is(err, ErrBadSignature) {
			t.Fatalf("got %v, want ErrBadSignature", err)
		}
	})

	t.Run("swapped payload, signature kept", func(t *testing.T) {
		e := base
		e.Payload = []byte("a different payload entirely")
		if err := e.Verify(); !errors.Is(err, ErrBadSignature) {
			t.Fatalf("got %v, want ErrBadSignature", err)
		}
	})

	t.Run("op_id replaced with another valid hash", func(t *testing.T) {
		// Not junk: a genuine op_id, of a genuine other envelope. This is the
		// realistic version of the attack — the peer wants the log to key a
		// valid operation under an identifier of its choosing.
		other := goldenEnvelope()
		other.Seq = 43
		e := base
		e.OpID = other.ComputeOpID()
		if e.OpID == base.OpID {
			t.Fatal("test setup: the two op_ids collide")
		}
		if err := e.Verify(); !errors.Is(err, ErrOpIDMismatch) {
			t.Fatalf("got %v, want ErrOpIDMismatch", err)
		}
	})
}

// TestSignatureCoversMetadata is DESIGN.md §7.1's explicit claim: the signature
// covers seq, hlc, epoch_id, and schema_ver, so a peer cannot forward a mutated
// or re-sequenced operation. Each field gets its own subtest because each one
// corresponds to a distinct thing an intermediary would want to change — insert
// a gap in a replica's sequence, re-date an operation past an LWW rival, move
// it above an epoch floor that would otherwise reject it (DESIGN.md §12.1), or
// re-label it as a schema version whose reducer reads the payload differently.
func TestSignatureCoversMetadata(t *testing.T) {
	base := signed(t, goldenEnvelope())

	mutations := []struct {
		field string
		why   string
		apply func(*Envelope)
	}{
		{"seq", "re-sequencing would let a relay open or close gaps in a replica's log",
			func(e *Envelope) { e.Seq++ }},
		{"hlc", "re-dating would let a relay decide who wins an LWW merge",
			func(e *Envelope) { e.HLC = PackHLC(e.HLC.Wall()+1, 0) }},
		{"epoch_id", "re-epoching would let a relay carry an op past the anti-resurrection floor",
			func(e *Envelope) { e.EpochID[0] ^= 0xff }},
		{"schema_ver", "re-labelling would let a relay choose which reducer reads the payload",
			func(e *Envelope) { e.SchemaVer++ }},
	}

	for _, m := range mutations {
		t.Run(m.field, func(t *testing.T) {
			e := base
			m.apply(&e)
			if err := e.Verify(); !errors.Is(err, ErrBadSignature) {
				t.Fatalf("%s: got %v, want ErrBadSignature — %s", m.field, err, m.why)
			}
		})
	}
}

// TestVerifyOrderIsSignatureThenOpID: when both checks would fail, the
// signature is the one reported, because DESIGN.md §7.4 step 3 is what decides
// whether the operation is attributable to anyone at all — an unattributable
// envelope's op_id is not an interesting fact about it.
func TestVerifyOrderIsSignatureThenOpID(t *testing.T) {
	e := signed(t, goldenEnvelope())
	e.OpID = OpID{}
	e.Payload = []byte("changed too")
	// Both are wrong; the signature is reported, because DESIGN.md §7.4 step 3
	// is the check that decides whether the operation is attributable at all.
	if err := e.Verify(); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v, want ErrBadSignature", err)
	}
}

// ── decoder strictness ──────────────────────────────────────────────────────

func TestUnmarshalRejects(t *testing.T) {
	good := signed(t, goldenEnvelope()).Marshal()

	cases := []struct {
		name string
		in   []byte
		want error
	}{
		{"empty", nil, ErrMalformed},
		{"trailing garbage", append(append([]byte{}, good...), 0x00), ErrMalformed},
		{"trailing valid-looking field", append(append([]byte{}, good...), 0x5a, 0x01, 0x00), ErrMalformed},
		{"truncated frame", good[:len(good)-1], ErrMalformed},
		{"truncated varint", []byte{0x0a, 0x80}, ErrMalformed},
		{"varint with no terminator", append([]byte{0x20}, bytes.Repeat([]byte{0x80}, 11)...), ErrMalformed},
		{"non-minimal varint", []byte{0x0a, 0x80, 0x00}, ErrMalformed},
		{"wrong wire type on seq", []byte{0x22, 0x00}, ErrMalformed},
		{"wrong wire type on op_id", []byte{0x08, 0x01}, ErrMalformed},
		{"length overruns the buffer", []byte{0x0a, 0x7f, 0x01, 0x02}, ErrMalformed},
		{"short op_id", []byte{0x0a, 0x02, 0x01, 0x02}, ErrMalformed},
		{"field 0", []byte{0x00, 0x00}, ErrMalformed},
		{"missing signature", good[:len(good)-66], ErrMalformed},
		// Found by FuzzCanonicalBody: a lone trailing field satisfies "ends on
		// field 10" without being an envelope. Absent fields must be absent
		// errors, never defaults — nothing that is not there was signed.
		{"signature only", good[len(good)-66:], ErrMalformed},
		{"op_id only", good[:34], ErrMalformed},
		{"body without op_id", good[34:], ErrMalformed},
		{"schema_ver above uint32", schemaVerTooBig(), ErrMalformed},
		{"oversized kind", frameWithKind(strings.Repeat("x", MaxKind+1)), ErrBadKind},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Unmarshal(tc.in)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// TestUnmarshalRejectsDuplicateAndOutOfOrderFields. Protobuf permits both;
// a signed format cannot, because either one gives a single envelope more than
// one valid encoding and therefore more than one op_id.
func TestUnmarshalRejectsNonCanonicalOrder(t *testing.T) {
	e := signed(t, goldenEnvelope())
	good := e.Marshal()

	t.Run("duplicate field", func(t *testing.T) {
		var b []byte
		b = append(b, good[:34]...) // op_id
		b = append(b, good[:34]...) // op_id again
		b = append(b, good[34:]...)
		if _, err := Unmarshal(b); !errors.Is(err, ErrMalformed) {
			t.Fatalf("got %v, want ErrMalformed", err)
		}
	})

	t.Run("descending order", func(t *testing.T) {
		// signature (field 10) first, then the rest.
		var b []byte
		b = append(b, good[len(good)-66:]...)
		b = append(b, good[:len(good)-66]...)
		if _, err := Unmarshal(b); !errors.Is(err, ErrMalformed) {
			t.Fatalf("got %v, want ErrMalformed", err)
		}
	})
}

// handFrame builds a well-ordered frame from parts, so a test can put one
// illegal value in an otherwise structurally perfect envelope. Searching the
// encoder's own output for a byte pattern would not do: op_id is a hash and
// will eventually contain any two-byte sequence you look for.
func handFrame(schemaVer uint64, kind string) []byte {
	e := goldenEnvelope()
	var b []byte
	b = appendBytesField(b, fieldOpID, e.OpID[:])
	b = appendBytesField(b, fieldWorkspaceID, e.WorkspaceID[:])
	b = appendBytesField(b, fieldReplicaID, e.ReplicaID[:])
	b = appendVarintField(b, fieldSeq, e.Seq)
	b = appendVarintField(b, fieldHLC, uint64(e.HLC))
	b = appendVarintField(b, fieldSchemaVer, schemaVer)
	b = appendBytesField(b, fieldEpochID, e.EpochID[:])
	b = appendBytesField(b, fieldKind, []byte(kind))
	b = appendBytesField(b, fieldPayload, e.Payload)
	return appendBytesField(b, fieldSignature, e.Signature[:])
}

func schemaVerTooBig() []byte       { return handFrame(1<<33, "notes.update") }
func frameWithKind(k string) []byte { return handFrame(3, k) }

// ── kinds ───────────────────────────────────────────────────────────────────

func TestValidateKind(t *testing.T) {
	valid := []string{
		"notes.update", "notes.update.v2", "auth.grant", "policy.limits",
		"a.b", "note_body.set", "notes.set_title_2",
	}
	for _, k := range valid {
		if err := ValidateKind(k); err != nil {
			t.Errorf("ValidateKind(%q) = %v, want nil", k, err)
		}
	}

	invalid := []string{
		"", "notes", "Notes.update", "notes.Update", "notes..update",
		".update", "notes.", "notes update", "notes-update.set",
		"notes.update ", "1notes.update", "notes.2update", "笔记.更新",
		"notes.update\n", strings.Repeat("a", MaxKind) + ".b",
	}
	for _, k := range invalid {
		if err := ValidateKind(k); !errors.Is(err, ErrBadKind) {
			t.Errorf("ValidateKind(%q) = %v, want ErrBadKind", k, err)
		}
	}
}

func TestHeaderTopicAndModel(t *testing.T) {
	cases := []struct{ kind, model, topic string }{
		{"notes.update", "notes", "local:notes-changed"},
		{"notes.update.v2", "notes", "local:notes-changed"},
		{"auth.grant", "auth", "local:auth-changed"},
		{"bare", "bare", "local:bare-changed"},
	}
	for _, c := range cases {
		h := Header{Kind: c.kind}
		if got := h.Model(); got != c.model {
			t.Errorf("Model(%q) = %q, want %q", c.kind, got, c.model)
		}
		if got := h.Topic(); got != c.topic {
			t.Errorf("Topic(%q) = %q, want %q", c.kind, got, c.topic)
		}
	}
}

func TestHeaderCarriesEverythingButPayload(t *testing.T) {
	e := signed(t, goldenEnvelope())
	h := e.Header()
	if h.OpID != e.OpID || h.WorkspaceID != e.WorkspaceID || h.ReplicaID != e.ReplicaID ||
		h.Seq != e.Seq || h.HLC != e.HLC || h.SchemaVer != e.SchemaVer ||
		h.EpochID != e.EpochID || h.Kind != e.Kind {
		t.Fatal("Header dropped or reordered a field")
	}
}
