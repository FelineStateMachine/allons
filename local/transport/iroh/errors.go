//go:build iroh

package iroh

import (
	"errors"
	"fmt"

	"github.com/FelineStateMachine/allons/internal/irohffi"
	"github.com/FelineStateMachine/allons/local/transport"
)

// Mapping iroh's errors onto the three sentinels in local/transport.
//
// There are only three, and that is the point: DESIGN.md §8.3 gives a session
// two backoff budgets, one for "dial failed" (a network condition, back off
// gently, do not bother the user) and one for "handshake rejected" (semantic,
// back off hard, surface it). Everything this package can fail at belongs to the
// first budget, because the second is decided by HELLO — above the transport
// (DESIGN.md §9.1). So a rich taxonomy here would be a taxonomy nothing reads.
//
// What the taxonomy is used for instead is the one distinction the caller must
// act on differently: an endpoint or connection that is *gone*
// ([transport.ErrClosed], stop and tear down) versus a peer that could not be
// *reached* right now ([transport.ErrUnreachable], retry later). Getting those
// two the wrong way round means either a session that retries a dead connection
// forever or one that gives up on a peer whose wifi blipped.

// kindOf extracts iroh-ffi's stable error category. The bindings return
// *irohffi.IrohError for every failure, and its Kind is a declared FFI-level
// taxonomy rather than a string, which is why nothing below matches on message
// text — an upstream wording change must not silently reclassify an error.
func kindOf(err error) (irohffi.IrohErrorKind, bool) {
	var ie *irohffi.IrohError
	if errors.As(err, &ie) {
		return ie.Kind(), true
	}
	return 0, false
}

// detail renders what iroh actually said.
//
// It exists because uniffi-bindgen-go generates `func (IrohError) Error() string
// { return "IrohError" }` — the message is carried across the FFI and then
// discarded by the accessor Go uses. Formatting an error with %v therefore
// produces the string "IrohError" and nothing else, which is worse than useless:
// it looks like a diagnosis. Every message below goes through here so the
// framework's own rule holds (DESIGN.md §14.6: one sentence of cause, one of
// action) and so the inspector has a reason to show (DESIGN.md §14.5).
//
// Recorded in docs/gate-b.md §4.3 as the second of three defects found in the
// binding generator at v0.1-b. The real fix is upstream.
func detail(err error) string {
	var ie *irohffi.IrohError
	if errors.As(err, &ie) {
		if msg := ie.Message(); msg != "" {
			return msg
		}
	}
	if err == nil {
		return "no error"
	}
	return err.Error()
}

// gone reports whether an error means the connection or endpoint no longer
// exists, as opposed to an operation that failed on one that does.
func gone(err error) bool {
	k, ok := kindOf(err)
	return ok && (k == irohffi.IrohErrorKindClosed || k == irohffi.IrohErrorKindConnection)
}

// unreachable wraps a dial failure.
//
// Every dial failure maps to [transport.ErrUnreachable], including the ones iroh
// classifies as internal. That is deliberate: at dial time there is no semantic
// content to report, because nothing has claimed to be a member of anything yet.
// The underlying message is preserved because it is the only thing that
// distinguishes "no route" from "relay unreachable" from "ALPN refused", and the
// inspector shows it verbatim (DESIGN.md §14.5).
func unreachable(addr transport.Addr, err error) error {
	return fmt.Errorf("%w: %s: %s", transport.ErrUnreachable, hint(addr), detail(err))
}

// broken wraps a failure on an established connection or stream. A failure that
// means the connection is gone becomes [transport.ErrClosed]; anything else keeps
// its own shape, because a stream-level error on a live connection must not make
// the caller tear the whole session down.
func broken(op string, err error) error {
	if gone(err) {
		return fmt.Errorf("%w: %s: %s", transport.ErrClosed, op, detail(err))
	}
	return fmt.Errorf("transport/iroh: %s: %s", op, detail(err))
}

// hint renders what we knew about where the peer was, so a failed dial says
// whether it had anything to work with. A dial with neither a relay nor a direct
// address and no discovery cannot succeed, and that reads as a network fault
// unless the message says otherwise.
func hint(addr transport.Addr) string {
	switch {
	case addr.Relay != "" && len(addr.Direct) > 0:
		return fmt.Sprintf("%d direct addresses and relay %s", len(addr.Direct), addr.Relay)
	case addr.Relay != "":
		return "relay " + addr.Relay
	case len(addr.Direct) > 0:
		return fmt.Sprintf("%d direct addresses", len(addr.Direct))
	default:
		return "no relay and no direct addresses"
	}
}
