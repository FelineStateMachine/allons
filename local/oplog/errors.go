package oplog

import "errors"

// The vocabulary here is deliberately four words wide. Every one of them is a
// decision a caller makes differently: a bad signature is an attack or a
// corrupt peer and costs a strike (DESIGN.md §16.1), an op_id mismatch is a
// peer trying to give one body two identities, a malformed envelope never made
// it far enough to attribute to anyone, and an oversized payload is a limit
// question rather than a correctness one.
var (
	// ErrBadSignature means the ed25519 signature does not verify under the
	// envelope's own replica_id. DESIGN.md §7.4 step 3 rejects on this before
	// any payload decode, so it must be distinguishable from a decode failure.
	ErrBadSignature = errors.New("oplog: signature does not verify")

	// ErrOpIDMismatch means the signature verified but the claimed op_id is
	// not the hash of the body it covers. The signature does not — cannot —
	// cover op_id, so without this check a peer could hand the same signed
	// body two different primary keys and defeat the INSERT OR IGNORE that
	// makes duplicate delivery free (DESIGN.md §7.1).
	ErrOpIDMismatch = errors.New("oplog: op_id does not match the canonical body")

	// ErrMalformed means the bytes are not an envelope: bad framing, an
	// unknown field, the wrong wire type, a field out of order, or trailing
	// data. Wrap it with detail; match on it.
	ErrMalformed = errors.New("oplog: malformed envelope")

	// ErrPayloadTooBig means the payload exceeds the limit in force
	// (DESIGN.md §16.1 MaxOpPayload). Enforced at the outermost layer that can
	// see it, which for a stored or received envelope is the decoder.
	ErrPayloadTooBig = errors.New("oplog: payload exceeds the configured limit")

	// ErrBadKind means the kind string is not <namespace>.<verb> in the
	// restricted alphabet. DESIGN.md §10.2 forbids reusing a kind with changed
	// payload semantics, and that rule can only be enforced against kinds that
	// are well-formed in the first place.
	ErrBadKind = errors.New("oplog: malformed kind")
)
