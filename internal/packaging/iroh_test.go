//go:build iroh

package packaging

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The wiring, end to end, on a build that actually links the archive:
// `go test -tags iroh ./internal/packaging/`.
//
// This is ROADMAP Gate B's first check — "in-process loopback dial" — reached
// through the same code path `allons doctor` uses, so a regression in either the
// provider or the probe fails here rather than in a support report. It cannot run
// in the default build, which is exactly why the untagged tests dial a fake: two
// tests, one property, and the property is covered whether or not the machine can
// link Rust.
func TestLoopbackOverIroh(t *testing.T) {
	p, ok := Native()
	if !ok {
		t.Fatal("built with -tags iroh and Native() reports no transport")
	}
	if p.Name() != "iroh" {
		t.Fatalf("Native() chose %q, want the built-in iroh provider", p.Name())
	}

	ctx, cancel := context.WithTimeout(context.Background(), DefaultLoopbackTimeout)
	defer cancel()

	c := loopbackCheck(ctx, Options{}, "v-under-test", "")
	if c.State != Pass {
		t.Fatalf("the live loopback dial did not pass: %+v", c)
	}
	// Relays are disabled for the probe, so a loopback dial that reports anything
	// but a direct path is not measuring what it claims to.
	if !strings.Contains(c.Detail, "path direct") {
		t.Errorf("the dial reported a path other than direct: %q", c.Detail)
	}
	// The pinned tag is what a transport bug report needs, and the provider has
	// no way to know it, so the manifest's value has to reach the line.
	if !strings.Contains(c.Detail, "v-under-test") {
		t.Errorf("the detail does not carry the pinned version: %q", c.Detail)
	}
}

// Two endpoints in one process is what `dev --replicas` needs, so a provider that
// can only open one is a blocking failure rather than a curiosity.
func TestIrohOpensTwoEndpointsAndAddressesThem(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	p := irohNative{}
	a, err := p.Endpoint(ctx)
	if err != nil {
		t.Fatalf("first endpoint: %v", err)
	}
	defer a.Close(ctx)
	b, err := p.Endpoint(ctx)
	if err != nil {
		t.Fatalf("second endpoint: %v", err)
	}
	defer b.Close(ctx)

	if a.EndpointID() == b.EndpointID() {
		t.Fatal("two endpoints share one identity, so a channel binding would prove nothing")
	}
	addr, err := p.Addr(ctx, b)
	if err != nil {
		t.Fatalf("the ticket round trip failed: %v", err)
	}
	if addr.Endpoint != b.EndpointID() {
		t.Errorf("the ticket resolved to %x, not to the endpoint that minted it", addr.Endpoint[:8])
	}
}
