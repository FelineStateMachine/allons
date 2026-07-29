package oplog

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// This file is the justification for wire.go existing at all.
//
// Hand-writing the encoder buys a signature contract that no dependency can
// change underneath us (see the header comment in wire.go). The price of that
// choice is the obligation to prove the output is still ordinary protobuf that
// a third party — a Rust peer, a debugging script, a future reimplementation —
// can decode with a stock library and a copy of DESIGN.md §7.1's .proto block.
// So the reference implementation is built here from a descriptor and compared
// byte for byte.
//
// google.golang.org/protobuf is a TEST-ONLY dependency and must stay one. It
// appears nowhere in the non-test build, which is the whole point: production
// bytes come from wire.go, and this file checks them against the reference
// rather than trusting it.
//
// The descriptor is proto2 with every field `optional`. proto3's default
// marshaller drops fields equal to their zero value, and our encoder never
// does (that divergence is exactly what the rule in wire.go exists to prevent),
// so proto2 explicit presence is what makes the two comparable. Any decoder
// reading DESIGN.md §7.1's proto3 definition still parses these bytes: presence
// is an encoder-side concept, and the tags and payloads are identical.

func envelopeDescriptor(t *testing.T) protoreflect.MessageDescriptor {
	t.Helper()

	field := func(num int32, name string, typ descriptorpb.FieldDescriptorProto_Type) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name:   proto.String(name),
			Number: proto.Int32(num),
			Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:   typ.Enum(),
		}
	}

	fdp := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("envelope_reference.proto"),
		Package: proto.String("allons.oplog.reference"),
		Syntax:  proto.String("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("Envelope"),
			Field: []*descriptorpb.FieldDescriptorProto{
				field(fieldOpID, "op_id", descriptorpb.FieldDescriptorProto_TYPE_BYTES),
				field(fieldWorkspaceID, "workspace_id", descriptorpb.FieldDescriptorProto_TYPE_BYTES),
				field(fieldReplicaID, "replica_id", descriptorpb.FieldDescriptorProto_TYPE_BYTES),
				field(fieldSeq, "seq", descriptorpb.FieldDescriptorProto_TYPE_UINT64),
				field(fieldHLC, "hlc", descriptorpb.FieldDescriptorProto_TYPE_UINT64),
				field(fieldSchemaVer, "schema_ver", descriptorpb.FieldDescriptorProto_TYPE_UINT32),
				field(fieldEpochID, "epoch_id", descriptorpb.FieldDescriptorProto_TYPE_BYTES),
				field(fieldKind, "kind", descriptorpb.FieldDescriptorProto_TYPE_STRING),
				field(fieldPayload, "payload", descriptorpb.FieldDescriptorProto_TYPE_BYTES),
				field(fieldSignature, "signature", descriptorpb.FieldDescriptorProto_TYPE_BYTES),
			},
		}},
	}

	fd, err := protodesc.NewFile(fdp, nil)
	if err != nil {
		t.Fatalf("build file descriptor: %v", err)
	}
	md := fd.Messages().ByName("Envelope")
	if md == nil {
		t.Fatal("Envelope not found in the reference descriptor")
	}
	return md
}

// referenceMarshal encodes e with google.golang.org/protobuf. include decides
// which field numbers are present, so the same function produces both the full
// frame and the canonical body.
func referenceMarshal(t *testing.T, md protoreflect.MessageDescriptor, e Envelope, include func(int) bool) []byte {
	t.Helper()

	m := dynamicpb.NewMessage(md)
	set := func(num int, v protoreflect.Value) {
		if !include(num) {
			return
		}
		fd := md.Fields().ByNumber(protoreflect.FieldNumber(num))
		if fd == nil {
			t.Fatalf("reference descriptor has no field %d", num)
		}
		m.Set(fd, v)
	}

	// A nil payload and an empty payload must encode identically; passing the
	// slice through a copy makes that explicit rather than accidental.
	payload := append([]byte(nil), e.Payload...)
	if payload == nil {
		payload = []byte{}
	}

	set(fieldOpID, protoreflect.ValueOfBytes(e.OpID[:]))
	set(fieldWorkspaceID, protoreflect.ValueOfBytes(e.WorkspaceID[:]))
	set(fieldReplicaID, protoreflect.ValueOfBytes(e.ReplicaID[:]))
	set(fieldSeq, protoreflect.ValueOfUint64(e.Seq))
	set(fieldHLC, protoreflect.ValueOfUint64(uint64(e.HLC)))
	set(fieldSchemaVer, protoreflect.ValueOfUint32(e.SchemaVer))
	set(fieldEpochID, protoreflect.ValueOfBytes(e.EpochID[:]))
	set(fieldKind, protoreflect.ValueOfString(e.Kind))
	set(fieldPayload, protoreflect.ValueOfBytes(payload))
	set(fieldSignature, protoreflect.ValueOfBytes(e.Signature[:]))

	// Deterministic gives field-number ordering for a dynamic message. We rely
	// on that here, in a test, where a library change shows up as a red build.
	// Production must never rely on it — that is the argument in wire.go.
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		t.Fatalf("reference marshal: %v", err)
	}
	return b
}

func compatCases(t *testing.T) []struct {
	name string
	env  Envelope
} {
	t.Helper()

	big := make([]byte, MaxPayload)
	for i := range big {
		big[i] = byte(i*7 + 3)
	}

	return []struct {
		name string
		env  Envelope
	}{
		{"golden", goldenEnvelope()},
		{"signed", signed(t, goldenEnvelope())},
		{"zero value", Envelope{}},
		{"empty payload", func() Envelope { e := goldenEnvelope(); e.Payload = nil; return e }()},
		{"maximum seq", func() Envelope { e := goldenEnvelope(); e.Seq = ^uint64(0); return e }()},
		{"maximum hlc and schema_ver", func() Envelope {
			e := goldenEnvelope()
			e.HLC = HLC(^uint64(0))
			e.SchemaVer = ^uint32(0)
			return e
		}()},
		{"multibyte kind", func() Envelope { e := goldenEnvelope(); e.Kind = "заметки.обновить"; return e }()},
		{"astral-plane kind", func() Envelope { e := goldenEnvelope(); e.Kind = "nôtes.upd\U0001F600te"; return e }()},
		{"payload with embedded zeros", func() Envelope {
			e := goldenEnvelope()
			e.Payload = []byte{0x00, 0xff, 0x00, 0x80, 0x7f, 0x00}
			return e
		}()},
		{"256 KiB payload", func() Envelope { e := goldenEnvelope(); e.Payload = big; return e }()},
		{"empty kind", func() Envelope { e := goldenEnvelope(); e.Kind = ""; return e }()},
	}
}

func TestMarshalMatchesProtobuf(t *testing.T) {
	md := envelopeDescriptor(t)
	all := func(int) bool { return true }

	for _, tc := range compatCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			want := referenceMarshal(t, md, tc.env, all)
			if got := tc.env.Marshal(); !bytes.Equal(got, want) {
				t.Fatalf("Marshal differs from protobuf\n got %x\nwant %x", got, want)
			}
		})
	}
}

func TestCanonicalBodyMatchesProtobuf(t *testing.T) {
	md := envelopeDescriptor(t)
	body := func(n int) bool { return n != fieldOpID && n != fieldSignature }

	for _, tc := range compatCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			want := referenceMarshal(t, md, tc.env, body)
			if got := tc.env.CanonicalBody(); !bytes.Equal(got, want) {
				t.Fatalf("CanonicalBody differs from protobuf\n got %x\nwant %x", got, want)
			}
		})
	}
}

// TestProtobufReadsOurFrames is the other direction: a stock decoder that has
// never seen wire.go must recover every field. This is what a peer written in
// another language actually does.
func TestProtobufReadsOurFrames(t *testing.T) {
	md := envelopeDescriptor(t)

	for _, tc := range compatCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			m := dynamicpb.NewMessage(md)
			if err := proto.Unmarshal(tc.env.Marshal(), m); err != nil {
				t.Fatalf("protobuf could not read our frame: %v", err)
			}
			get := func(num int) protoreflect.Value {
				return m.Get(md.Fields().ByNumber(protoreflect.FieldNumber(num)))
			}
			if !bytes.Equal(get(fieldOpID).Bytes(), tc.env.OpID[:]) {
				t.Error("op_id")
			}
			if !bytes.Equal(get(fieldWorkspaceID).Bytes(), tc.env.WorkspaceID[:]) {
				t.Error("workspace_id")
			}
			if !bytes.Equal(get(fieldReplicaID).Bytes(), tc.env.ReplicaID[:]) {
				t.Error("replica_id")
			}
			if get(fieldSeq).Uint() != tc.env.Seq {
				t.Error("seq")
			}
			if get(fieldHLC).Uint() != uint64(tc.env.HLC) {
				t.Error("hlc")
			}
			if uint32(get(fieldSchemaVer).Uint()) != tc.env.SchemaVer {
				t.Error("schema_ver")
			}
			if !bytes.Equal(get(fieldEpochID).Bytes(), tc.env.EpochID[:]) {
				t.Error("epoch_id")
			}
			if get(fieldKind).String() != tc.env.Kind {
				t.Error("kind")
			}
			if !bytes.Equal(get(fieldPayload).Bytes(), tc.env.Payload) {
				t.Error("payload")
			}
			if !bytes.Equal(get(fieldSignature).Bytes(), tc.env.Signature[:]) {
				t.Error("signature")
			}
			if len(m.GetUnknown()) != 0 {
				t.Errorf("frame carried %d unknown bytes", len(m.GetUnknown()))
			}
		})
	}
}

// TestWeReadProtobufFrames closes the loop: bytes produced by the reference
// implementation must be accepted by our decoder. If they were not, "hand-write
// the encoder" would have quietly become "invent a private format".
func TestWeReadProtobufFrames(t *testing.T) {
	md := envelopeDescriptor(t)
	all := func(int) bool { return true }

	for _, tc := range compatCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			got, err := UnmarshalLimit(referenceMarshal(t, md, tc.env, all), MaxPayload)
			if err != nil {
				t.Fatalf("could not read a protobuf-produced frame: %v", err)
			}
			want := tc.env
			if want.Payload == nil {
				want.Payload = []byte{}
			}
			if !equalEnvelopes(got, want) {
				t.Fatal("decoded envelope differs from the original")
			}
		})
	}
}
