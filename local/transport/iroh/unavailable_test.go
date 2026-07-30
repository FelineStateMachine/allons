//go:build !iroh

package iroh

import (
	"context"
	"errors"
	"testing"
)

// The default build must fail to produce a transport, and it must fail in a way
// a caller can tell apart from a broken configuration.
//
// That distinction is the whole reason [ErrUnavailable] is a sentinel: `allons
// doctor` reports "this build has no networking" and "your ALPN is empty" as
// different findings with different remedies, and it can only do that if the
// capability check does not swallow the validation.
func TestWithoutTheTagNoEndpointExists(t *testing.T) {
	t.Parallel()

	tr, err := New(context.Background(), Options{ALPN: "dev.example.app/sync/1"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("New on a build without the iroh tag returned %v, want ErrUnavailable", err)
	}
	// A non-nil interface holding a nil pointer would let a caller reach a
	// method and crash instead of reading the error, so the absence has to be
	// visible in the value as well as in the error.
	if tr != nil {
		t.Fatalf("New returned a non-nil Transport alongside %v", err)
	}
	if Available() {
		t.Fatal("Available reports true on a build where New cannot succeed")
	}
}

// A misconfiguration is diagnosed by both builds, so an author does not learn
// about it only on the one machine that has the static archive.
func TestConfigurationIsCheckedBeforeCapability(t *testing.T) {
	t.Parallel()

	_, err := New(context.Background(), Options{})
	if err == nil {
		t.Fatal("New accepted an empty ALPN")
	}
	if errors.Is(err, ErrUnavailable) {
		t.Fatalf("an empty ALPN was reported as ErrUnavailable (%v); the two have "+
			"different remedies and must not collapse", err)
	}
}

// Tickets are opaque, and only the transport that minted one parses it
// (DESIGN.md §9.5). Without an endpoint there is nothing to parse against, so
// pairing must refuse rather than half-succeed on a ticket it cannot resolve.
func TestWithoutTheTagTicketsDoNotParse(t *testing.T) {
	t.Parallel()

	addr, err := ParseTicket("endpoint-ticket-of-some-kind")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ParseTicket returned %v, want ErrUnavailable", err)
	}
	if !addr.Endpoint.IsZero() || addr.Relay != "" || len(addr.Direct) != 0 {
		t.Fatalf("ParseTicket returned address hints (%+v) with an error", addr)
	}
}
