// Package local is the public façade of the Allons framework: application and
// workspace lifecycle, the transaction contract, and the identifier types that
// every other package and all generated code share.
//
// See DESIGN.md §3 for the API rationale and §0 for the five design rules that
// constrain it.
package local

import (
	"crypto/rand"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ── entity identifiers ──────────────────────────────────────────────────────

// ID identifies one entity within a workspace. It is a 16-byte UUIDv7-shaped
// value: 48 bits of Unix milliseconds followed by 80 bits of randomness, so
// IDs generated on one device sort by creation time without a coordinator.
//
// The time prefix is a convenience for index locality, never a clock the
// framework trusts — ordering that must converge uses HLC (DESIGN.md §7.2).
type ID [16]byte

// NewID returns a fresh identifier. It panics only if the system CSPRNG fails,
// which is not a condition an application can meaningfully recover from.
func NewID() ID {
	var id ID
	ms := uint64(time.Now().UnixMilli())
	id[0] = byte(ms >> 40)
	id[1] = byte(ms >> 32)
	id[2] = byte(ms >> 24)
	id[3] = byte(ms >> 16)
	id[4] = byte(ms >> 8)
	id[5] = byte(ms)
	if _, err := rand.Read(id[6:]); err != nil {
		panic("local: CSPRNG unavailable: " + err.Error())
	}
	id[6] = (id[6] & 0x0f) | 0x70 // version 7
	id[8] = (id[8] & 0x3f) | 0x80 // variant 10
	return id
}

// IsZero reports whether the identifier is the zero value, which is never a
// valid entity ID.
func (id ID) IsZero() bool { return id == ID{} }

// String returns the canonical dashed hexadecimal form.
func (id ID) String() string {
	var b [36]byte
	hex.Encode(b[0:8], id[0:4])
	b[8] = '-'
	hex.Encode(b[9:13], id[4:6])
	b[13] = '-'
	hex.Encode(b[14:18], id[6:8])
	b[18] = '-'
	hex.Encode(b[19:23], id[8:10])
	b[23] = '-'
	hex.Encode(b[24:36], id[10:16])
	return string(b[:])
}

// ParseID accepts the dashed or undashed hexadecimal form.
func ParseID(s string) (ID, error) {
	var id ID
	clean := strings.ReplaceAll(s, "-", "")
	if len(clean) != 32 {
		return id, fmt.Errorf("local: %w: want 32 hex digits, got %d", ErrMalformedID, len(clean))
	}
	if _, err := hex.Decode(id[:], []byte(clean)); err != nil {
		return id, fmt.Errorf("local: %w: %v", ErrMalformedID, err)
	}
	return id, nil
}

// MustParseID is ParseID for tests and constants.
func MustParseID(s string) ID {
	id, err := ParseID(s)
	if err != nil {
		panic(err)
	}
	return id
}

// ErrMalformedID is the cause behind every ID parse failure, so callers can
// distinguish "not a valid ID" (400) from "no such entity" (404).
var ErrMalformedID = errors.New("malformed id")

func (id ID) Value() (driver.Value, error) { return id[:], nil }

func (id *ID) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*id = ID{}
		return nil
	case []byte:
		if len(v) != 16 {
			return fmt.Errorf("local: scan ID: want 16 bytes, got %d", len(v))
		}
		copy(id[:], v)
		return nil
	case string:
		parsed, err := ParseID(v)
		if err != nil {
			return err
		}
		*id = parsed
		return nil
	default:
		return fmt.Errorf("local: scan ID: unsupported source type %T", src)
	}
}

func (id ID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *ID) UnmarshalText(b []byte) error {
	parsed, err := ParseID(string(b))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// ── principal identifiers ───────────────────────────────────────────────────
//
// These are 32-byte values: workspace IDs are BLAKE3 hashes of a genesis
// operation, and the three key identities are raw ed25519 public keys
// (DESIGN.md §9.1). They share one representation and one set of methods.

type (
	// WorkspaceID is the BLAKE3 hash of a workspace's genesis operation.
	WorkspaceID key32
	// ReplicaID is one device's operation-signing public key. It appears in
	// every envelope and is the tie-break in LWW merges.
	ReplicaID key32
	// UserID is a human identity's root public key. One user has many replicas.
	UserID key32
	// OpID is the BLAKE3 content hash of an operation's canonical body, which
	// is what makes duplicate delivery free.
	OpID key32
)

type key32 [32]byte

func (k key32) isZero() bool  { return k == key32{} }
func (k key32) hex() string   { return hex.EncodeToString(k[:]) }
func (k key32) short() string { return hex.EncodeToString(k[:4]) }
func (k key32) value() []byte { b := make([]byte, 32); copy(b, k[:]); return b }
func (k *key32) scan(src any) error {
	switch v := src.(type) {
	case nil:
		*k = key32{}
		return nil
	case []byte:
		if len(v) != 32 {
			return fmt.Errorf("local: scan: want 32 bytes, got %d", len(v))
		}
		copy(k[:], v)
		return nil
	case string:
		b, err := hex.DecodeString(v)
		if err != nil {
			return fmt.Errorf("local: scan: %w", err)
		}
		if len(b) != 32 {
			return fmt.Errorf("local: scan: want 32 bytes, got %d", len(b))
		}
		copy(k[:], b)
		return nil
	default:
		return fmt.Errorf("local: scan: unsupported source type %T", src)
	}
}

func parseKey32(s string) (key32, error) {
	var k key32
	b, err := hex.DecodeString(s)
	if err != nil {
		return k, fmt.Errorf("local: parse: %w", err)
	}
	if len(b) != 32 {
		return k, fmt.Errorf("local: parse: want 64 hex digits, got %d", len(s))
	}
	copy(k[:], b)
	return k, nil
}

func (w WorkspaceID) IsZero() bool                 { return key32(w).isZero() }
func (w WorkspaceID) String() string               { return key32(w).hex() }
func (w WorkspaceID) Short() string                { return key32(w).short() }
func (w WorkspaceID) Value() (driver.Value, error) { return key32(w).value(), nil }
func (w *WorkspaceID) Scan(src any) error          { return (*key32)(w).scan(src) }
func (w WorkspaceID) MarshalText() ([]byte, error) { return []byte(w.String()), nil }
func (w *WorkspaceID) UnmarshalText(b []byte) error {
	k, err := parseKey32(string(b))
	if err != nil {
		return err
	}
	*w = WorkspaceID(k)
	return nil
}

// ParseWorkspaceID accepts the 64-character hexadecimal form.
func ParseWorkspaceID(s string) (WorkspaceID, error) {
	k, err := parseKey32(s)
	return WorkspaceID(k), err
}

func (r ReplicaID) IsZero() bool                 { return key32(r).isZero() }
func (r ReplicaID) String() string               { return key32(r).hex() }
func (r ReplicaID) Short() string                { return key32(r).short() }
func (r ReplicaID) Value() (driver.Value, error) { return key32(r).value(), nil }
func (r *ReplicaID) Scan(src any) error          { return (*key32)(r).scan(src) }
func (r ReplicaID) MarshalText() ([]byte, error) { return []byte(r.String()), nil }
func (r *ReplicaID) UnmarshalText(b []byte) error {
	k, err := parseKey32(string(b))
	if err != nil {
		return err
	}
	*r = ReplicaID(k)
	return nil
}

// ParseReplicaID accepts the 64-character hexadecimal form.
func ParseReplicaID(s string) (ReplicaID, error) {
	k, err := parseKey32(s)
	return ReplicaID(k), err
}

func (u UserID) IsZero() bool                 { return key32(u).isZero() }
func (u UserID) String() string               { return key32(u).hex() }
func (u UserID) Short() string                { return key32(u).short() }
func (u UserID) Value() (driver.Value, error) { return key32(u).value(), nil }
func (u *UserID) Scan(src any) error          { return (*key32)(u).scan(src) }
func (u UserID) MarshalText() ([]byte, error) { return []byte(u.String()), nil }
func (u *UserID) UnmarshalText(b []byte) error {
	k, err := parseKey32(string(b))
	if err != nil {
		return err
	}
	*u = UserID(k)
	return nil
}

func (o OpID) IsZero() bool                 { return key32(o).isZero() }
func (o OpID) String() string               { return key32(o).hex() }
func (o OpID) Short() string                { return key32(o).short() }
func (o OpID) Value() (driver.Value, error) { return key32(o).value(), nil }
func (o *OpID) Scan(src any) error          { return (*key32)(o).scan(src) }
func (o OpID) MarshalText() ([]byte, error) { return []byte(o.String()), nil }

// ── hybrid logical clock ────────────────────────────────────────────────────

// HLC is a hybrid logical clock reading packed into one 64-bit integer:
// 48 bits of Unix milliseconds followed by a 16-bit counter (DESIGN.md §7.2).
//
// Packing into a single INTEGER is what lets every CRDT merge be an ordinary
// indexed SQL comparison rather than a composite predicate.
type HLC uint64

// PackHLC builds an HLC from its two components. Wall values beyond 2^48 ms
// (the year 10889) and counters beyond 2^16 saturate rather than wrap, because
// a wrapped clock would silently reorder history.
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

// Time returns the wall component as a time.Time, for display only. Never
// compare these — compare the HLCs.
func (h HLC) Time() time.Time { return time.UnixMilli(int64(h.Wall())) }

// IsZero reports whether this is the zero clock, which sorts below every real
// reading and is the default for a never-written field.
func (h HLC) IsZero() bool { return h == 0 }

func (h HLC) String() string {
	return fmt.Sprintf("%s+%d", h.Time().UTC().Format(time.RFC3339Nano), h.Counter())
}

func (h HLC) Value() (driver.Value, error) { return int64(h), nil }

func (h *HLC) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*h = 0
		return nil
	case int64:
		*h = HLC(v)
		return nil
	case uint64:
		*h = HLC(v)
		return nil
	case []byte:
		if len(v) != 8 {
			return fmt.Errorf("local: scan HLC: want 8 bytes, got %d", len(v))
		}
		*h = HLC(binary.BigEndian.Uint64(v))
		return nil
	default:
		return fmt.Errorf("local: scan HLC: unsupported source type %T", src)
	}
}

// ── attachments ─────────────────────────────────────────────────────────────

// Blob references an attachment by content hash. The bytes live in the
// content-addressed store on disk; only this reference is replicated
// (DESIGN.md §8.5). The zero value means "no attachment".
type Blob struct {
	Hash [32]byte // BLAKE3-256 of the content
	Size int64
	MIME string
}

// IsZero reports whether this is the empty reference.
func (b Blob) IsZero() bool { return b.Hash == [32]byte{} }

// String returns the hexadecimal content hash, which is also its URL path
// segment under /_allons/blob/.
func (b Blob) String() string { return hex.EncodeToString(b.Hash[:]) }

// URL is the framework-served, immutably cacheable location of the content.
func (b Blob) URL() string { return "/_allons/blob/" + b.String() }

// ── change notification ─────────────────────────────────────────────────────

// EntityRef names one row that a commit touched. It travels in change events
// so a fragment can decide whether it needs to refresh (DESIGN.md §11.3).
type EntityRef struct {
	Model  string // the model name, e.g. "notes"
	ID     ID
	Fields []string // which fields changed; empty means "unknown, assume all"
}

// ── pagination ──────────────────────────────────────────────────────────────

// Cursor is an opaque keyset position. It is safe to round-trip through a URL.
type Cursor string

// Page is one window of a keyset-paginated query. Pagination is explicit so
// that the common two-valued call stays two-valued (DESIGN.md §5.1).
type Page[T any] struct {
	Items []T
	Next  Cursor
	More  bool
}
