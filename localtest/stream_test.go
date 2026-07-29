package localtest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// Stream independence is the property DESIGN.md §8.2 builds the protocol on:
// QUIC streams are independently flow-controlled, so a 400 MB attachment
// transfer cannot head-of-line-block an ACK. A simulator that ran every stream
// through one ordered queue would satisfy [transport.Conn] exactly and destroy
// it silently, which is the worst kind of wrong — a green suite that no longer
// covers the thing it was written for.
func TestLargeTransferDoesNotDelayAnotherStream(t *testing.T) {
	t.Parallel()

	const (
		blobSize = 20_000
		capBPS   = 1_000 // twenty seconds of wire time for the blob
	)
	ctx := context.Background()

	p := newPair(t, 41)
	p.net.SetBandwidth(p.idA(), p.idB(), capBPS)

	// The blob goes first and gets the whole pipe for twenty virtual seconds.
	blob, err := p.ab.OpenUni(ctx)
	if err != nil {
		t.Fatalf("open blob stream: %v", err)
	}
	if _, err := blob.Write(bytes.Repeat([]byte{0xAB}, blobSize)); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	if err := blob.Close(); err != nil {
		t.Fatalf("close blob: %v", err)
	}

	// The ACK is opened after it and is three bytes long.
	ack, err := p.ab.OpenUni(ctx)
	if err != nil {
		t.Fatalf("open ack stream: %v", err)
	}
	if _, err := ack.Write([]byte("ack")); err != nil {
		t.Fatalf("write ack: %v", err)
	}
	if err := ack.Close(); err != nil {
		t.Fatalf("close ack: %v", err)
	}

	p.net.Run(second)

	first, err := p.ba.AcceptUni(pollCtx())
	if err != nil {
		t.Fatalf("accept first stream: %v", err)
	}
	sec, err := p.ba.AcceptUni(pollCtx())
	if err != nil {
		t.Fatalf("accept second stream: %v", err)
	}

	// One second in, the ACK is readable and the blob has not begun to land.
	// Asserted as a multiset so the test does not quietly depend on which
	// stream the accept queue happened to hand back first.
	got := []int{Buffered(first), Buffered(sec)}
	slices.Sort(got)
	if want := []int{0, 3}; !slices.Equal(got, want) {
		t.Fatalf("after 1s the streams hold %v bytes, want %v: the ACK is queued behind the blob",
			got, want)
	}

	if !p.net.RunUntilQuiescent(2 * minute) {
		t.Fatalf("the blob never finished\n%s", p.net.Diagnose(10))
	}
	total := 0
	for _, s := range []io.ReadCloser{first, sec} {
		b, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		total += len(b)
	}
	if total != blobSize+3 {
		t.Fatalf("read %d bytes in total, want %d", total, blobSize+3)
	}
}

// The same property stated exactly: an ACK sent alongside a twenty-second blob
// transfer arrives at precisely the moment it would have arrived on an idle
// link. Not "sooner than the blob" — identically, to the microsecond. "Cannot
// head-of-line-block" is a claim about equality, and measuring it as one is
// what stops a future shared-link-clock optimisation from passing.
func TestBlobDoesNotDelayAnAckByEvenOneTick(t *testing.T) {
	t.Parallel()

	ackDelivery := func(withBlob bool) time.Duration {
		t.Helper()
		ctx := context.Background()
		p := newPair(t, 42)
		p.net.SetBandwidth(p.idA(), p.idB(), 1_000)

		if withBlob {
			blob, err := p.ab.OpenUni(ctx)
			if err != nil {
				t.Fatalf("open blob: %v", err)
			}
			if _, err := blob.Write(bytes.Repeat([]byte{0xAB}, 20_000)); err != nil {
				t.Fatalf("write blob: %v", err)
			}
		}
		sendUni(t, p.ab, []byte("ack"))
		if !p.net.RunUntilQuiescent(2 * minute) {
			t.Fatalf("did not settle\n%s", p.net.Diagnose(10))
		}

		for _, e := range p.net.Trace() {
			if e.Kind == KindDeliver && e.Bytes == 3 {
				return e.At
			}
		}
		t.Fatal("the ACK was never delivered")
		return 0
	}

	alone := ackDelivery(false)
	alongside := ackDelivery(true)
	if alone != alongside {
		t.Fatalf("the ACK landed at t=%s alone but t=%s beside a blob; streams are sharing a clock",
			alone, alongside)
	}
}

// ── ordinary stream behaviour ───────────────────────────────────────────────

func TestBidirectionalStreamCarriesBothDirections(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	p := newPair(t, 43)

	client, err := p.ab.OpenBi(ctx)
	if err != nil {
		t.Fatalf("open bi: %v", err)
	}
	if _, err := client.Write([]byte("HELLO")); err != nil {
		t.Fatalf("write: %v", err)
	}
	p.net.RunUntilQuiescent(minute)

	server, err := p.ba.AcceptBi(pollCtx())
	if err != nil {
		t.Fatalf("accept bi: %v", err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(server, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != "HELLO" {
		t.Fatalf("server read %q", buf)
	}

	if _, err := server.Write([]byte("HELLO_ACK")); err != nil {
		t.Fatalf("server write: %v", err)
	}
	if err := server.CloseWrite(); err != nil {
		t.Fatalf("server CloseWrite: %v", err)
	}
	p.net.RunUntilQuiescent(minute)

	back, err := io.ReadAll(client)
	if err != nil {
		t.Fatalf("client read: %v", err)
	}
	if string(back) != "HELLO_ACK" {
		t.Fatalf("client read %q", back)
	}
}

// CloseWrite must arrive behind the bytes that preceded it, or a reader would
// see EOF before the last frame — the bug that turns a truncated batch into a
// silently short sync.
func TestCloseWriteArrivesAfterEverythingBeforeIt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	p := newPair(t, 44)
	p.net.SetReorderWindow(p.idA(), p.idB(), 300*time.Millisecond)

	w, err := p.ab.OpenUni(ctx)
	if err != nil {
		t.Fatalf("open uni: %v", err)
	}
	var want []byte
	for i := range 16 {
		chunk := bytes.Repeat([]byte{byte('a' + i)}, 8)
		if _, err := w.Write(chunk); err != nil {
			t.Fatalf("write: %v", err)
		}
		want = append(want, chunk...)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	p.net.RunUntilQuiescent(minute)

	if got := recvUni(t, p.ba); !bytes.Equal(got, want) {
		t.Fatalf("read %d bytes, want %d", len(got), len(want))
	}
}

func TestClosedConnectionRejectsWork(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	p := newPair(t, 45)

	if err := p.ab.CloseWith(transport.CloseNotAMember, "no membership certificate"); err != nil {
		t.Fatalf("CloseWith: %v", err)
	}
	if _, err := p.ab.OpenUni(ctx); !errors.Is(err, transport.ErrClosed) {
		t.Fatalf("OpenUni on a closed connection returned %v", err)
	}
	if err := p.ab.SendDatagram([]byte("hint")); !errors.Is(err, transport.ErrClosed) {
		t.Fatalf("SendDatagram on a closed connection returned %v", err)
	}
	// The peer is closed too, and the reason is in the trace — which is where a
	// test goes looking for "why", per DESIGN.md §8.3.
	if _, err := p.ba.AcceptUni(pollCtx()); !errors.Is(err, transport.ErrClosed) {
		t.Fatalf("the peer's connection survived the close: %v", err)
	}
	if tail := p.net.TraceTail(5); !strings.Contains(tail, "no membership certificate") {
		t.Fatalf("the close reason is not in the trace:\n%s", tail)
	}
}

func TestClosedEndpointRefusesDialAndAccept(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	p := newPair(t, 46)
	if err := p.b.Close(ctx); err != nil {
		t.Fatalf("close endpoint: %v", err)
	}

	if _, err := p.a.Dial(ctx, p.net.Addr(p.idB())); !errors.Is(err, transport.ErrUnreachable) {
		t.Fatalf("dialling a closed endpoint returned %v", err)
	}
	if _, err := p.b.Accept(pollCtx()); !errors.Is(err, transport.ErrClosed) {
		t.Fatalf("accepting on a closed endpoint returned %v", err)
	}
}

func TestTicketRoundTrips(t *testing.T) {
	t.Parallel()

	p := newPair(t, 47)
	tk, err := p.a.Ticket(context.Background())
	if err != nil {
		t.Fatalf("ticket: %v", err)
	}
	addr, err := ParseTicket(tk)
	if err != nil {
		t.Fatalf("parse ticket: %v", err)
	}
	if addr.Endpoint != p.idA() {
		t.Fatal("a ticket did not name the endpoint that minted it")
	}
	if _, err := ParseTicket("not-a-ticket"); err == nil {
		t.Fatal("a malformed ticket parsed")
	}
}

// ── diagnostics ─────────────────────────────────────────────────────────────

// The trace is half the value of the simulator (DESIGN.md §13.1), so its shape
// is pinned rather than left to drift.
func TestTraceReadsLikeTheDesignDocument(t *testing.T) {
	t.Parallel()

	p := newPair(t, 48)
	p.net.Partition(p.idA(), p.idB())
	sendUni(t, p.ab, []byte("hello"))
	p.net.Run(second)
	p.net.Heal(p.idA(), p.idB())
	p.net.RunUntilQuiescent(minute)

	all := strings.Join(p.net.TraceLines(), "\n")
	for _, want := range []string{
		"partition(alice,bob)",
		"heal(alice,bob)",
		"deliver alice→bob s1#0 5B",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("trace does not contain %q:\n%s", want, all)
		}
	}

	// TraceTail is newest first, as §13.1's "last events" block prints it.
	lines := strings.Split(strings.TrimRight(p.net.TraceTail(3), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("TraceTail(3) returned %d lines", len(lines))
	}
	events := p.net.Trace()
	if got, want := lines[0], events[len(events)-1].String(); got != want {
		t.Fatalf("TraceTail starts with %q, want the newest event %q", got, want)
	}

	diag := p.net.Diagnose(5)
	if !strings.Contains(diag, "ALLONS_SEED=48") {
		t.Fatalf("Diagnose does not name the seed:\n%s", diag)
	}
	if !strings.Contains(diag, "quiescent") {
		t.Fatalf("Diagnose does not report the scheduler state:\n%s", diag)
	}
}

func TestSeedFromEnvPrefersTheEnvironment(t *testing.T) {
	t.Setenv("ALLONS_SEED", "8813472")
	if got := SeedFromEnv(); got != 8813472 {
		t.Fatalf("SeedFromEnv returned %d", got)
	}
	t.Setenv("ALLONS_SEED", "")
	if SeedFromEnv() == 0 {
		t.Fatal("with no seed in the environment a random one should be chosen")
	}
}

// A blocked Accept must honour its context. Nothing in the simulator runs on a
// timer, so a caller waiting for a peer that will never dial has only the
// context to get out with.
func TestBlockedAcceptHonoursContextCancellation(t *testing.T) {
	t.Parallel()

	n := NewNet(49)
	a := n.Endpoint()
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		_, err := a.Accept(ctx)
		done <- err
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled Accept returned %v", err)
	}
}
