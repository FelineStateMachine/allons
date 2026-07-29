package diag

import (
	"encoding/hex"
	"log/slog"
	"time"
)

// ── reason codes ────────────────────────────────────────────────────────────

// ReasonCode is the machine-readable cause of a rejection. Every rejection
// path has exactly one, and it is always logged under the reason_code
// attribute, so support greps one field rather than a dozen message wordings
// (DESIGN.md §14.2).
//
// It is a string type rather than an int because these values leave the
// process — into logs, into OTLP attributes, into the diagnostics bundle, and
// into PeerStatus — and a number would have to be decoded by whoever reads
// them.
type ReasonCode string

const (
	// ReasonBadSignature: the envelope's signature did not verify against
	// the author's replica key (DESIGN.md §9).
	ReasonBadSignature ReasonCode = "bad_signature"
	// ReasonBelowFloor: the operation predates the compaction floor, so no
	// log catch-up can supply it and a snapshot is required (DESIGN.md §12).
	ReasonBelowFloor ReasonCode = "below_floor"
	// ReasonUnauthorized: the author held no capability for this operation
	// as of its HLC (DESIGN.md §9.4).
	ReasonUnauthorized ReasonCode = "unauthorized"
	// ReasonUnknownKind: no reducer is registered for the operation kind,
	// which normally means the peer is running a newer schema (DESIGN.md
	// §10).
	ReasonUnknownKind ReasonCode = "unknown_kind"
	// ReasonFrameTooLarge: the frame exceeded the negotiated max_frame
	// (DESIGN.md §8.1).
	ReasonFrameTooLarge ReasonCode = "frame_too_large"
	// ReasonSchemaHashMismatch: the peer's schema hash differs at a version
	// both sides claim to share, which means one of them is running
	// unsealed drafts (DESIGN.md §6, §10).
	ReasonSchemaHashMismatch ReasonCode = "schema_hash_mismatch"
	// ReasonMalformedFrame: the bytes did not decode. Distinct from
	// frame_too_large because one is abuse and the other is a bug or a
	// version skew.
	ReasonMalformedFrame ReasonCode = "malformed_frame"
	// ReasonQuotaExceeded: a per-peer or global limit was hit — stream
	// count, session count, or decompression bounds (DESIGN.md §8.4).
	ReasonQuotaExceeded ReasonCode = "quota_exceeded"
	// ReasonClockDrift: the operation's HLC is implausibly far from local
	// time, which HLC bounds rather than trusts (DESIGN.md §7.2).
	ReasonClockDrift ReasonCode = "clock_drift"
)

// ReasonCodes is every reason code, in the order they are documented. Metrics
// pre-register a series per code so a zero count is visible as zero rather
// than as a missing series (DESIGN.md §14.3).
var ReasonCodes = []ReasonCode{
	ReasonBadSignature,
	ReasonBelowFloor,
	ReasonUnauthorized,
	ReasonUnknownKind,
	ReasonFrameTooLarge,
	ReasonSchemaHashMismatch,
	ReasonMalformedFrame,
	ReasonQuotaExceeded,
	ReasonClockDrift,
}

// String returns the code as it appears in logs.
func (c ReasonCode) String() string { return string(c) }

// Valid reports whether c is one of the framework's codes. Ad-hoc codes defeat
// the point of having them, so the boundary that emits one can check.
func (c ReasonCode) Valid() bool {
	for _, k := range ReasonCodes {
		if k == c {
			return true
		}
	}
	return false
}

// ── slog attribute names ────────────────────────────────────────────────────

// The stable attribute names from DESIGN.md §14.2. They are constants so that
// no call site spells one by hand: a single "reason" where the rest of the
// codebase writes "reason_code" silently splits a support query in two.
const (
	AttrWorkspace  = "workspace"
	AttrReplica    = "replica"
	AttrPeer       = "peer"
	AttrOpID       = "op_id"
	AttrKind       = "kind"
	AttrSeq        = "seq"
	AttrHLC        = "hlc"
	AttrEpoch      = "epoch"
	AttrReasonCode = "reason_code"
)

// AttrNames is every stable attribute name, for the OTLP bridge and for tests
// that assert a log record's shape.
var AttrNames = []string{
	AttrWorkspace, AttrReplica, AttrPeer, AttrOpID,
	AttrKind, AttrSeq, AttrHLC, AttrEpoch, AttrReasonCode,
}

// The constructors below take raw bytes for identifiers because diag cannot
// import local — local depends on diag, not the other way round. Passing
// id[:] at the call site is the whole cost, and in exchange the shortening
// rule from §14.2 is applied in exactly one place.

// Workspace is the workspace attribute, shortened per §14.2.
func Workspace(id []byte) slog.Attr { return slog.String(AttrWorkspace, ShortID(id)) }

// Replica is the local replica attribute, shortened per §14.2.
func Replica(id []byte) slog.Attr { return slog.String(AttrReplica, ShortID(id)) }

// Peer is the remote replica attribute, shortened per §14.2.
func Peer(id []byte) slog.Attr { return slog.String(AttrPeer, ShortID(id)) }

// OpID is the operation content hash, shortened per §14.2.
func OpID(id []byte) slog.Attr { return slog.String(AttrOpID, ShortID(id)) }

// Kind is the operation kind, e.g. "notes.update".
func Kind(kind string) slog.Attr { return slog.String(AttrKind, kind) }

// Seq is a per-replica sequence number.
func Seq(seq uint64) slog.Attr { return slog.Uint64(AttrSeq, seq) }

// HLC is a hybrid logical clock stamp in its canonical string form.
func HLC(hlc string) slog.Attr { return slog.String(AttrHLC, hlc) }

// Epoch is the compaction epoch.
func Epoch(epoch uint64) slog.Attr { return slog.Uint64(AttrEpoch, epoch) }

// Reason is the rejection cause. Every rejection log record carries one.
func Reason(c ReasonCode) slog.Attr { return slog.String(AttrReasonCode, string(c)) }

// FullID is the DEBUG-level form of an identifier: the complete hex, as
// §14.2 allows once the level is already verbose enough to be opt-in.
func FullID(name string, id []byte) slog.Attr {
	return slog.String(name, hex.EncodeToString(id))
}

// ShortID renders an identifier as its first 8 hex characters, which is how
// peers are logged by default (DESIGN.md §14.2). Eight characters is enough to
// disambiguate a handful of devices at a glance and short enough that a log
// line stays readable; full identifiers are available at DEBUG via FullID.
//
// A shorter input is rendered in full rather than padded — a truncation
// function that invents digits would be worse than a short string.
func ShortID(b []byte) string {
	if len(b) > 4 {
		b = b[:4]
	}
	return hex.EncodeToString(b)
}

// ── peer log context ────────────────────────────────────────────────────────

// PeerAttrs is the attribute set for one peer session, so a strike, a
// handshake rejection, and a state transition all log the same shape
// (DESIGN.md §8.4, §14.2).
func (p PeerStatus) PeerAttrs() []slog.Attr {
	attrs := []slog.Attr{
		slog.String(AttrPeer, p.Replica),
		slog.String("state", p.State.String()),
		slog.String("path", p.Path.String()),
	}
	if p.Reason != "" {
		attrs = append(attrs, Reason(p.Reason))
	}
	if p.RTT > 0 {
		attrs = append(attrs, slog.Duration("rtt", p.RTT))
	}
	if !p.LastAck.IsZero() {
		attrs = append(attrs, slog.Time("last_ack", p.LastAck.UTC().Truncate(time.Millisecond)))
	}
	return attrs
}
