// Package iroh implements [transport.Transport] over iroh-ffi: a real
// authenticated, encrypted, NAT-traversing QUIC endpoint.
//
// It is the only package in the framework permitted to reach the iroh bindings
// (DESIGN.md §2), and everything above it — `sync`, the session state machine,
// the whole fault matrix — talks to the interfaces in local/transport instead.
// That is not an aesthetic boundary. Gate B in ROADMAP.md exists because
// iroh-ffi on darwin/arm64 is an assumption until it is measured, and the
// boundary is what makes a failed measurement cost 0.1.0 rather than 0.0.x.
//
// # Two builds, deliberately
//
// The iroh implementation lives behind the `iroh` build tag. Without the tag
// the package still compiles, [New] and [ParseTicket] return
// [ErrUnavailable], and the default `go build ./...` needs no C archive, no
// linker flags, and no Rust toolchain. With `-tags iroh` the real endpoint is
// compiled and linked against the static archive in internal/irohffi
// (DESIGN.md §15.1).
//
// The tag is a v0.1-b measure, not the shipping shape. DESIGN.md §15.2 puts
// each platform's archive in its own Go module so the module cache handles
// download and integrity and no tag is needed; that is 0.1-c's work. Until
// those modules exist, a build tag is the only honest way to keep `go build
// ./...` green on a machine that has never seen cargo — and keeping it green is
// what stops a native-build failure from looking like a correctness failure.
//
// # What this package does not decide
//
// iroh authenticates the *connection*; HELLO's proof over the channel binding
// authenticates the *replica* (DESIGN.md §9.1). So nothing here consults
// membership, and a successful [Transport.Dial] means "bytes can flow", never
// "this peer may write to the workspace". The distinction is what lets an
// endpoint key rotate without touching membership, and it is why every dial
// failure below maps to [transport.ErrUnreachable] rather than to a refusal:
// refusals are semantic, they happen in HELLO, and DESIGN.md §8.3 backs off
// differently for each.
package iroh

import (
	"errors"
	"log/slog"
)

// ErrUnavailable is returned by [New] and [ParseTicket] when this binary was
// built without the `iroh` build tag, so no endpoint can exist.
//
// It is a distinct error rather than a panic because the caller that hits it is
// usually `allons doctor` or a test, and both want to report "this build has no
// networking" as a finding instead of dying.
var ErrUnavailable = errors.New("transport/iroh: built without the iroh build tag")

// Options configures an endpoint. Every field has a usable zero value except
// ALPN, which has none: two applications that shared an ALPN would offer each
// other operations neither could interpret (DESIGN.md §8.1).
type Options struct {
	// ALPN is the protocol identifier, `AppID + "/sync/1"` by default in
	// local.Config. Required.
	ALPN string

	// SecretKey is the iroh endpoint key from keys/endpoint.key
	// (DESIGN.md §9.1). A zero value means "generate an ephemeral one", which
	// is right for a loopback check and wrong for a workspace: a fresh
	// endpoint identity on every launch invalidates every ticket already
	// shared and every row in the `endpoints` hint table.
	SecretKey [32]byte

	// BindAddr is the local UDP address to bind, in host:port form. Empty means
	// iroh's default (all interfaces, ephemeral port).
	//
	// It constrains one socket, not the endpoint: "127.0.0.1:0" binds IPv4 to
	// loopback and *still* binds an IPv6 socket on all interfaces, so the
	// endpoint's ticket will advertise this machine's global IPv6 addresses
	// (docs/gate-b.md §4.7). What makes the in-process check in DESIGN.md §15.2
	// hermetic is DisableRelay plus Discovery off, not this field.
	BindAddr string

	// RelayURL overrides the relay set with a single relay. Empty keeps
	// whatever the preset configures.
	RelayURL string

	// DisableRelay removes relays entirely. A direct path is then the only
	// path, so this is how a test asserts that it measured hole punching or
	// loopback rather than a relay round trip — and how a caller says "this
	// machine must not talk to n0's infrastructure".
	DisableRelay bool

	// Logger receives the events that have no caller to return them to: an
	// inbound connection whose handshake failed, a datagram dropped for want of
	// queue space. Default: [slog.Default].
	//
	// These have to go somewhere. An inbound connection that fails its QUIC
	// handshake never reaches [transport.Transport.Accept], so without a log
	// the symptom is "the other device says it dialed and this one saw nothing"
	// — which is exactly the report DESIGN.md §15.2 built the loopback check to
	// stop having to guess about.
	Logger *slog.Logger

	// Discovery enables iroh's address-discovery services (DNS and pkarr).
	// Off by default: discovery reaches the network at bind time, which turns
	// an offline machine's endpoint creation into a slow failure, and every
	// address this framework needs already arrives in a ticket or the
	// `endpoints` hint table (DESIGN.md §6.1).
	Discovery bool
}

// alpnBytes is the ALPN as iroh wants it. Separated out so both builds agree on
// the validation, and so the empty-ALPN mistake is caught before any endpoint
// exists rather than at the first dial.
func (o Options) alpnBytes() ([]byte, error) {
	if o.ALPN == "" {
		return nil, errors.New("transport/iroh: Options.ALPN is required; " +
			"two applications sharing an ALPN would offer each other operations " +
			"neither can interpret")
	}
	return []byte(o.ALPN), nil
}

func (o Options) logger() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.Default()
}
