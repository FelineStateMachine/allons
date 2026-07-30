//go:build iroh

package iroh

import (
	"io"
	"math"

	"github.com/FelineStateMachine/allons/internal/irohffi"
	"github.com/FelineStateMachine/allons/local/transport"
)

// Streams, and the one place iroh's shape and Go's disagree.
//
// io.Reader is "fill this buffer"; iroh-ffi's RecvStream.read is "allocate a
// buffer of this size, read into it, hand it back". So every Read allocates on
// the Rust side and copies once on the way out. That is a real cost on the
// operations path — a 1 MiB frame read through a 32 KiB bufio window is 32
// allocations — and it is a cost the framing layer already amortises, because
// `sync` reads through a buffered reader rather than byte by byte.
//
// It is not worth a Rust-side change. The alternative shape, "read into a caller
// buffer", cannot cross UniFFI without an out-parameter it does not model, and
// paying one copy is a better trade than forking the bindings for it.

// biStream is a bidirectional stream: [transport.Stream].
type biStream struct {
	send *irohffi.SendStream
	recv *irohffi.RecvStream
}

var _ transport.Stream = (*biStream)(nil)

func newBiStream(s *irohffi.BiStream) *biStream {
	// The halves are taken out immediately and the pair handle released. iroh's
	// BiStream is only a carrier for the two, and holding it would keep a third
	// FFI object alive for the stream's whole life for no reason.
	defer s.Destroy()
	return &biStream{send: s.Send(), recv: s.Recv()}
}

func (s *biStream) Read(p []byte) (int, error)  { return read(s.recv, p) }
func (s *biStream) Write(p []byte) (int, error) { return write(s.send, p) }

// CloseWrite half-closes, signalling end of data while still reading. This is
// what makes a request/response exchange on one bidirectional stream terminate:
// the reader sees EOF and knows the frame is complete, rather than waiting for a
// length it has to be told in advance.
func (s *biStream) CloseWrite() error {
	if err := s.send.Finish(); err != nil {
		return broken("finish stream", err)
	}
	return nil
}

// Close ends both directions.
//
// Both halves are attempted even if the first fails, and the first error is the
// one returned. Skipping the read half after a write error would leave the peer
// writing into a stream nobody will ever read, which QUIC only resolves when its
// flow-control window fills — a stall rather than an error.
func (s *biStream) Close() error {
	ferr := s.send.Finish()
	serr := s.recv.Stop(uint64(transport.CloseNormal))
	switch {
	case ferr != nil && !gone(ferr):
		return broken("finish stream", ferr)
	case serr != nil && !gone(serr):
		return broken("stop stream", serr)
	}
	return nil
}

// sendStream is the write half of a unidirectional stream: [io.WriteCloser].
type sendStream struct{ send *irohffi.SendStream }

var _ io.WriteCloser = (*sendStream)(nil)

func (s *sendStream) Write(p []byte) (int, error) { return write(s.send, p) }

// Close finishes the stream, which is how the receiver learns the batch ended.
// An operations batch has no trailer, so end-of-stream *is* the frame boundary
// (DESIGN.md §8.2).
func (s *sendStream) Close() error {
	if err := s.send.Finish(); err != nil && !gone(err) {
		return broken("finish stream", err)
	}
	return nil
}

// recvStream is the read half of a unidirectional stream: [io.ReadCloser].
type recvStream struct{ recv *irohffi.RecvStream }

var _ io.ReadCloser = (*recvStream)(nil)

func (s *recvStream) Read(p []byte) (int, error) { return read(s.recv, p) }

// Close stops the stream, telling the sender to abandon what it has not sent.
// That is the correct signal for a receiver that has stopped caring — a silent
// drop would leave the sender's flow-control window filling until it stalled.
func (s *recvStream) Close() error {
	if err := s.recv.Stop(uint64(transport.CloseNormal)); err != nil && !gone(err) {
		return broken("stop stream", err)
	}
	return nil
}

// read implements [io.Reader] over iroh's allocate-and-return read.
func read(r *irohffi.RecvStream, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	limit := len(p)
	if limit > math.MaxInt32 {
		limit = math.MaxInt32
	}
	b, err := r.Read(uint32(limit))
	if err != nil {
		// A stream that ends because the connection went away is not a clean
		// end-of-data, and must not be reported as one: io.EOF would tell the
		// framing layer that a truncated frame was complete.
		if gone(err) {
			return 0, transport.ErrClosed
		}
		return 0, broken("read stream", err)
	}
	// iroh signals end-of-stream as a zero-length read against a non-zero
	// request, which is exactly [io.Reader]'s EOF condition.
	if len(b) == 0 {
		return 0, io.EOF
	}
	return copy(p, b), nil
}

// write implements [io.Writer]. WriteAll rather than Write: a short write is not
// something any caller here wants to handle, and QUIC's flow control is what
// makes waiting for the rest correct rather than a stall (DESIGN.md §8.4).
func write(s *irohffi.SendStream, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := s.WriteAll(p); err != nil {
		if gone(err) {
			return 0, transport.ErrClosed
		}
		return 0, broken("write stream", err)
	}
	return len(p), nil
}
