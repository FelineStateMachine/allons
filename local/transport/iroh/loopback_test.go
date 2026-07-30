//go:build iroh

package iroh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// Gate B's first check: an in-process loopback dial over the real iroh stack
// (ROADMAP.md "Gate B", DESIGN.md §15.2).
//
// Every test here runs two endpoints in one process with relays disabled and
// discovery off, so nothing in this file can pass by reaching the network. That
// is the point twice over: it is what makes the check runnable on a machine with
// no internet, and it is what makes a pass mean "the native stack works" rather
// than "n0's relay was up".
//
// These tests deliberately duplicate several of localtest's, against the same
// interface. That is not redundancy — it is the only way to find out that the
// simulator and the real transport disagree, and a disagreement there means the
// entire fault matrix has been validating behaviour the network does not have.

const (
	// testALPN is a per-run protocol identifier. Applications never share an
	// ALPN (DESIGN.md §8.1); neither should test packages.
	testALPN = "dev.allons.test/sync/1"

	// loopbackBind confines the IPv4 socket to the loopback interface. iroh also
	// binds an IPv6 socket on all interfaces, so this is not a hermetic sandbox
	// — with DisableRelay and Discovery off, though, nothing outside the process
	// is contacted.
	loopbackBind = "127.0.0.1:0"

	// settle bounds every wait in this file. Generous, because a failure here is
	// meant to read as "it did not work" and not as "the machine was busy"; a
	// real handshake on loopback is sub-millisecond.
	settle = 20 * time.Second
)

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), settle)
	t.Cleanup(cancel)
	return ctx
}

// newEndpoint binds one endpoint and closes it when the test ends.
func newEndpoint(t *testing.T, opts Options) transport.Transport {
	t.Helper()
	if opts.ALPN == "" {
		opts.ALPN = testALPN
	}
	if opts.BindAddr == "" {
		opts.BindAddr = loopbackBind
	}
	opts.DisableRelay = true
	// Warnings from the accept path would otherwise land on stderr and read like
	// test failures; routed through t.Log they are attributed to the test that
	// caused them.
	opts.Logger = slog.New(slog.NewTextHandler(testWriter{t}, nil))

	tr, err := New(context.Background(), opts)
	if err != nil {
		t.Fatalf("binding an endpoint: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), settle)
		defer cancel()
		if err := tr.Close(ctx); err != nil {
			t.Errorf("closing the endpoint: %v", err)
		}
	})
	return tr
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Logf("transport: %s", bytes.TrimRight(p, "\n"))
	return len(p), nil
}

// pair is two endpoints with one connection between them: out is the dialer's
// side, in is the side the listener accepted.
type pair struct {
	dialer, listener transport.Transport
	out, in          transport.Conn
}

// newPair performs the loopback dial itself, so every test below depends on it
// and a failure in it fails everything rather than being reported once.
func newPair(t *testing.T) pair {
	t.Helper()
	ctx := testCtx(t)

	listener := newEndpoint(t, Options{})
	dialer := newEndpoint(t, Options{})

	ticket, err := listener.Ticket(ctx)
	if err != nil {
		t.Fatalf("minting a ticket: %v", err)
	}
	addr, err := ParseTicket(ticket)
	if err != nil {
		t.Fatalf("parsing the ticket just minted: %v", err)
	}

	// Accepting concurrently with the dial, because DESIGN.md §8.3 has both
	// sides speak at once and a transport that required the listener to be
	// already parked in Accept could not support that.
	type accepted struct {
		conn transport.Conn
		err  error
	}
	inbound := make(chan accepted, 1)
	go func() {
		c, err := listener.Accept(ctx)
		inbound <- accepted{c, err}
	}()

	out, err := dialer.Dial(ctx, addr)
	if err != nil {
		t.Fatalf("dialing %s over loopback: %v", addr.Endpoint, err)
	}

	var in transport.Conn
	select {
	case a := <-inbound:
		if a.err != nil {
			t.Fatalf("accepting the loopback dial: %v", a.err)
		}
		in = a.conn
	case <-ctx.Done():
		t.Fatal("the dial succeeded but no connection was accepted")
	}
	return pair{dialer: dialer, listener: listener, out: out, in: in}
}

// GATE B, CHECK 1. Two endpoints in one process, a dial, and both sides agreeing
// on who the other is.
//
// The identity assertions are the substance. A transport that connected but
// reported the wrong remote endpoint would let HELLO's channel binding be
// computed over the wrong pair, and the proof would fail for a reason no message
// explains (DESIGN.md §8.1, §9.1).
func TestLoopbackDial(t *testing.T) {
	p := newPair(t)

	if got, want := p.out.Remote(), p.listener.EndpointID(); got != want {
		t.Errorf("the dialer's connection reports remote %x, want the listener's %x", got, want)
	}
	if got, want := p.in.Remote(), p.dialer.EndpointID(); got != want {
		t.Errorf("the accepted connection reports remote %x, want the dialer's %x", got, want)
	}
	if p.dialer.EndpointID() == p.listener.EndpointID() {
		t.Error("both endpoints have the same identity; the loopback dial connected to itself")
	}
}

// With relays disabled, a working connection can only be a direct one — so this
// asserts what DESIGN.md §14.1 forbids collapsing: the UI must be able to tell a
// direct path from one paying a relay round trip. A transport that reported
// "relay" here, or "none" while bytes flowed, would be lying to the inspector.
func TestLoopbackPathIsDirect(t *testing.T) {
	p := newPair(t)

	// Exchange something first: a path is only "selected" once it has carried
	// application data.
	roundTrip(t, p, []byte("ping"))

	info := p.out.Path()
	if info.Kind != transport.PathDirect {
		t.Errorf("path over loopback with relays disabled is %v, want direct", info.Kind)
	}
	if info.Migrations != 0 {
		t.Errorf("a connection that never moved reports %d migrations", info.Migrations)
	}
	// RTT is measured, not invented, so the only safe assertion is that it is not
	// negative and does not claim a value a loopback connection cannot have.
	if info.RTT < 0 || info.RTT > time.Second {
		t.Errorf("loopback RTT reported as %v", info.RTT)
	}
}

// A bidirectional stream must carry data both ways and terminate on a
// half-close, because that is how the control stream's request/response frames
// end: the reader learns a frame is complete by reaching EOF, not by being told a
// length in advance (DESIGN.md §8.2).
func TestBidirectionalStreamHalfCloseTerminatesTheRead(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)

	const request = "hello, are you a member"
	const response = "no, ask again in v0.2.0"

	out, err := p.out.OpenBi(ctx)
	if err != nil {
		t.Fatalf("open bidirectional stream: %v", err)
	}
	if _, err := out.Write([]byte(request)); err != nil {
		t.Fatalf("write request: %v", err)
	}
	if err := out.CloseWrite(); err != nil {
		t.Fatalf("half-close: %v", err)
	}

	in, err := p.in.AcceptBi(ctx)
	if err != nil {
		t.Fatalf("accept bidirectional stream: %v", err)
	}
	// io.ReadAll only returns because the half-close arrived as EOF. If
	// CloseWrite were a no-op this line would block until the test timed out,
	// which is the failure it is here to catch.
	got, err := io.ReadAll(in)
	if err != nil {
		t.Fatalf("read request: %v", err)
	}
	if string(got) != request {
		t.Errorf("read %q, want %q", got, request)
	}

	// The reverse direction must still be open after the peer half-closed.
	if _, err := in.Write([]byte(response)); err != nil {
		t.Fatalf("write response after the peer half-closed: %v", err)
	}
	if err := in.CloseWrite(); err != nil {
		t.Fatalf("half-close the response: %v", err)
	}
	back, err := io.ReadAll(out)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if string(back) != response {
		t.Errorf("read response %q, want %q", back, response)
	}
}

// Operation batches travel on unidirectional streams and have no trailer:
// end-of-stream *is* the frame boundary (DESIGN.md §8.2). So a receiver must see
// exactly the bytes written and then EOF, with no reply channel involved.
func TestUnidirectionalStreamDeliversABatchThenEOF(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)

	batch := bytes.Repeat([]byte("op"), 5000)

	w, err := p.out.OpenUni(ctx)
	if err != nil {
		t.Fatalf("open unidirectional stream: %v", err)
	}
	if _, err := w.Write(batch); err != nil {
		t.Fatalf("write batch: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close batch stream: %v", err)
	}

	r, err := p.in.AcceptUni(ctx)
	if err != nil {
		t.Fatalf("accept unidirectional stream: %v", err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read batch: %v", err)
	}
	if !bytes.Equal(got, batch) {
		t.Fatalf("read %d bytes, want the %d written", len(got), len(batch))
	}
}

// Stream independence is the property DESIGN.md §8.2 builds the protocol on: a
// 400 MB attachment transfer must not head-of-line-block an ACK. localtest
// asserts it against a simulated scheduler; this asserts it against real QUIC,
// which is the half that could have been wrong.
//
// The blob is larger than any per-stream receive window, and nobody reads it, so
// its writer is genuinely parked in flow control while the ACK round trip runs. A
// transport that multiplexed everything onto one ordered stream would satisfy
// [transport.Conn] exactly and deadlock here.
func TestAStalledTransferDoesNotBlockAnAck(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)

	const blobSize = 32 << 20

	blob, err := p.out.OpenUni(ctx)
	if err != nil {
		t.Fatalf("open blob stream: %v", err)
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := blob.Write(bytes.Repeat([]byte{0xAB}, blobSize))
		if err == nil {
			err = blob.Close()
		}
		wrote <- err
	}()

	// The receiver takes the blob stream and reads none of it, which is what
	// stalls the writer.
	pending, err := p.in.AcceptUni(ctx)
	if err != nil {
		t.Fatalf("accept blob stream: %v", err)
	}

	// The ACK goes over its own stream while the blob is undrained.
	ack, err := p.out.OpenBi(ctx)
	if err != nil {
		t.Fatalf("open ack stream: %v", err)
	}
	if _, err := ack.Write([]byte("ack")); err != nil {
		t.Fatalf("write ack: %v", err)
	}
	if err := ack.CloseWrite(); err != nil {
		t.Fatalf("half-close ack: %v", err)
	}

	served, err := p.in.AcceptBi(ctx)
	if err != nil {
		t.Fatalf("accept ack stream: %v", err)
	}
	got, err := io.ReadAll(served)
	if err != nil {
		t.Fatalf("read ack behind a stalled 32 MiB transfer: %v", err)
	}
	if string(got) != "ack" {
		t.Fatalf("read %q on the ack stream, want %q", got, "ack")
	}

	// The blob's writer must still be parked. If it had finished, the whole
	// transfer fit in a buffer and this test measured nothing about
	// head-of-line blocking — a green result that no longer covers its subject.
	select {
	case err := <-wrote:
		t.Fatalf("the %d-byte transfer completed with no reader (err=%v); it was buffered "+
			"rather than flow-controlled, so this test no longer proves stream independence",
			blobSize, err)
	default:
	}

	// And it must complete once drained, so the stall was backpressure and not a
	// break.
	n, err := io.Copy(io.Discard, pending)
	if err != nil {
		t.Fatalf("drain blob: %v", err)
	}
	if n != blobSize {
		t.Errorf("drained %d bytes of the %d written", n, blobSize)
	}
	if err := <-wrote; err != nil {
		t.Errorf("the stalled writer failed once drained: %v", err)
	}
}

// A datagram carries exactly one thing — a hint that a head moved — and dropping
// every one of them must cost latency and nothing else (DESIGN.md §8.2).
func TestDatagramHintCrossesTheConnection(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)

	hint := []byte("head_bumped")
	if err := p.out.SendDatagram(hint); err != nil {
		t.Fatalf("send datagram: %v", err)
	}
	got, err := p.in.RecvDatagram(ctx)
	if err != nil {
		t.Fatalf("receive datagram: %v", err)
	}
	if !bytes.Equal(got, hint) {
		t.Errorf("received %q, want %q", got, hint)
	}
}

// An oversize datagram is refused rather than fragmented, and refused with a
// distinguishable error: the caller's correct response is to drop the hint, and
// it can only choose that branch if this does not look like a dead connection
// (DESIGN.md §8.2).
func TestAnOversizeDatagramIsRefusedNotFragmented(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)

	// Far above any conceivable path MTU, and above MaxFrame too, so this cannot
	// accidentally be a size the path supports.
	if err := p.out.SendDatagram(make([]byte, 2<<20)); !errors.Is(err, transport.ErrTooLarge) {
		t.Fatalf("sending a 2 MiB datagram returned %v, want ErrTooLarge", err)
	}

	// The connection must still work afterwards: a refusal is not a failure.
	small := []byte("still here")
	if err := p.out.SendDatagram(small); err != nil {
		t.Fatalf("send datagram after a refusal: %v", err)
	}
	got, err := p.in.RecvDatagram(ctx)
	if err != nil {
		t.Fatalf("receive datagram after a refusal: %v", err)
	}
	if !bytes.Equal(got, small) {
		t.Errorf("received %q, want %q", got, small)
	}
}

// DESIGN.md §8.3 requires a closing peer to say *why*, so the UI shows a reason
// instead of a timeout. The code and the reason are QUIC application-close fields,
// so this reads them back off the receiving connection — which is the only place
// that proves they crossed the wire rather than being formatted locally.
func TestCloseWithCarriesTheReasonToThePeer(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)

	const reason = "this device is not a member of that workspace"
	if err := p.out.CloseWith(transport.CloseNotAMember, reason); err != nil {
		t.Fatalf("close with a reason: %v", err)
	}

	// The peer notices asynchronously; poll rather than sleep on a fixed guess.
	remote := p.in.(*conn)
	var got *string
	for ctx.Err() == nil {
		if got = remote.raw.CloseReason(); got != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got == nil {
		t.Fatal("the peer never observed the connection closing")
	}
	if !bytes.Contains([]byte(*got), []byte(reason)) {
		t.Errorf("the peer sees close reason %q, which does not carry %q", *got, reason)
	}

	// And the closed side reports ErrClosed rather than parking, because a
	// session that waited here would never reach its backoff (DESIGN.md §8.3).
	if _, err := p.out.OpenBi(ctx); !errors.Is(err, transport.ErrClosed) {
		t.Errorf("opening a stream on a closed connection returned %v, want ErrClosed", err)
	}
}

// A peer with no relay, no direct address, and no discovery cannot be reached,
// and that must come back as [transport.ErrUnreachable] — the error DESIGN.md
// §8.3 backs off gently on. Reporting it as anything else would make a stale row
// in the `endpoints` hint table look like a semantic rejection and back off hard.
func TestDialingAnUnaddressablePeerIsUnreachable(t *testing.T) {
	dialer := newEndpoint(t, Options{})
	ctx := testCtx(t)

	// A well-formed endpoint identity that is nobody: a real key, so this tests
	// reachability rather than parsing.
	other := newEndpoint(t, Options{})
	_, err := dialer.Dial(ctx, transport.Addr{Endpoint: other.EndpointID()})
	if !errors.Is(err, transport.ErrUnreachable) {
		t.Fatalf("dialing an endpoint with no address returned %v, want ErrUnreachable", err)
	}
	// The message must say what it had to work with, or the report is
	// "unreachable" with no way to tell a network fault from an empty hint row.
	if !bytes.Contains([]byte(err.Error()), []byte("no relay and no direct addresses")) {
		t.Errorf("the error does not say the address was empty: %v", err)
	}
}

// A cancelled context must return promptly, because the FFI call underneath
// cannot be cancelled and DESIGN.md §16.4 gives the whole shutdown 10 seconds.
func TestDialHonoursContextCancellation(t *testing.T) {
	dialer := newEndpoint(t, Options{})
	target := newEndpoint(t, Options{})
	ctx := testCtx(t)

	ticket, err := target.Ticket(ctx)
	if err != nil {
		t.Fatalf("minting a ticket: %v", err)
	}
	addr, err := ParseTicket(ticket)
	if err != nil {
		t.Fatalf("parsing a ticket: %v", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, err := dialer.Dial(cancelled, addr); !errors.Is(err, context.Canceled) {
		t.Fatalf("dialing with a cancelled context returned %v, want context.Canceled", err)
	}
	// A generous bound: the assertion is "it did not wait for the network", not a
	// latency measurement.
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("a cancelled dial took %v to return", elapsed)
	}
}

// A closed endpoint must refuse every operation with [transport.ErrClosed]
// rather than blocking, and Close must be safe to call twice — `App.Close`
// unwinds through several layers and none of them should have to know whether an
// earlier one already got there (DESIGN.md §16.4).
func TestAClosedEndpointRefusesEverything(t *testing.T) {
	ctx := testCtx(t)

	tr, err := New(context.Background(), Options{
		ALPN: testALPN, BindAddr: loopbackBind, DisableRelay: true,
	})
	if err != nil {
		t.Fatalf("binding an endpoint: %v", err)
	}
	if err := tr.Close(ctx); err != nil {
		t.Fatalf("closing the endpoint: %v", err)
	}
	if err := tr.Close(ctx); err != nil {
		t.Errorf("closing a closed endpoint returned %v, want nil", err)
	}

	if _, err := tr.Accept(ctx); !errors.Is(err, transport.ErrClosed) {
		t.Errorf("Accept on a closed endpoint returned %v, want ErrClosed", err)
	}
	if _, err := tr.Ticket(ctx); !errors.Is(err, transport.ErrClosed) {
		t.Errorf("Ticket on a closed endpoint returned %v, want ErrClosed", err)
	}
	if _, err := tr.Dial(ctx, transport.Addr{Endpoint: tr.EndpointID()}); !errors.Is(err, transport.ErrClosed) {
		t.Errorf("Dial on a closed endpoint returned %v, want ErrClosed", err)
	}
}

// Close must be bounded by its context.
//
// DESIGN.md §16.4 gives the whole shutdown sequence 10 s across every peer
// session, and a graceful goodbye inside one endpoint is not worth all of it. The
// scenario here is the one with the most to wait for: a dial abandoned by a
// cancelled context, still in flight toward an address that never answers, so the
// pumps this Close joins are parked in FFI calls that have not returned.
//
// Measured, this completes in well under the budget (docs/gate-b.md §4.6), so
// what the test guards is the bound rather than the duration — an implementation
// that dropped the ctx select would keep passing everything else in this file.
func TestCloseIsBoundedByItsContext(t *testing.T) {
	dialer, err := New(context.Background(), Options{
		ALPN: testALPN, BindAddr: loopbackBind, DisableRelay: true,
	})
	if err != nil {
		t.Fatalf("binding an endpoint: %v", err)
	}
	t.Cleanup(func() { _ = dialer.Close(context.Background()) })

	// A real endpoint identity at an address that black-holes: 192.0.2.0/24 is
	// RFC 5737's documentation range, so the packets are dropped rather than
	// refused and the attempt cannot resolve until QUIC's own handshake timeout.
	// A closed local port would be answered immediately by ICMP and would race
	// against how fast a loopback handshake completes, which is not a test.
	nobody := newEndpoint(t, Options{})
	stuck := transport.Addr{
		Endpoint: nobody.EndpointID(),
		Direct:   []string{"192.0.2.1:443"},
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := dialer.Dial(cancelled, stuck); !errors.Is(err, context.Canceled) {
		t.Fatalf("the abandoned dial returned %v, want context.Canceled", err)
	}

	const budget = 250 * time.Millisecond
	short, stop := context.WithTimeout(context.Background(), budget)
	defer stop()
	start := time.Now()
	err = dialer.Close(short)
	elapsed := time.Since(start)

	// Either it finished inside the budget or it reported that it did not. What it
	// must not do is take longer than the budget and claim success.
	if elapsed > 10*budget {
		t.Fatalf("Close took %v against a %v context; the graceful wait is not bounded",
			elapsed, budget)
	}
	if elapsed > budget && err == nil {
		t.Errorf("Close returned nil after %v, past its %v budget: a caller cannot "+
			"tell it needs to hard-close", elapsed, budget)
	}
}

// A ticket is opaque, and the only property that matters is that it survives the
// round trip with the endpoint identity and a way to reach it intact
// (DESIGN.md §9.5).
func TestTicketRoundTripsThroughAnOpaqueString(t *testing.T) {
	tr := newEndpoint(t, Options{})
	ctx := testCtx(t)

	ticket, err := tr.Ticket(ctx)
	if err != nil {
		t.Fatalf("minting a ticket: %v", err)
	}
	addr, err := ParseTicket(ticket)
	if err != nil {
		t.Fatalf("parsing the ticket just minted: %v", err)
	}
	if addr.Endpoint != tr.EndpointID() {
		t.Errorf("the ticket names endpoint %x, want %x", addr.Endpoint, tr.EndpointID())
	}
	if len(addr.Direct) == 0 {
		t.Error("the ticket carries no direct addresses, so a peer on the same LAN " +
			"could only reach this endpoint through a relay")
	}
	if _, err := ParseTicket("not a ticket"); err == nil {
		t.Error("ParseTicket accepted a string that is not a ticket")
	}
}

// An endpoint speaking a different ALPN must not connect, because two
// applications that shared one would offer each other operations neither can
// interpret (DESIGN.md §8.1). The failure has to be at connection time — a
// version of this that let the connection up and quarantined the operations
// afterwards would look like data corruption.
func TestADifferentALPNCannotConnect(t *testing.T) {
	listener := newEndpoint(t, Options{ALPN: "dev.allons.test/sync/1"})
	stranger := newEndpoint(t, Options{ALPN: "dev.other.app/sync/1"})
	ctx := testCtx(t)

	ticket, err := listener.Ticket(ctx)
	if err != nil {
		t.Fatalf("minting a ticket: %v", err)
	}
	addr, err := ParseTicket(ticket)
	if err != nil {
		t.Fatalf("parsing a ticket: %v", err)
	}

	_, err = stranger.Dial(ctx, addr)
	if err == nil {
		t.Fatal("an endpoint with a different ALPN connected")
	}
	if !errors.Is(err, transport.ErrUnreachable) {
		t.Errorf("the refused dial returned %v, want ErrUnreachable", err)
	}
	// The refusal must carry iroh's own reason, not just our wrapper.
	//
	// uniffi-bindgen-go renders an error object's Error() as the constant string
	// "IrohError" and discards the message (docs/gate-b.md), so this is a
	// regression guard: without the workaround in detail(), every connection
	// failure the inspector shows would name no cause at all.
	if bytes.Contains([]byte(err.Error()), []byte("IrohError")) {
		t.Errorf("the refused dial reports no cause, only the binding's placeholder: %v", err)
	}
	if !bytes.Contains([]byte(err.Error()), []byte("protocol")) {
		t.Errorf("the refused dial does not say the protocol was the problem: %v", err)
	}

	// And nothing arrived on the listener's accept queue.
	short, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := listener.Accept(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the listener accepted something after an ALPN mismatch: %v", err)
	}
}

// roundTrip exchanges one message over a bidirectional stream, which is what
// gives a connection a *selected* path to report.
func roundTrip(t *testing.T, p pair, msg []byte) {
	t.Helper()
	ctx := testCtx(t)

	out, err := p.out.OpenBi(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := out.Write(msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := out.CloseWrite(); err != nil {
		t.Fatalf("half-close: %v", err)
	}
	in, err := p.in.AcceptBi(ctx)
	if err != nil {
		t.Fatalf("accept stream: %v", err)
	}
	got, err := io.ReadAll(in)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("read %q, want %q", got, msg)
	}
	if err := in.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
