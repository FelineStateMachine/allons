package wire

import "fmt"

// The message set from DESIGN.md §8.1, in full.
//
// Every message is defined here, including the ones nothing sends yet — blob
// and snapshot transfer land at v0.5.0, peer gossip at v0.2.0. Defining them
// now is not speculation, it is the one thing ROADMAP asks of this milestone:
// the wire vocabulary freezes at v0.1.0, and a field added afterwards is what
// strands a workspace created before it. The cost of an unused message is
// twenty lines; the cost of a late field is a mesh that cannot agree.
//
// Field numbers are frozen. They are versioned by protocol version and never by
// schema version (DESIGN.md §10.2), which is what lets a peer that cannot
// interpret an operation still receive, verify, and forward it.

// Frame oneof field numbers, from DESIGN.md §8.1. These are the only twelve.
const (
	FieldHello         = 1
	FieldHelloAck      = 2
	FieldWant          = 3
	FieldOps           = 4
	FieldAck           = 5
	FieldBlobWant      = 6
	FieldBlobChunk     = 7
	FieldPeers         = 8
	FieldStatus        = 9
	FieldBye           = 10
	FieldSnapshotWant  = 11
	FieldSnapshotChunk = 12
)

// Message is one of the twelve payloads a Frame can carry.
//
// The interface is closed by an unexported method on purpose. The set of
// messages is the protocol, and a package outside this one that could add to it
// would be defining protocol nobody else can decode.
type Message interface {
	// Field is the Frame oneof field number this message occupies.
	Field() int
	// Marshal returns the message body, without the Frame wrapper or the
	// length prefix.
	Marshal() []byte

	isMessage()
}

// ── Head ────────────────────────────────────────────────────────────────────

// Head is how much of one replica's sequence a peer holds contiguously
// (DESIGN.md §8.1). It is the unit both HELLO and ACK are built from.
//
// Contiguous, not maximum, is the value on the wire: a peer that received
// seq 1, 2 and 4 can only promise 2, because promising 4 would let the sender
// believe 3 had landed. The frontier is local bookkeeping for the UI's "3 of
// 200 operations behind" (DESIGN.md §8.3) and is deliberately not exchanged.
type Head struct {
	// ReplicaID is the authoring replica, field 1.
	ReplicaID [32]byte
	// ContiguousSeq is the highest gapless sequence number held, field 2.
	ContiguousSeq uint64
}

func (h Head) marshal() []byte {
	var e enc
	e.bytes(1, h.ReplicaID[:])
	e.varint(2, h.ContiguousSeq)
	return e.b
}

func decodeHead(b []byte) (Head, error) {
	var h Head
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return Head{}, err
		}
		switch {
		case num == 1 && w == wireBytes:
			err = d.key32(1, &h.ReplicaID)
		case num == 2 && w == wireVarint:
			h.ContiguousSeq, err = d.varint()
		default:
			err = d.skip(w)
		}
		if err != nil {
			return Head{}, err
		}
	}
	return h, nil
}

// ── Range ───────────────────────────────────────────────────────────────────

// Range names a contiguous run of one replica's operations, inclusive at both
// ends (DESIGN.md §8.1).
//
// Ranges are why sequences must be gapless: a peer that has been offline for a
// month describes everything it is missing in a few dozen bytes, where a set
// digest would need a round trip and a reconciliation algorithm
// (DESIGN.md §19.2).
type Range struct {
	// ReplicaID is the authoring replica, field 1.
	ReplicaID [32]byte
	// FromSeq is the first sequence number wanted, field 2.
	FromSeq uint64
	// ToSeq is the last sequence number wanted, field 3.
	ToSeq uint64
}

func (r Range) marshal() []byte {
	var e enc
	e.bytes(1, r.ReplicaID[:])
	e.varint(2, r.FromSeq)
	e.varint(3, r.ToSeq)
	return e.b
}

func decodeRange(b []byte) (Range, error) {
	var r Range
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return Range{}, err
		}
		switch {
		case num == 1 && w == wireBytes:
			err = d.key32(1, &r.ReplicaID)
		case num == 2 && w == wireVarint:
			r.FromSeq, err = d.varint()
		case num == 3 && w == wireVarint:
			r.ToSeq, err = d.varint()
		default:
			err = d.skip(w)
		}
		if err != nil {
			return Range{}, err
		}
	}
	return r, nil
}

// ── Hello ───────────────────────────────────────────────────────────────────

// Hello opens a session. Both sides send it simultaneously, so the handshake
// costs no round trip (DESIGN.md §8.3).
//
// It carries three independent negotiations at once — identity (Proof over
// ChannelBinding, MembershipCert), protocol version (§10.1), and schema version
// (§10.2) — because each of the three has a different failure behaviour and
// collapsing them into one "compatible" bit is how a peer ends up being told to
// upgrade when the real problem was a revoked capability.
type Hello struct {
	// WorkspaceID is field 1.
	WorkspaceID [32]byte
	// ReplicaID is field 2: the sender's operation-signing public key.
	ReplicaID [32]byte
	// ChannelBinding is field 3: BLAKE3 over the two endpoints and a nonce.
	// It ties the workspace identity to *this* connection, independently of
	// the endpoint key, so a stolen endpoint key does not carry workspace
	// write access with it (DESIGN.md §9.1).
	//
	// The nonce is never transmitted. It does not need to be: this field is a
	// *commitment* to it, and HELLO_ACK's SessionProof covers both sides'
	// commitments, so neither side can replay a recorded handshake without
	// making the other reuse a nonce it will not reuse.
	ChannelBinding []byte
	// Proof is field 4: ed25519(replica_key, DomainHello ‖ ChannelBinding).
	//
	// It proves the sender holds the replica key and committed to this
	// endpoint pair. It does not by itself prove freshness — the verifier
	// cannot recompute a binding over a nonce it has never seen — which is what
	// HelloAck.SessionProof is for.
	Proof []byte
	// MembershipCert is field 5: our capability, so a peer that has never
	// heard of us can authorize us without a third party.
	MembershipCert []byte
	// ProtocolVersion is field 6.
	ProtocolVersion uint32
	// ProtocolMin is field 7: the oldest protocol version we will talk to.
	ProtocolMin uint32
	// SchemaVersion is field 8.
	SchemaVersion uint32
	// SchemaMinRead is field 9: the oldest schema version our reducers read.
	SchemaMinRead uint32
	// SchemaHash is field 10. A mismatch at equal SchemaVersion is a hard
	// reject: it means a tampered or hand-edited generated build, and two of
	// those do not converge (DESIGN.md §10.2).
	SchemaHash []byte
	// EpochID is field 11: the compaction epoch we author under.
	EpochID [32]byte
	// Heads is field 12: what we hold, per replica. This is what makes the
	// handshake also an anti-entropy round.
	Heads []Head
	// Features is field 13: "blobs", "snapshots", "zstd". Strictly additive,
	// each with a defined absence behaviour (DESIGN.md §10.1).
	Features []string
	// MaxFrame is field 14. The session uses the minimum of the two.
	MaxFrame uint32
	// ReplicaClass is field 15. "full" is the only legal value in v1; the
	// field exists so that leaf and partial replicas can arrive later as a
	// feature negotiation rather than as a protocol break.
	ReplicaClass string
}

func (*Hello) isMessage() {}
func (*Hello) Field() int { return FieldHello }

// Marshal encodes the message body.
func (h *Hello) Marshal() []byte {
	var e enc
	e.bytes(1, h.WorkspaceID[:])
	e.bytes(2, h.ReplicaID[:])
	e.bytes(3, h.ChannelBinding)
	e.bytes(4, h.Proof)
	e.bytes(5, h.MembershipCert)
	e.varint(6, uint64(h.ProtocolVersion))
	e.varint(7, uint64(h.ProtocolMin))
	e.varint(8, uint64(h.SchemaVersion))
	e.varint(9, uint64(h.SchemaMinRead))
	e.bytes(10, h.SchemaHash)
	e.bytes(11, h.EpochID[:])
	for _, hd := range h.Heads {
		e.sub(12, hd.marshal())
	}
	for _, f := range h.Features {
		e.str(13, f)
	}
	e.varint(14, uint64(h.MaxFrame))
	e.str(15, h.ReplicaClass)
	return e.b
}

func decodeHello(b []byte) (*Hello, error) {
	h := &Hello{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireBytes:
			err = d.key32(1, &h.WorkspaceID)
		case num == 2 && w == wireBytes:
			err = d.key32(2, &h.ReplicaID)
		case num == 3 && w == wireBytes:
			h.ChannelBinding, err = d.copyOut()
		case num == 4 && w == wireBytes:
			h.Proof, err = d.copyOut()
		case num == 5 && w == wireBytes:
			h.MembershipCert, err = d.copyOut()
		case num == 6 && w == wireVarint:
			h.ProtocolVersion, err = decodeU32(d, 6)
		case num == 7 && w == wireVarint:
			h.ProtocolMin, err = decodeU32(d, 7)
		case num == 8 && w == wireVarint:
			h.SchemaVersion, err = decodeU32(d, 8)
		case num == 9 && w == wireVarint:
			h.SchemaMinRead, err = decodeU32(d, 9)
		case num == 10 && w == wireBytes:
			h.SchemaHash, err = d.copyOut()
		case num == 11 && w == wireBytes:
			err = d.key32(11, &h.EpochID)
		case num == 12 && w == wireBytes:
			var body []byte
			if body, err = d.slice(); err == nil {
				var hd Head
				if hd, err = decodeHead(body); err == nil {
					h.Heads = append(h.Heads, hd)
				}
			}
		case num == 13 && w == wireBytes:
			var s []byte
			if s, err = d.slice(); err == nil {
				h.Features = append(h.Features, string(s))
			}
		case num == 14 && w == wireVarint:
			h.MaxFrame, err = decodeU32(d, 14)
		case num == 15 && w == wireBytes:
			var s []byte
			if s, err = d.slice(); err == nil {
				h.ReplicaClass = string(s)
			}
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return h, nil
}

// ── HelloAck ────────────────────────────────────────────────────────────────

// HelloAck reports the outcome of the three negotiations in Hello.
//
// DESIGN.md §8.1 names the message in the oneof but does not spell out its
// body; these are exactly the outputs §10.1 defines (negotiated version, the
// minimum of the two frame limits, the feature intersection) plus the close
// code and reason §8.3 requires so the UI can say *why* rather than showing a
// timeout. A rejecting HelloAck is sent before the connection closes for that
// reason alone.
//
// It also carries the mutual half of the identity proof. HELLO's own proof
// cannot cover the peer's nonce, because the two HELLOs cross in flight; this
// message is the first point at which both nonces exist, and it is already part
// of the handshake, so binding them here is free.
type HelloAck struct {
	// Accepted is field 1. False means the session will not proceed and Code
	// says why.
	Accepted bool
	// Code is field 2, a transport close code.
	Code uint32
	// Reason is field 3, human-readable and safe to show a user.
	Reason string
	// ProtocolVersion is field 4: min(local, remote), the version in force.
	ProtocolVersion uint32
	// MaxFrame is field 5: min(local, remote).
	MaxFrame uint32
	// Features is field 6: the intersection.
	Features []string
	// SessionProof is field 7: ed25519(replica_key, DomainSession ‖ B), where B
	// is BLAKE3 over both endpoints and both channel bindings, ordered
	// canonically so the two sides derive the same bytes.
	//
	// This is where DESIGN.md §8.1's nonce lands. A nonce cannot go in HELLO's
	// proof, because both HELLOs are in flight at once (§8.3) and neither side
	// has yet seen the other's commitment; by HELLO_ACK — which the handshake
	// already exchanges, so this costs no extra round trip — both are known. A
	// recorded handshake replayed at the same endpoint pair fails here, because
	// the live side draws a fresh nonce and the replayed signature covers the
	// old one.
	SessionProof []byte
}

func (*HelloAck) isMessage() {}
func (*HelloAck) Field() int { return FieldHelloAck }

// Marshal encodes the message body.
func (a *HelloAck) Marshal() []byte {
	var e enc
	e.bool(1, a.Accepted)
	e.varint(2, uint64(a.Code))
	e.str(3, a.Reason)
	e.varint(4, uint64(a.ProtocolVersion))
	e.varint(5, uint64(a.MaxFrame))
	for _, f := range a.Features {
		e.str(6, f)
	}
	// Emitted only when present, unlike this package's scalar fields. A
	// rejecting HelloAck carries no session proof, and "present but empty" is
	// not a state this message has: encoding one would make a round trip
	// inexact — nil in, empty slice out — for the one message whose absent
	// fields are meaningful.
	if len(a.SessionProof) > 0 {
		e.bytes(7, a.SessionProof)
	}
	return e.b
}

func decodeHelloAck(b []byte) (*HelloAck, error) {
	a := &HelloAck{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireVarint:
			var v uint64
			if v, err = d.varint(); err == nil {
				a.Accepted = v != 0
			}
		case num == 2 && w == wireVarint:
			a.Code, err = decodeU32(d, 2)
		case num == 3 && w == wireBytes:
			var s []byte
			if s, err = d.slice(); err == nil {
				a.Reason = string(s)
			}
		case num == 4 && w == wireVarint:
			a.ProtocolVersion, err = decodeU32(d, 4)
		case num == 5 && w == wireVarint:
			a.MaxFrame, err = decodeU32(d, 5)
		case num == 6 && w == wireBytes:
			var s []byte
			if s, err = d.slice(); err == nil {
				a.Features = append(a.Features, string(s))
			}
		case num == 7 && w == wireBytes:
			a.SessionProof, err = d.copyOut()
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return a, nil
}

// ── Want ────────────────────────────────────────────────────────────────────

// Want asks for operations, by range or by identifier (DESIGN.md §8.1).
//
// OpIDs exists for the case ranges cannot express — a specific operation named
// by a projection or a repair — and is unused at v0.0.4.
type Want struct {
	// Ranges is field 1, chunked at MaxWantSpan by the sender.
	Ranges []Range
	// OpIDs is field 2: specific operations, by content hash.
	OpIDs [][]byte
	// EpochID is field 3: the epoch the request is made under, so a provider
	// below its own floor can refuse rather than serve compacted history.
	EpochID [32]byte
}

func (*Want) isMessage() {}
func (*Want) Field() int { return FieldWant }

// Marshal encodes the message body.
func (w *Want) Marshal() []byte {
	var e enc
	for _, r := range w.Ranges {
		e.sub(1, r.marshal())
	}
	for _, id := range w.OpIDs {
		e.bytes(2, id)
	}
	e.bytes(3, w.EpochID[:])
	return e.b
}

func decodeWant(b []byte) (*Want, error) {
	w := &Want{}
	d := &dec{b: b}
	for !d.done() {
		num, wt, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && wt == wireBytes:
			var body []byte
			if body, err = d.slice(); err == nil {
				var r Range
				if r, err = decodeRange(body); err == nil {
					w.Ranges = append(w.Ranges, r)
				}
			}
		case num == 2 && wt == wireBytes:
			var id []byte
			if id, err = d.copyOut(); err == nil {
				w.OpIDs = append(w.OpIDs, id)
			}
		case num == 3 && wt == wireBytes:
			err = d.key32(3, &w.EpochID)
		default:
			err = d.skip(wt)
		}
		if err != nil {
			return nil, err
		}
	}
	return w, nil
}

// ── Ops ─────────────────────────────────────────────────────────────────────

// Ops is a batch of marshalled envelopes, at most MaxOpsPerFrame of them
// (DESIGN.md §8.1).
//
// The envelopes are opaque bytes here. That is the boundary that makes
// forwarding safe: this package neither parses nor trusts them, and the
// receiver's verification does not depend on who delivered them
// (DESIGN.md §7.1).
type Ops struct {
	// Envelopes is field 1: each element is one oplog.Envelope, marshalled.
	Envelopes [][]byte
	// More is field 2: another batch follows on this stream. It lets a
	// receiver tell "the run finished" from "the stream broke".
	More bool
}

func (*Ops) isMessage() {}
func (*Ops) Field() int { return FieldOps }

// Marshal encodes the message body.
func (o *Ops) Marshal() []byte {
	var e enc
	for _, env := range o.Envelopes {
		e.bytes(1, env)
	}
	e.bool(2, o.More)
	return e.b
}

func decodeOps(b []byte) (*Ops, error) {
	o := &Ops{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireBytes:
			var env []byte
			if env, err = d.copyOut(); err == nil {
				o.Envelopes = append(o.Envelopes, env)
			}
		case num == 2 && w == wireVarint:
			var v uint64
			if v, err = d.varint(); err == nil {
				o.More = v != 0
			}
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return o, nil
}

// ── Ack ─────────────────────────────────────────────────────────────────────

// Ack reports what the sender holds *durably* (DESIGN.md §8.2).
//
// ACK means fsynced, never received. That is the whole reason operations travel
// on unidirectional streams and acknowledgement comes back out of band on the
// control stream: an ACK that meant "arrived" would still be honest about the
// network and completely wrong as the compaction floor of §12, which is exactly
// the kind of error nothing detects until data is gone.
type Ack struct {
	// Durable is field 1: per-replica contiguous heads that have reached disk.
	Durable []Head
}

func (*Ack) isMessage() {}
func (*Ack) Field() int { return FieldAck }

// Marshal encodes the message body.
func (a *Ack) Marshal() []byte {
	var e enc
	for _, h := range a.Durable {
		e.sub(1, h.marshal())
	}
	return e.b
}

func decodeAck(b []byte) (*Ack, error) {
	a := &Ack{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireBytes:
			var body []byte
			if body, err = d.slice(); err == nil {
				var h Head
				if h, err = decodeHead(body); err == nil {
					a.Durable = append(a.Durable, h)
				}
			}
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return a, nil
}

// ── Status ──────────────────────────────────────────────────────────────────

// StatusHint says what a Status frame is for.
type StatusHint uint32

const (
	// HintUnknown is the zero value and carries no meaning.
	HintUnknown StatusHint = iota
	// HintHeadBumped is the datagram hint of DESIGN.md §8.2: a head moved,
	// come and get it. Datagrams carry exactly this one thing, so dropping
	// every one of them costs at most one anti-entropy interval of latency and
	// nothing else.
	HintHeadBumped
	// HintHeadsRequest is the anti-entropy round of DESIGN.md §8.3: the
	// "Hello-lite" re-exchange of heads that a Live session performs on a
	// timer. This is the correctness backstop — if every push is lost and
	// every datagram dropped, this alone converges the system.
	HintHeadsRequest
	// HintHeadsReply answers a HintHeadsRequest. The two are distinguished so
	// that a re-exchange terminates instead of echoing forever.
	HintHeadsReply
)

// Status is both the one-thing datagram hint and the periodic head re-exchange
// (DESIGN.md §8.2, §8.3). Which one it is, is Hint.
type Status struct {
	// Hint is field 1.
	Hint StatusHint
	// ReplicaID is field 2: whose head moved, for HintHeadBumped.
	ReplicaID [32]byte
	// Seq is field 3: how far, for HintHeadBumped.
	Seq uint64
	// Heads is field 4: the sender's full head set, for the head exchange.
	Heads []Head
	// EpochID is field 5.
	EpochID [32]byte
}

func (*Status) isMessage() {}
func (*Status) Field() int { return FieldStatus }

// Marshal encodes the message body.
func (s *Status) Marshal() []byte {
	var e enc
	e.varint(1, uint64(s.Hint))
	e.bytes(2, s.ReplicaID[:])
	e.varint(3, s.Seq)
	for _, h := range s.Heads {
		e.sub(4, h.marshal())
	}
	e.bytes(5, s.EpochID[:])
	return e.b
}

func decodeStatus(b []byte) (*Status, error) {
	s := &Status{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireVarint:
			var v uint32
			if v, err = decodeU32(d, 1); err == nil {
				s.Hint = StatusHint(v)
			}
		case num == 2 && w == wireBytes:
			err = d.key32(2, &s.ReplicaID)
		case num == 3 && w == wireVarint:
			s.Seq, err = d.varint()
		case num == 4 && w == wireBytes:
			var body []byte
			if body, err = d.slice(); err == nil {
				var h Head
				if h, err = decodeHead(body); err == nil {
					s.Heads = append(s.Heads, h)
				}
			}
		case num == 5 && w == wireBytes:
			err = d.key32(5, &s.EpochID)
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

// ── Bye ─────────────────────────────────────────────────────────────────────

// Bye ends a session with a reason (DESIGN.md §8.3).
//
// It exists so the UI can say why a peer went away rather than showing a
// timeout, which is the difference between "Dana revoked this device" and "the
// network is bad" — two things a user must never see rendered identically.
type Bye struct {
	// Code is field 1, a transport close code.
	Code uint32
	// Reason is field 2, human-readable.
	Reason string
}

func (*Bye) isMessage() {}
func (*Bye) Field() int { return FieldBye }

// Marshal encodes the message body.
func (b *Bye) Marshal() []byte {
	var e enc
	e.varint(1, uint64(b.Code))
	e.str(2, b.Reason)
	return e.b
}

func decodeBye(b []byte) (*Bye, error) {
	out := &Bye{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireVarint:
			out.Code, err = decodeU32(d, 1)
		case num == 2 && w == wireBytes:
			var s []byte
			if s, err = d.slice(); err == nil {
				out.Reason = string(s)
			}
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ── attachment transfer (v0.5.0) ────────────────────────────────────────────

// BlobWant requests a byte range of one attachment (DESIGN.md §8.5).
//
// Defined now, sent from v0.5.0. Range requests are how a failed transfer
// resumes rather than restarting a 400 MB download.
type BlobWant struct {
	// Hash is field 1: BLAKE3-256 of the content.
	Hash [32]byte
	// Offset is field 2.
	Offset uint64
	// Length is field 3. Zero means "to the end".
	Length uint64
}

func (*BlobWant) isMessage() {}
func (*BlobWant) Field() int { return FieldBlobWant }

// Marshal encodes the message body.
func (w *BlobWant) Marshal() []byte {
	var e enc
	e.bytes(1, w.Hash[:])
	e.varint(2, w.Offset)
	e.varint(3, w.Length)
	return e.b
}

func decodeBlobWant(b []byte) (*BlobWant, error) {
	w := &BlobWant{}
	d := &dec{b: b}
	for !d.done() {
		num, wt, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && wt == wireBytes:
			err = d.key32(1, &w.Hash)
		case num == 2 && wt == wireVarint:
			w.Offset, err = d.varint()
		case num == 3 && wt == wireVarint:
			w.Length, err = d.varint()
		default:
			err = d.skip(wt)
		}
		if err != nil {
			return nil, err
		}
	}
	return w, nil
}

// BlobChunk is one 256 KiB piece of an attachment (DESIGN.md §8.5).
//
// Defined now, sent from v0.5.0. The hash is not repeated per chunk: blob
// transfer owns its own bidirectional stream, so the subject is the stream.
type BlobChunk struct {
	// Seq is field 1: chunk number within the requested range.
	Seq uint64
	// Data is field 2.
	Data []byte
}

func (*BlobChunk) isMessage() {}
func (*BlobChunk) Field() int { return FieldBlobChunk }

// Marshal encodes the message body.
func (c *BlobChunk) Marshal() []byte {
	var e enc
	e.varint(1, c.Seq)
	e.bytes(2, c.Data)
	return e.b
}

func decodeBlobChunk(b []byte) (*BlobChunk, error) {
	c := &BlobChunk{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireVarint:
			c.Seq, err = d.varint()
		case num == 2 && w == wireBytes:
			c.Data, err = d.copyOut()
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return c, nil
}

// ── peer gossip (v0.2.0) ────────────────────────────────────────────────────

// PeerHint is one peer's address, as gossiped by a third party.
//
// Defined now, sent from v0.2.0. Hints are advisory: a transport that can reach
// the endpoint without them must do so, and one that cannot verify them must
// not treat them as authorization.
type PeerHint struct {
	// ReplicaID is field 1.
	ReplicaID [32]byte
	// EndpointID is field 2.
	EndpointID [32]byte
	// Relay is field 3: a relay URL to fall back to.
	Relay string
	// Direct is field 4: candidate host:port addresses.
	Direct []string
}

func (p PeerHint) marshal() []byte {
	var e enc
	e.bytes(1, p.ReplicaID[:])
	e.bytes(2, p.EndpointID[:])
	e.str(3, p.Relay)
	for _, a := range p.Direct {
		e.str(4, a)
	}
	return e.b
}

func decodePeerHint(b []byte) (PeerHint, error) {
	var p PeerHint
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return PeerHint{}, err
		}
		switch {
		case num == 1 && w == wireBytes:
			err = d.key32(1, &p.ReplicaID)
		case num == 2 && w == wireBytes:
			err = d.key32(2, &p.EndpointID)
		case num == 3 && w == wireBytes:
			var s []byte
			if s, err = d.slice(); err == nil {
				p.Relay = string(s)
			}
		case num == 4 && w == wireBytes:
			var s []byte
			if s, err = d.slice(); err == nil {
				p.Direct = append(p.Direct, string(s))
			}
		default:
			err = d.skip(w)
		}
		if err != nil {
			return PeerHint{}, err
		}
	}
	return p, nil
}

// Peers gossips addresses of other members, so a mesh heals without every
// device holding every other device's ticket.
//
// Defined now, sent from v0.2.0.
type Peers struct {
	// Peers is field 1.
	Peers []PeerHint
}

func (*Peers) isMessage() {}
func (*Peers) Field() int { return FieldPeers }

// Marshal encodes the message body.
func (p *Peers) Marshal() []byte {
	var e enc
	for _, h := range p.Peers {
		e.sub(1, h.marshal())
	}
	return e.b
}

func decodePeers(b []byte) (*Peers, error) {
	p := &Peers{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireBytes:
			var body []byte
			if body, err = d.slice(); err == nil {
				var h PeerHint
				if h, err = decodePeerHint(body); err == nil {
					p.Peers = append(p.Peers, h)
				}
			}
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return p, nil
}

// ── snapshot transfer (v0.5.0) ──────────────────────────────────────────────

// SnapshotWant requests a snapshot of an epoch (DESIGN.md §12.3).
//
// Defined now, sent from v0.5.0. It is what a peer joining below the epoch
// floor uses instead of a full-log catch-up it can no longer be served.
type SnapshotWant struct {
	// EpochID is field 1.
	EpochID [32]byte
	// FromChunk is field 2, so an interrupted transfer resumes.
	FromChunk uint64
}

func (*SnapshotWant) isMessage() {}
func (*SnapshotWant) Field() int { return FieldSnapshotWant }

// Marshal encodes the message body.
func (w *SnapshotWant) Marshal() []byte {
	var e enc
	e.bytes(1, w.EpochID[:])
	e.varint(2, w.FromChunk)
	return e.b
}

func decodeSnapshotWant(b []byte) (*SnapshotWant, error) {
	w := &SnapshotWant{}
	d := &dec{b: b}
	for !d.done() {
		num, wt, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && wt == wireBytes:
			err = d.key32(1, &w.EpochID)
		case num == 2 && wt == wireVarint:
			w.FromChunk, err = d.varint()
		default:
			err = d.skip(wt)
		}
		if err != nil {
			return nil, err
		}
	}
	return w, nil
}

// SnapshotChunk is one piece of a snapshot (DESIGN.md §12.3).
//
// Defined now, sent from v0.5.0.
type SnapshotChunk struct {
	// EpochID is field 1.
	EpochID [32]byte
	// ChunkNo is field 2.
	ChunkNo uint64
	// Data is field 3.
	Data []byte
	// More is field 4.
	More bool
}

func (*SnapshotChunk) isMessage() {}
func (*SnapshotChunk) Field() int { return FieldSnapshotChunk }

// Marshal encodes the message body.
func (c *SnapshotChunk) Marshal() []byte {
	var e enc
	e.bytes(1, c.EpochID[:])
	e.varint(2, c.ChunkNo)
	e.bytes(3, c.Data)
	e.bool(4, c.More)
	return e.b
}

func decodeSnapshotChunk(b []byte) (*SnapshotChunk, error) {
	c := &SnapshotChunk{}
	d := &dec{b: b}
	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return nil, err
		}
		switch {
		case num == 1 && w == wireBytes:
			err = d.key32(1, &c.EpochID)
		case num == 2 && w == wireVarint:
			c.ChunkNo, err = d.varint()
		case num == 3 && w == wireBytes:
			c.Data, err = d.copyOut()
		case num == 4 && w == wireVarint:
			var v uint64
			if v, err = d.varint(); err == nil {
				c.More = v != 0
			}
		default:
			err = d.skip(w)
		}
		if err != nil {
			return nil, err
		}
	}
	return c, nil
}

// decodeU32 reads a varint the schema declares as uint32.
func decodeU32(d *dec, field int) (uint32, error) {
	v, err := d.varint()
	if err != nil {
		return 0, err
	}
	return uint32Field(v, field)
}

// decodeBody dispatches a Frame oneof member to its decoder. It is the one
// place the field-number-to-message mapping lives, so encoder and decoder
// cannot disagree about it.
func decodeBody(field int, body []byte) (Message, error) {
	switch field {
	case FieldHello:
		return decodeHello(body)
	case FieldHelloAck:
		return decodeHelloAck(body)
	case FieldWant:
		return decodeWant(body)
	case FieldOps:
		return decodeOps(body)
	case FieldAck:
		return decodeAck(body)
	case FieldBlobWant:
		return decodeBlobWant(body)
	case FieldBlobChunk:
		return decodeBlobChunk(body)
	case FieldPeers:
		return decodePeers(body)
	case FieldStatus:
		return decodeStatus(body)
	case FieldBye:
		return decodeBye(body)
	case FieldSnapshotWant:
		return decodeSnapshotWant(body)
	case FieldSnapshotChunk:
		return decodeSnapshotChunk(body)
	default:
		return nil, fmt.Errorf("%w: no message occupies frame field %d", ErrMalformed, field)
	}
}
