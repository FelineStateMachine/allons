package packaging

import (
	"context"
	"sort"
	"sync"

	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/transport/iroh"
)

// The seam between `doctor` and the native transport.
//
// DESIGN.md §15.2 wants a *live* loopback dial: two endpoints in process, one
// dialing the other over the real iroh stack. The constraint is that this check
// must never be the reason the CLI cannot be built. `local/transport/iroh` keeps
// its implementation behind the `iroh` build tag and compiles either way — with
// the tag it links the static archive, without it every constructor returns
// ErrUnavailable — so the default provider below is a plain import, and a build
// with no archive in it reports "no native transport" instead of failing to
// link.
//
// [Register] exists for the other direction: a provider this package does not
// know about, chiefly a test's. It is what proves [Loopback] works before iroh is
// linkable, and it is the seam a second native stack would arrive through — the
// `quic-go` fallback ROADMAP Gate B names, for instance, which must be reachable
// without editing this file.
//
// The two are ordered deliberately: a registered provider wins over the built-in
// one, because a caller that installed a provider is answering a question about
// that provider.

// Provider is a native transport implementation, from `doctor`'s point of view.
//
// It is deliberately smaller than anything `sync` needs: two endpoints and the
// address of one of them is the whole requirement of a loopback dial, and asking
// for more would make the interface impossible to satisfy from a test.
type Provider interface {
	// Name is the stable key `--json` reports, e.g. "iroh".
	Name() string

	// Version is the upstream release this implementation binds, e.g. the
	// iroh-ffi tag. It appears in every diagnosis, because a transport bug
	// report without it cannot be reproduced.
	Version() string

	// Endpoint creates one live endpoint. `doctor` creates two and dials one
	// from the other. The caller closes it.
	Endpoint(ctx context.Context) (transport.Transport, error)

	// Addr returns how to reach t from another endpoint of the same
	// implementation. It is separate from Endpoint because a real transport
	// discovers its own addresses asynchronously, so "where am I reachable"
	// is a question with a later answer than "am I open".
	Addr(ctx context.Context, t transport.Transport) (transport.Addr, error)
}

var (
	// registryMu guards providers. A registration outlives the goroutine that
	// made it and `doctor` reads the list from another, so the lock is not
	// ceremony — the tests install and remove providers under `-race`.
	registryMu sync.Mutex
	providers  []Provider
)

// Register makes p available to `doctor`. It returns the undo, so a test can
// install a provider without leaking it into every test that runs after — a
// global registry whose entries are permanent makes the first test that touches
// it decide the outcome of the rest.
func Register(p Provider) (unregister func()) {
	registryMu.Lock()
	defer registryMu.Unlock()
	providers = append(providers, p)
	name := p.Name()
	return func() {
		registryMu.Lock()
		defer registryMu.Unlock()
		for i, q := range providers {
			if q.Name() == name {
				providers = append(providers[:i], providers[i+1:]...)
				return
			}
		}
	}
}

// Providers lists the registered implementations, by name, so that output does
// not depend on link order.
func Providers() []Provider {
	registryMu.Lock()
	defer registryMu.Unlock()
	out := append([]Provider(nil), providers...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Native returns the implementation `doctor` should dial over, and false when
// this build has none.
func Native() (Provider, bool) {
	// First by name rather than "the only one": two registered providers is a
	// build carrying two native stacks, and picking deterministically means the
	// report says which one it dialed.
	if all := Providers(); len(all) > 0 {
		return all[0], true
	}
	if iroh.Available() {
		return irohNative{}, true
	}
	return nil, false
}

// loopbackALPN is the ALPN the probe's endpoints speak.
//
// Deliberately not an application's: DESIGN.md §8.1 makes the ALPN the thing that
// stops two applications from offering each other operations neither can
// interpret, and a diagnostic that dialed a real workspace's ALPN could be
// accepted by a running replica on the same machine. This one is answered by
// nothing but another probe.
const loopbackALPN = "allons.doctor/loopback/1"

// irohNative is the built-in provider: the real transport when this binary was
// built with the `iroh` tag, and absent when it was not.
type irohNative struct{}

func (irohNative) Name() string { return "iroh" }

// Version returns "" rather than guessing. The endpoint cannot say which archive
// it was linked from, so the pinned tag comes from `checksums.json` — see
// checksumCheck, which reads it, and loopbackCheck, which prints it.
func (irohNative) Version() string { return "" }

// Endpoint opens a loopback-only endpoint with an ephemeral key.
//
// Every option here narrows what the probe can touch. `127.0.0.1:0` keeps it off
// the machine's real interfaces, relays are off so a direct path is the only path
// it can report, discovery is off so binding cannot block on the network, and the
// zero SecretKey means an ephemeral identity — a diagnostic must never bind the
// workspace's endpoint key, which is already in use by the running application.
func (irohNative) Endpoint(ctx context.Context) (transport.Transport, error) {
	return iroh.New(ctx, iroh.Options{
		ALPN:         loopbackALPN,
		BindAddr:     "127.0.0.1:0",
		DisableRelay: true,
	})
}

// Addr asks the endpoint for its own ticket and parses it back, which is the same
// path a pairing invitation takes (DESIGN.md §9.5) and therefore worth exercising
// here rather than reaching for internal state.
func (irohNative) Addr(ctx context.Context, t transport.Transport) (transport.Addr, error) {
	ticket, err := t.Ticket(ctx)
	if err != nil {
		return transport.Addr{}, err
	}
	return iroh.ParseTicket(ticket)
}
