// Package wire owns the replication protocol's messages and their framing: the
// exact bytes two replicas exchange to agree on what each of them holds.
//
// Everything here is a wire contract (DESIGN.md §8.1). The frame oneof field
// numbers, every message's field numbers, and the length-prefix format are
// frozen at v0.1.0. A field added after that freeze is what strands a workspace
// created before it, so the whole message set is defined now — blob transfer,
// snapshots, and peer gossip included — even though only the session messages
// are sent at v0.0.4.
//
// The package imports stdlib and nothing else. DESIGN.md §2 puts `wire`
// alongside `crdt` and `oplog` at the bottom of the graph: it must not reach
// `store`, `sync`, or `transport`, which is what lets the codec be fuzzed in
// isolation and lets a transport implementation depend on it without dragging
// the engine along.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ErrUnknownMessage means a frame carried a oneof member this build does not
// know. It is distinct from ErrMalformed because the two deserve opposite
// responses: malformed is a protocol violation and earns a strike
// (DESIGN.md §8.4), while an unknown member is a peer running a later protocol
// version and is simply ignored. Treating the second as the first would make
// every additive protocol change eject the peers that adopted it first.
var ErrUnknownMessage = errors.New("wire: unknown message type")

// Protocol constants, frozen at v0.1.0.
const (
	// Version is the protocol version this build speaks (DESIGN.md §10.1).
	Version uint32 = 1

	// VersionMin is the oldest protocol version this build will talk to. A
	// peer below it is closed with UpgradeRequiredRemote rather than being
	// half-supported, because a session that half-works is a session that
	// diverges silently.
	VersionMin uint32 = 1

	// MaxFrame is the default frame ceiling (DESIGN.md §8.1). The session uses
	// min(local, remote) after HELLO.
	MaxFrame = 1 << 20

	// MaxBlobChunkFrame is the ceiling for a frame carrying a blob chunk:
	// 256 KiB of payload plus room for the header (DESIGN.md §8.1).
	MaxBlobChunkFrame = 256<<10 + 4<<10

	// MaxOpsPerFrame is the most envelopes one Ops frame carries: DESIGN.md
	// §8.1's "≤ 256 per batch".
	//
	// **This is a wire limit and it cannot move.** It is frozen vocabulary: a
	// receiver rejects a frame that exceeds it, so a build that raised the
	// number would send frames every shipped peer refuses.
	//
	// It is deliberately *not* named MaxOpsPerBatch, and the name is the whole
	// point. DESIGN.md §16.1 has a `Limits.MaxOpsPerBatch` too, and it is a
	// different limit that happens to share this number: that one is how many
	// operations one *apply transaction* covers, fixed by measurement
	// (docs/gate-a.md §4.1 measures 64 as both 16% faster and a quarter of the
	// write-lock hold) and free to change on any build. One constant serving
	// both would tie a storage tuning decision to a frozen protocol constant,
	// which is exactly why gate-a §7 declined to lower the number until the two
	// were separated. A sender's frame budget and a receiver's transaction size
	// are not the same decision.
	//
	// The receiver-side batch this package's consumer uses is
	// `sync.Options.MaxApplyBatch`.
	MaxOpsPerFrame = 256

	// ReplicaClassFull is the only legal replica_class in v1
	// (DESIGN.md §8.1).
	ReplicaClassFull = "full"

	// DomainHello prefixes the HELLO proof's signing input, so a signature
	// produced for a handshake can never be replayed as a signature over an
	// operation, an invitation, or a snapshot manifest (DESIGN.md §8.1).
	DomainHello = "allons.hello.v1"

	// DomainBinding prefixes the channel-binding hash.
	DomainBinding = "allons.binding.v1"

	// DomainSession prefixes the session proof carried by HELLO_ACK, which
	// covers *both* sides' channel bindings and therefore both nonces
	// (DESIGN.md §8.1). It is domain-separated from DomainHello because the two
	// signatures cover different things and a verifier that accepted either
	// where it wanted the other would accept a one-sided proof as a mutual one.
	DomainSession = "allons.session.v1"

	// NonceSize is the length of the HELLO channel-binding nonce
	// (DESIGN.md §8.1). Thirty-two bytes because the nonce's only job is to be
	// unguessable and never repeat, and a birthday collision at 2^128 is not a
	// failure mode anybody has to reason about.
	NonceSize = 32
)

// Feature names negotiated in HELLO. Features are strictly additive and each
// has a defined absence behaviour (DESIGN.md §10.1).
const (
	// FeatureBlobs is attachment transfer (§8.5). Absent: attachment
	// references replicate, bytes do not.
	FeatureBlobs = "blobs"
	// FeatureSnapshots is snapshot transfer (§12.3). Absent: fall back to
	// full-log catch-up, or refuse if the peer is below the epoch floor.
	FeatureSnapshots = "snapshots"
	// FeatureZstd is frame compression. Absent: send uncompressed. Off by
	// default in v1 — a decompressor fed by an unauthenticated peer is a
	// resource-exhaustion surface that needs the bounds in §8.4 first, and this
	// build has no decompressor at all, so `sync.New` refuses to advertise it:
	// negotiating a capability we cannot honour is the one thing §10.1's
	// additive-features rule does not survive.
	FeatureZstd = "zstd"
	// FeatureBlobMirror advertises that this replica stores blobs over
	// EagerBlobMax on behalf of the workspace (§8.5), which is what makes a
	// headless mirror worth dialing. Absent: large blobs are fetched lazily
	// from whoever has them.
	FeatureBlobMirror = "blob-mirror"
)

// Features is every feature string this build knows, whether or not it
// advertises them. It is the frozen set: a peer that offers something not on
// this list is offering a feature from a later version, which HELLO ignores
// rather than refuses, because features are strictly additive (§10.1).
//
// These strings are frozen at v0.1.0 along with the rest of the wire
// vocabulary; `local/vocabulary.go` explains what that costs to change.
var Features = []string{
	FeatureBlobs,
	FeatureSnapshots,
	FeatureZstd,
	FeatureBlobMirror,
}

// lengthPrefix is the u32be that precedes every frame (DESIGN.md §8.1). Big
// endian because it is what every framing format on the wire uses and a reader
// hexdumping a stream should be able to read the number.
const lengthPrefix = 4

// Frame is the protocol's envelope: exactly one message, tagged by the field
// number it occupies in the oneof (DESIGN.md §8.1).
type Frame struct {
	// Msg is the carried message. It is never nil in a Frame that came from
	// UnmarshalFrame.
	Msg Message
}

// Marshal encodes the frame body, without the length prefix.
func (f Frame) Marshal() []byte {
	if f.Msg == nil {
		return nil
	}
	var e enc
	e.sub(f.Msg.Field(), f.Msg.Marshal())
	return e.b
}

// UnmarshalFrame decodes a frame body.
//
// Members this build does not know are skipped, and a frame that contained only
// such members is ErrUnknownMessage — see that error for why the two are worth
// telling apart. A frame carrying two known members is ErrMalformed: protobuf
// would let the last one win, and a protocol where one frame can mean two
// things is a protocol whose logs cannot be read back.
func UnmarshalFrame(b []byte) (Frame, error) {
	var f Frame
	d := &dec{b: b}
	seenUnknown := false

	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return Frame{}, err
		}
		if w != wireBytes {
			return Frame{}, fmt.Errorf("%w: frame field %d has wire type %d, want %d",
				ErrMalformed, num, w, wireBytes)
		}
		body, err := d.slice()
		if err != nil {
			return Frame{}, err
		}
		if num < FieldHello || num > FieldSnapshotChunk {
			seenUnknown = true
			continue
		}
		if f.Msg != nil {
			return Frame{}, fmt.Errorf("%w: frame carries both field %d and field %d",
				ErrMalformed, f.Msg.Field(), num)
		}
		msg, err := decodeBody(num, body)
		if err != nil {
			return Frame{}, err
		}
		f.Msg = msg
	}

	if f.Msg == nil {
		if seenUnknown {
			return Frame{}, ErrUnknownMessage
		}
		return Frame{}, fmt.Errorf("%w: frame carries no message", ErrMalformed)
	}
	return f, nil
}

// WriteFrame writes one length-prefixed frame.
//
// The limit is checked before the write rather than after, so an oversize frame
// is a local error the caller can report against the message it was about to
// send — not a connection the peer resets for reasons we would then have to
// reconstruct from a close code.
func WriteFrame(w io.Writer, f Frame, max int) error {
	if f.Msg == nil {
		return fmt.Errorf("%w: frame carries no message", ErrMalformed)
	}
	if max <= 0 {
		max = MaxFrame
	}
	body := f.Marshal()
	if len(body) > max {
		return fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, len(body), max)
	}

	buf := make([]byte, lengthPrefix+len(body))
	binary.BigEndian.PutUint32(buf[:lengthPrefix], uint32(len(body)))
	copy(buf[lengthPrefix:], body)

	// One Write for prefix and body together. Two writes would let a peer
	// observe a length with no frame behind it, which on a stream that is
	// then closed is indistinguishable from a truncation attack.
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one length-prefixed frame.
//
// The declared length is checked against max *before* any buffer is allocated.
// That ordering is the whole point: a peer that has not yet proved anything
// about itself must not be able to name a number that becomes an allocation.
func ReadFrame(r io.Reader, max int) (Frame, error) {
	if max <= 0 {
		max = MaxFrame
	}
	var hdr [lengthPrefix]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if uint64(n) > uint64(max) {
		return Frame{}, fmt.Errorf("%w: peer declared %d bytes, limit %d", ErrTooLarge, n, max)
	}
	if n == 0 {
		return Frame{}, fmt.Errorf("%w: zero-length frame", ErrMalformed)
	}

	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return Frame{}, err
	}
	return UnmarshalFrame(body)
}

// Of wraps a message in a frame. It reads better at a call site than a struct
// literal and gives the compiler one place to reject a non-message.
func Of(m Message) Frame { return Frame{Msg: m} }
