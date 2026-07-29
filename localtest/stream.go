package localtest

import (
	"io"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// pipe is one direction of one stream: a send side owned by src and a receive
// side owned by dst.
//
// Every stream gets its own pipe, and every pipe its own transmission clock.
// That is the load-bearing detail of this file. DESIGN.md §8.2's argument for
// putting operation batches on unidirectional streams is that QUIC streams are
// independently flow-controlled, so a 400 MB attachment cannot
// head-of-line-block an ACK. A simulator that ran every stream through one
// ordered queue, or serialised them all against one link clock, would satisfy
// [transport.Conn] exactly and quietly delete the property the protocol is
// built on. So: bytes on one pipe never delay bytes on another, and only
// reassembly within a pipe is ordered.
type pipe struct {
	net      *Net
	id       uint64
	src, dst *conn

	// send side
	sendSeq uint64
	// busyUntil is when this stream finishes putting its queued bytes on the
	// wire. Per pipe, never shared.
	busyUntil  time.Duration
	sendClosed bool

	// receive side. Reassembly is by chunk sequence rather than byte offset so
	// that a corrupting link may change a chunk's length without tearing a hole
	// in the stream that nothing could ever fill.
	nextRecv   uint64
	pending    map[uint64]chunk
	buf        []byte
	finFlushed bool
	readClosed bool

	// dead means the connection under this stream went away.
	dead bool
}

type chunk struct {
	seq     uint64
	payload []byte
	fin     bool
}

func (n *Net) newPipe(id uint64, src, dst *conn) *pipe {
	p := &pipe{net: n, id: id, src: src, dst: dst, pending: make(map[uint64]chunk)}
	src.pipes = append(src.pipes, p)
	dst.pipes = append(dst.pipes, p)
	return p
}

func (p *pipe) from() transport.EndpointID { return p.src.local.id }
func (p *pipe) to() transport.EndpointID   { return p.dst.local.id }

// write buffers bytes and schedules their transmission. It never blocks: the
// send side of a QUIC stream accepts what fits in its window, and a partitioned
// link makes bytes late rather than rejected.
func (p *pipe) write(b []byte) (int, error) {
	n := p.net
	n.mu.Lock()
	defer n.mu.Unlock()

	if p.dead || p.src.closed {
		return 0, transport.ErrClosed
	}
	if p.sendClosed {
		return 0, transport.ErrClosed
	}
	if len(b) == 0 {
		return 0, nil
	}
	p.enqueueLocked(append([]byte(nil), b...), false)
	return len(b), nil
}

// closeWrite half-closes: it sends a final marker behind everything already
// queued, so the reader sees EOF after the last byte and not before.
func (p *pipe) closeWrite() error {
	n := p.net
	n.mu.Lock()
	defer n.mu.Unlock()
	if p.sendClosed {
		return nil
	}
	p.sendClosed = true
	if p.dead || p.src.closed {
		return transport.ErrClosed
	}
	p.enqueueLocked(nil, true)
	return nil
}

func (p *pipe) closeRead() {
	n := p.net
	n.mu.Lock()
	defer n.mu.Unlock()
	p.readClosed = true
	n.broadcastLocked()
}

// enqueueLocked charges the payload against this stream's own transmission
// clock and schedules the attempt. Callers hold mu.
func (p *pipe) enqueueLocked(payload []byte, fin bool) {
	n := p.net
	l := n.linkLocked(p.from(), p.to())

	start := max(n.now, p.busyUntil)
	p.busyUntil = start + l.serialize(len(payload))

	pk := &packet{
		kind:    pktData,
		from:    p.from(),
		to:      p.to(),
		pipe:    p,
		dst:     p.dst,
		seq:     p.sendSeq,
		payload: payload,
		fin:     fin,
	}
	p.sendSeq++
	n.at(p.busyUntil-n.now, "transmit", func() { n.transmitLocked(pk, 0) })
}

// deliverLocked hands an arrived chunk to reassembly and reports whether it was
// new. Out-of-order chunks wait; duplicates are discarded, which is what makes
// a link with a duplication rate invisible to a stream reader and visible only
// in the trace.
func (p *pipe) deliverLocked(c chunk) bool {
	if c.seq < p.nextRecv {
		return false
	}
	if _, seen := p.pending[c.seq]; seen {
		return false
	}
	p.pending[c.seq] = c
	for {
		next, ok := p.pending[p.nextRecv]
		if !ok {
			return true
		}
		delete(p.pending, p.nextRecv)
		p.nextRecv++
		if next.fin {
			p.finFlushed = true
			return true
		}
		p.buf = append(p.buf, next.payload...)
	}
}

// read blocks until bytes are available, the writer half-closed, or the
// connection died.
//
// It takes no context because [transport.Stream] is an [io.ReadWriteCloser]. A
// read that blocks forever because the caller never ran the scheduler is the
// same bug as a read on a socket nobody is writing to, and it reports itself
// the same way.
func (p *pipe) read(b []byte) (int, error) {
	n := p.net
	n.mu.Lock()
	for {
		if len(p.buf) > 0 {
			k := copy(b, p.buf)
			p.buf = p.buf[k:]
			n.mu.Unlock()
			return k, nil
		}
		if p.finFlushed {
			n.mu.Unlock()
			return 0, io.EOF
		}
		if p.readClosed || p.dead || p.dst.closed {
			n.mu.Unlock()
			return 0, transport.ErrClosed
		}
		wake := n.waitLocked()
		n.mu.Unlock()
		<-wake
		n.mu.Lock()
	}
}

// buffered reports how many bytes are readable right now, without blocking.
func (p *pipe) buffered() int {
	n := p.net
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(p.buf)
}

// biStream is a bidirectional stream: the control stream, a blob transfer, a
// snapshot transfer (DESIGN.md §8.2).
type biStream struct {
	w, r *pipe
}

var _ transport.Stream = (*biStream)(nil)

func (s *biStream) Read(b []byte) (int, error)  { return s.r.read(b) }
func (s *biStream) Write(b []byte) (int, error) { return s.w.write(b) }
func (s *biStream) CloseWrite() error           { return s.w.closeWrite() }

func (s *biStream) Close() error {
	err := s.w.closeWrite()
	s.r.closeRead()
	return err
}

// uniWriter is the sending half of a unidirectional stream — one batch run of
// operations, with no reply expected on it.
type uniWriter struct{ p *pipe }

var _ io.WriteCloser = (*uniWriter)(nil)

func (w *uniWriter) Write(b []byte) (int, error) { return w.p.write(b) }
func (w *uniWriter) Close() error                { return w.p.closeWrite() }

// uniReader is the receiving half of a unidirectional stream.
type uniReader struct{ p *pipe }

var _ io.ReadCloser = (*uniReader)(nil)

func (r *uniReader) Read(b []byte) (int, error) { return r.p.read(b) }

func (r *uniReader) Close() error {
	r.p.closeRead()
	return nil
}

// Buffered reports how many bytes have arrived on a stream and not yet been
// read.
//
// It exists for tests that need to assert on delivery without consuming it —
// "did anything cross while partitioned" is a question a blocking Read cannot
// ask.
func Buffered(s any) int {
	switch v := s.(type) {
	case *biStream:
		return v.r.buffered()
	case *uniReader:
		return v.p.buffered()
	case *uniWriter:
		return v.p.buffered()
	}
	return 0
}
