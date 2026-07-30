package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"testing"
)

// The codec is the surface a peer reaches before it has proved anything about
// itself, so what is tested here is mostly what it refuses.

func sample() []Message {
	return []Message{
		&Hello{
			WorkspaceID:     [32]byte{1},
			ReplicaID:       [32]byte{2},
			ChannelBinding:  []byte("binding"),
			Proof:           bytes.Repeat([]byte{3}, 64),
			MembershipCert:  []byte("cert"),
			ProtocolVersion: 1,
			ProtocolMin:     1,
			SchemaVersion:   7,
			SchemaMinRead:   3,
			SchemaHash:      bytes.Repeat([]byte{4}, 32),
			EpochID:         [32]byte{5},
			Heads: []Head{
				{ReplicaID: [32]byte{6}, ContiguousSeq: 12},
				{ReplicaID: [32]byte{7}, ContiguousSeq: 0},
			},
			Features:     []string{FeatureBlobs, FeatureZstd},
			MaxFrame:     1 << 20,
			ReplicaClass: ReplicaClassFull,
		},
		&HelloAck{
			Accepted:        true,
			Code:            0,
			Reason:          "",
			ProtocolVersion: 1,
			MaxFrame:        1 << 20,
			Features:        []string{FeatureZstd},
			SessionProof:    bytes.Repeat([]byte{19}, 64),
		},
		// A refusal carries no session proof, and must round-trip without
		// growing one: the accepted and refused shapes of this message differ,
		// and a decoder that invented an empty proof would make "unproven" and
		// "proved nothing" the same value.
		&HelloAck{Accepted: false, Code: 3, Reason: "schema hash mismatch"},
		&Want{
			Ranges: []Range{
				{ReplicaID: [32]byte{8}, FromSeq: 1, ToSeq: 10_000},
				{ReplicaID: [32]byte{8}, FromSeq: 10_001, ToSeq: 12_345},
			},
			OpIDs:   [][]byte{bytes.Repeat([]byte{9}, 32)},
			EpochID: [32]byte{10},
		},
		&Ops{Envelopes: [][]byte{[]byte("one"), []byte("two")}, More: true},
		&Ops{More: false},
		&Ack{Durable: []Head{{ReplicaID: [32]byte{11}, ContiguousSeq: 99}}},
		&BlobWant{Hash: [32]byte{12}, Offset: 1 << 20, Length: 256 << 10},
		&BlobChunk{Seq: 4, Data: []byte("chunk")},
		&Peers{Peers: []PeerHint{{
			ReplicaID:  [32]byte{13},
			EndpointID: [32]byte{14},
			Relay:      "https://relay.example",
			Direct:     []string{"10.0.0.1:443", "[::1]:443"},
		}}},
		&Status{Hint: HintHeadBumped, ReplicaID: [32]byte{15}, Seq: 42, EpochID: [32]byte{16}},
		&Status{
			Hint:    HintHeadsRequest,
			Heads:   []Head{{ReplicaID: [32]byte{17}, ContiguousSeq: 3}},
			EpochID: [32]byte{16},
		},
		&Bye{Code: 7, Reason: "replication paused"},
		&SnapshotWant{EpochID: [32]byte{18}, FromChunk: 5},
		&SnapshotChunk{EpochID: [32]byte{18}, ChunkNo: 5, Data: []byte("snap"), More: true},
	}
}

// Every message in the frozen vocabulary round-trips exactly. Round-tripping
// the ones nothing sends yet is the point of defining them now: a field that is
// never encoded is a field nobody notices is wrong until v0.5.0.
func TestEveryMessageRoundTrips(t *testing.T) {
	for _, m := range sample() {
		var buf bytes.Buffer
		if err := WriteFrame(&buf, Of(m), MaxFrame); err != nil {
			t.Fatalf("%T: write: %v", m, err)
		}
		got, err := ReadFrame(&buf, MaxFrame)
		if err != nil {
			t.Fatalf("%T: read: %v", m, err)
		}
		if !reflect.DeepEqual(got.Msg, m) {
			t.Errorf("%T did not survive a round trip:\n got %+v\nwant %+v", m, got.Msg, m)
		}
		if got.Msg.Field() != m.Field() {
			t.Errorf("%T decoded into frame field %d, want %d", m, got.Msg.Field(), m.Field())
		}
	}
}

// The frame oneof field numbers are frozen by DESIGN.md §8.1. A renumbering is
// a silent protocol break: two builds would each decode the other's frames as a
// different message.
func TestFrameFieldNumbersAreFrozen(t *testing.T) {
	want := map[int]string{
		1: "*wire.Hello", 2: "*wire.HelloAck", 3: "*wire.Want", 4: "*wire.Ops",
		5: "*wire.Ack", 6: "*wire.BlobWant", 7: "*wire.BlobChunk", 8: "*wire.Peers",
		9: "*wire.Status", 10: "*wire.Bye", 11: "*wire.SnapshotWant",
		12: "*wire.SnapshotChunk",
	}
	for field, name := range want {
		m, err := decodeBody(field, nil)
		if err != nil {
			t.Fatalf("field %d does not decode: %v", field, err)
		}
		if got := reflect.TypeOf(m).String(); got != name {
			t.Errorf("field %d decodes to %s, want %s", field, got, name)
		}
		if m.Field() != field {
			t.Errorf("%s reports field %d, want %d", name, m.Field(), field)
		}
	}
}

// A declared length above the limit must be refused before any buffer is
// allocated: a peer that has proved nothing about itself must not be able to
// name a number that becomes an allocation.
func TestReadFrameRefusesAnOversizeDeclaration(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], 5<<20)
	// Only the header is present. If the decoder allocated first and read
	// after, this would hang or panic rather than returning.
	_, err := ReadFrame(bytes.NewReader(hdr[:]), MaxFrame)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

// The write side refuses too, so an oversize frame is a local error the caller
// can report against the message it was about to send rather than a connection
// the peer resets for reasons we then have to reconstruct.
func TestWriteFrameRefusesAnOversizeMessage(t *testing.T) {
	big := &Ops{Envelopes: [][]byte{bytes.Repeat([]byte{0}, 2048)}}
	var buf bytes.Buffer
	err := WriteFrame(&buf, Of(big), 1024)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if buf.Len() != 0 {
		t.Error("a refused frame must not put bytes on the wire")
	}
}

func TestReadFrameRefusesAZeroLengthFrame(t *testing.T) {
	var hdr [4]byte
	_, err := ReadFrame(bytes.NewReader(hdr[:]), MaxFrame)
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

func TestReadFrameReportsATruncatedStreamAsEOF(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, Of(&Bye{Reason: "bye"}), MaxFrame); err != nil {
		t.Fatal(err)
	}
	truncated := buf.Bytes()[:buf.Len()-2]
	_, err := ReadFrame(bytes.NewReader(truncated), MaxFrame)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
	}
}

// A field number this build does not know is skipped, not refused. That is the
// difference between wire and oplog: an envelope's unknown field is bytes the
// signature did not cover, while a frame's is a peer running a later protocol
// version, and refusing it would make every additive change a flag day.
func TestUnknownFieldsInsideAMessageAreSkipped(t *testing.T) {
	body := (&Bye{Code: 4, Reason: "revoked"}).Marshal()

	var e enc
	e.varint(31, 12345)             // a varint field from the future
	e.bytes(32, []byte("whatever")) // a length-delimited one
	body = append(body, e.b...)

	var frame enc
	frame.sub(FieldBye, body)

	got, err := UnmarshalFrame(frame.b)
	if err != nil {
		t.Fatalf("unknown fields must be skipped: %v", err)
	}
	bye, ok := got.Msg.(*Bye)
	if !ok {
		t.Fatalf("decoded %T, want *Bye", got.Msg)
	}
	if bye.Code != 4 || bye.Reason != "revoked" {
		t.Errorf("known fields were lost: %+v", bye)
	}
}

// A whole message type from the future is ignorable rather than fatal, and says
// so with its own error so a session can tell it from a protocol violation.
func TestAnUnknownMessageTypeIsReportedSeparately(t *testing.T) {
	var e enc
	e.sub(20, []byte("a message from a later protocol version"))
	if _, err := UnmarshalFrame(e.b); !errors.Is(err, ErrUnknownMessage) {
		t.Fatalf("err = %v, want ErrUnknownMessage", err)
	}
}

// Protobuf would let the last member of a oneof win. A protocol where one frame
// can mean two things is a protocol whose logs cannot be read back.
func TestAFrameWithTwoMessagesIsRefused(t *testing.T) {
	var e enc
	e.sub(FieldBye, (&Bye{}).Marshal())
	e.sub(FieldAck, (&Ack{}).Marshal())
	if _, err := UnmarshalFrame(e.b); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

// A hostile length inside a message must be checked against what is actually
// left before any slicing.
func TestALengthThatOverrunsTheBufferIsRefused(t *testing.T) {
	var e enc
	e.tag(2, wireBytes)
	e.b = appendVarint(e.b, 1<<30)
	e.b = append(e.b, 'x')

	var frame enc
	frame.sub(FieldBye, e.b)
	if _, err := UnmarshalFrame(frame.b); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

func TestAnIdentifierMustBeExactlyThirtyTwoBytes(t *testing.T) {
	var e enc
	e.bytes(1, []byte("short")) // Head.replica_id
	e.varint(2, 5)

	var frame enc
	var ack enc
	ack.sub(1, e.b)
	frame.sub(FieldAck, ack.b)

	if _, err := UnmarshalFrame(frame.b); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed — a short identifier names a key nobody holds", err)
	}
}

// Groups were removed from proto3, so a group tag is not a newer peer being
// additive: it is bytes whose length cannot be computed, and skipping a length
// we cannot compute is how a decoder loses framing.
func TestAGroupWireTypeIsRefused(t *testing.T) {
	var e enc
	e.tag(9, 3)

	var frame enc
	frame.sub(FieldBye, e.b)
	if _, err := UnmarshalFrame(frame.b); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

func TestFramesAreSelfDelimitingOnAStream(t *testing.T) {
	msgs := sample()
	var buf bytes.Buffer
	for _, m := range msgs {
		if err := WriteFrame(&buf, Of(m), MaxFrame); err != nil {
			t.Fatal(err)
		}
	}
	for i, m := range msgs {
		got, err := ReadFrame(&buf, MaxFrame)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if !reflect.DeepEqual(got.Msg, m) {
			t.Fatalf("frame %d decoded as %+v, want %+v", i, got.Msg, m)
		}
	}
	if buf.Len() != 0 {
		t.Errorf("%d bytes left over after reading every frame", buf.Len())
	}
}

// The decoder is the part a fuzzer will reach first at v0.1-d. Until the corpus
// exists, this at least establishes that no input panics.
func TestDecodingArbitraryBytesNeverPanics(t *testing.T) {
	seeds := [][]byte{
		nil,
		{0},
		{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		{0x08},
		{0x0a, 0x7f},
		bytes.Repeat([]byte{0x80}, 64),
	}
	for _, s := range seeds {
		if _, err := UnmarshalFrame(s); err == nil {
			t.Errorf("%x decoded into a frame", s)
		}
	}
}

// The negotiable feature strings and the replica class are frozen at v0.1.0.
//
// They are spelled out here as literals rather than compared to the constants,
// because a test that references the constant would still pass if somebody
// changed the constant's value — and the value is what goes in the HELLO frame.
// A peer that advertises "blob" where its counterpart expects "blobs" simply
// never negotiates the feature, silently, on one side only.
func TestFrozenFeatureStrings(t *testing.T) {
	for name, pair := range map[string][2]string{
		"FeatureBlobs":      {FeatureBlobs, "blobs"},
		"FeatureSnapshots":  {FeatureSnapshots, "snapshots"},
		"FeatureZstd":       {FeatureZstd, "zstd"},
		"FeatureBlobMirror": {FeatureBlobMirror, "blob-mirror"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q — this string is negotiated with peers already "+
				"in the field", name, pair[0], pair[1])
		}
	}
	if ReplicaClassFull != "full" {
		t.Errorf("ReplicaClassFull = %q, want %q", ReplicaClassFull, "full")
	}
	if len(Features) != 4 {
		t.Errorf("Features has %d entries, the frozen set has 4. A new feature string is "+
			"safe to add — the intersection simply grows (DESIGN.md §10.1) — but it has to "+
			"be a decision, with an absence behaviour defined before it ships.", len(Features))
	}
	seen := map[string]bool{}
	for _, f := range Features {
		if seen[f] {
			t.Errorf("Features lists %q twice", f)
		}
		seen[f] = true
	}
}
