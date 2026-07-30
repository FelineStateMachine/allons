//go:build !iroh

package iroh

import (
	"context"

	"github.com/FelineStateMachine/allons/local/transport"
)

// This is the default build: no cgo, no static archive, no Rust toolchain in
// anyone's path. `go build ./...` compiles it, and the price is that networking
// is absent rather than broken.
//
// Absent rather than broken is the point. A build that linked a stub which
// silently accepted dials and delivered nothing would let the fault matrix pass
// over a transport that does not transport, which is exactly the failure Gate B
// is written to catch.

// New reports [ErrUnavailable]: this binary was built without the `iroh` tag.
func New(ctx context.Context, opts Options) (transport.Transport, error) {
	// The ALPN is still validated, so a caller with a broken configuration gets
	// the same complaint from both builds rather than discovering it only on the
	// machine that has the archive.
	if _, err := opts.alpnBytes(); err != nil {
		return nil, err
	}
	return nil, ErrUnavailable
}

// ParseTicket reports [ErrUnavailable]: only the transport that minted a ticket
// parses it (DESIGN.md §9.5), and this build has no transport.
func ParseTicket(t transport.Ticket) (transport.Addr, error) {
	return transport.Addr{}, ErrUnavailable
}

// PathAddr reports nothing: this build creates no connections, so it holds none
// whose address it could name. The signature exists in both builds so that a
// caller compiles either way and learns the answer at run time, which is the
// same arrangement [New] and [ParseTicket] keep.
func PathAddr(c transport.Conn) (addr string, ok bool) { return "", false }

// Available reports whether this build can open an endpoint. `allons doctor`
// asks so it can say "built without networking" instead of reporting a
// connection failure that has nothing to do with the network.
func Available() bool { return false }
