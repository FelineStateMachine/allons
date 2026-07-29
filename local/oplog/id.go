package oplog

import "encoding/hex"

// The identifiers an envelope carries, declared here rather than borrowed from
// the local façade.
//
// DESIGN.md §2's dependency table puts oplog below local: oplog may import
// stdlib, blake3, and ed25519, and local may import everything below it. The
// arrow points one way. Reaching up for local's identifier types would invert
// it the moment local grows anything that builds an envelope — which is exactly
// what happened — so the vocabulary this package needs lives in this package.
// It is the same reason store declares its own Migration type.
//
// The underlying types are identical to local's ([32]byte and uint64), so the
// boundary conversion in local is a Go type conversion and nothing more:
//
//	oplog.WorkspaceID(ws)   local.WorkspaceID(env.WorkspaceID)
//
// What is deliberately absent is any database or presentation surface. There
// is no driver.Valuer and no sql.Scanner here: oplog does not talk to a store,
// and local owns the column mapping. String and Short exist for error messages
// and logs, which this package does produce.

// WorkspaceID is the BLAKE3 hash of a workspace's genesis operation, field 2 of
// the envelope.
type WorkspaceID [32]byte

// ReplicaID is one device's operation-signing ed25519 public key, field 3. In
// v1 it is the same key as the device's replica identity (DESIGN.md §9.1).
type ReplicaID [32]byte

// OpID is the BLAKE3 content hash of an operation's canonical body, field 1,
// and the primary key of the operation log.
type OpID [32]byte

// IsZero reports whether this is the zero value, which is never a real
// workspace.
func (w WorkspaceID) IsZero() bool { return w == WorkspaceID{} }

// String returns the 64-character hexadecimal form.
func (w WorkspaceID) String() string { return hex.EncodeToString(w[:]) }

// Short returns the first four bytes in hexadecimal, which is what belongs in a
// log line.
func (w WorkspaceID) Short() string { return hex.EncodeToString(w[:4]) }

// IsZero reports whether this is the zero value, which is never a real replica.
func (r ReplicaID) IsZero() bool { return r == ReplicaID{} }

// String returns the 64-character hexadecimal form.
func (r ReplicaID) String() string { return hex.EncodeToString(r[:]) }

// Short returns the first four bytes in hexadecimal.
func (r ReplicaID) Short() string { return hex.EncodeToString(r[:4]) }

// IsZero reports whether this is the zero value, which no signed operation has.
func (o OpID) IsZero() bool { return o == OpID{} }

// String returns the 64-character hexadecimal form.
func (o OpID) String() string { return hex.EncodeToString(o[:]) }

// Short returns the first four bytes in hexadecimal.
func (o OpID) Short() string { return hex.EncodeToString(o[:4]) }

// ── hybrid logical clock ────────────────────────────────────────────────────

// HLC is a hybrid logical clock reading packed into one 64-bit integer: 48 bits
// of Unix milliseconds followed by a 16-bit counter (DESIGN.md §7.2), field 5.
//
// The clock that produces these lives in local; oplog only carries the reading
// and needs to be able to take it apart for a log line.
type HLC uint64

// PackHLC builds an HLC from its two components. Wall values beyond 2^48 ms
// saturate rather than wrap, matching local.PackHLC — a wrapped clock would
// silently reorder history.
func PackHLC(wallMillis uint64, counter uint16) HLC {
	const maxWall = 1<<48 - 1
	if wallMillis > maxWall {
		wallMillis = maxWall
	}
	return HLC(wallMillis<<16 | uint64(counter))
}

// Wall returns the Unix-millisecond component.
func (h HLC) Wall() uint64 { return uint64(h) >> 16 }

// Counter returns the logical component that orders events within one
// millisecond.
func (h HLC) Counter() uint16 { return uint16(uint64(h) & 0xffff) }

// IsZero reports whether this is the zero clock, which sorts below every real
// reading.
func (h HLC) IsZero() bool { return h == 0 }
