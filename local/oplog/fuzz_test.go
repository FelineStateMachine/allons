package oplog

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"testing"
)

// fuzzSeeds are the shapes worth starting from: a complete valid frame, a
// frame with nothing in it, and the near-misses that exercise each rejection
// path. The committed corpus in testdata/fuzz holds the same set, so `go test`
// runs them on every build even without -fuzz.
func fuzzSeeds() [][]byte {
	e := goldenEnvelope()
	e.ReplicaID = ReplicaID{}
	if err := e.Sign(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))); err != nil {
		panic(err)
	}
	good := e.Marshal()

	return [][]byte{
		good,
		goldenEnvelope().Marshal(),
		Envelope{}.Marshal(),
		nil,
		{},
		{0x0a},
		{0x0a, 0x00},
		{0x00, 0x00},
		{0x08, 0x01},
		{0x22, 0x00},
		{0x0a, 0x80, 0x00},
		{0x0a, 0x7f, 0x01, 0x02},
		{0x5a, 0x00},
		{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		append(append([]byte{}, good...), 0x00),
		good[:len(good)-1],
		good[:34],
	}
}

// FuzzEnvelopeUnmarshal asserts the two properties DESIGN.md §13.4 requires of
// every decoder on the untrusted path: no panic, and no allocation that a
// remote peer can choose the size of.
//
// The allocation check is stated in the honest form. Unmarshal makes exactly
// two variable-size allocations — the payload copy and the kind string — and
// both are sub-slices of the input, so bounding them by len(in) is the property
// rather than a proxy for it. A decoder that trusted a declared length would
// fail this on a three-byte input claiming a gigabyte.
func FuzzEnvelopeUnmarshal(f *testing.F) {
	for _, s := range fuzzSeeds() {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		e, err := Unmarshal(in)
		if err != nil {
			// Every rejection is one of the package's own sentinels. An
			// unclassified error would mean some path escaped the vocabulary
			// callers match on (DESIGN.md §3.4 maps these to statuses).
			if !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrPayloadTooBig) && !errors.Is(err, ErrBadKind) {
				t.Fatalf("unclassified decode error: %v", err)
			}
			return
		}

		if len(e.Payload)+len(e.Kind) > len(in) {
			t.Fatalf("decoded %d payload + %d kind bytes from a %d byte input",
				len(e.Payload), len(e.Kind), len(in))
		}
		if len(e.Payload) > MaxPayload {
			t.Fatalf("payload limit not enforced: %d bytes", len(e.Payload))
		}

		// Verify, Topic, and ValidateKind all run on unauthenticated bytes in
		// the real pipeline (DESIGN.md §7.4 step 3 precedes everything else),
		// so each must be total on anything that decodes. Their return values
		// are uninteresting here; not crashing is the assertion.
		_ = e.Verify()
		_ = e.Header().Topic()
		_ = ValidateKind(e.Kind)
	})
}

// FuzzCanonicalBody asserts Marshal ∘ Unmarshal is the identity on every input
// that decodes at all.
//
// This is the property that makes it safe to store the frame and re-derive
// op_id from it later, and it is only true because the decoder refuses
// non-canonical encodings — duplicate fields, descending field order,
// non-minimal varints, short fixed-width fields. Each of those would give one
// envelope a second byte representation, and a second representation is a
// second op_id for the same operation.
func FuzzCanonicalBody(f *testing.F) {
	for _, s := range fuzzSeeds() {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		e, err := Unmarshal(in)
		if err != nil {
			return
		}

		out := e.Marshal()
		if !bytes.Equal(out, in) {
			t.Fatalf("Marshal(Unmarshal(b)) != b\n got %x\nwant %x", out, in)
		}

		again, err := Unmarshal(out)
		if err != nil {
			t.Fatalf("re-decoding our own output failed: %v", err)
		}
		if !equalEnvelopes(again, e) {
			t.Fatal("second decode differs from the first")
		}

		// The canonical body is a prefix-free slice of the frame: it is the
		// frame minus field 1 and field 10, both of which are fixed width.
		body := e.CanonicalBody()
		if want := len(in) - 34 - 66; len(body) != want {
			t.Fatalf("canonical body is %d bytes, want %d", len(body), want)
		}
		if !bytes.Equal(body, in[34:len(in)-66]) {
			t.Fatal("canonical body is not the frame minus fields 1 and 10")
		}
		if e.ComputeOpID() != e.ComputeOpID() {
			t.Fatal("op_id is not a function of the envelope")
		}
	})
}

// FuzzKind keeps ValidateKind total: it is called on peer-supplied strings and
// must never panic, and every accepted kind must have a usable topic.
func FuzzKind(f *testing.F) {
	for _, k := range []string{"notes.update", "", ".", "a.b", "笔记.更新", "auth.grant.v2", "A.b"} {
		f.Add(k)
	}
	f.Fuzz(func(t *testing.T, kind string) {
		h := Header{Kind: kind}
		if err := ValidateKind(kind); err != nil {
			return
		}
		if h.Model() == "" {
			t.Fatalf("kind %q validated but has an empty model", kind)
		}
		if h.Topic() != "local:"+h.Model()+"-changed" {
			t.Fatalf("kind %q: topic and model disagree", kind)
		}
	})
}
