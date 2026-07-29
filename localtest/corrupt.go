package localtest

import "fmt"

// CorruptMode is how a link mutates the bytes it carries — DESIGN.md §13.2's
// "Corrupt / malicious frames" row.
//
// What this exists to prove is narrow and important: that the receiver
// *verifies* rather than trusts. A decoder that survives a bitflip because the
// flipped byte happened to be padding has not been tested; one that rejects a
// truncated frame, refuses an oversize one, and discards a replay has. These
// are the modes that feed §13.4's `FuzzFrameDecode`.
type CorruptMode int

const (
	// CorruptNone leaves bytes alone.
	CorruptNone CorruptMode = iota
	// CorruptBitflip flips one bit somewhere in the payload. The frame is the
	// right length and the wrong content, which is the case a length check
	// cannot catch and a signature must.
	CorruptBitflip
	// CorruptTruncate cuts the payload short. A decoder that reads a declared
	// length and then trusts the buffer to hold it fails here.
	CorruptTruncate
	// CorruptOversize appends junk. A decoder that ignores trailing bytes
	// rather than rejecting them accepts a frame nobody signed.
	CorruptOversize
	// CorruptReplayAll delivers every packet twice, deterministically. This is
	// the explicit replay mode §13.2 lists beside the probabilistic duplication
	// rate: replay is an attack, not a coin flip, and it should be reachable
	// without waiting for a probability to land.
	CorruptReplayAll
)

// String names the mode, for the trace.
func (m CorruptMode) String() string {
	switch m {
	case CorruptBitflip:
		return "bitflip"
	case CorruptTruncate:
		return "truncate"
	case CorruptOversize:
		return "oversize"
	case CorruptReplayAll:
		return "replay"
	default:
		return "none"
	}
}

// applyCorruption mutates a payload on arrival and describes what it did, so
// the trace says which byte moved rather than leaving the reader to diff two
// buffers. Callers hold mu; the draws come from the seeded generator, so the
// same seed corrupts the same bytes.
func (n *Net) applyCorruption(mode CorruptMode, b []byte) ([]byte, string) {
	switch mode {
	case CorruptBitflip:
		if len(b) == 0 {
			return b, ""
		}
		out := append([]byte(nil), b...)
		i := n.rng.IntN(len(out))
		bit := n.rng.IntN(8)
		out[i] ^= 1 << uint(bit)
		return out, fmt.Sprintf("bitflip@%d.%d", i, bit)

	case CorruptTruncate:
		if len(b) == 0 {
			return b, ""
		}
		keep := n.rng.IntN(len(b))
		return append([]byte(nil), b[:keep]...), fmt.Sprintf("truncate %d→%d", len(b), keep)

	case CorruptOversize:
		extra := 1 + n.rng.IntN(64)
		out := make([]byte, len(b)+extra)
		copy(out, b)
		for i := len(b); i < len(out); i++ {
			out[i] = byte(n.rng.UintN(256))
		}
		return out, fmt.Sprintf("oversize +%d", extra)

	default:
		// CorruptReplayAll mutates nothing; it duplicates, and that is handled
		// where duplication is (see Net.transmitLocked).
		return b, ""
	}
}
