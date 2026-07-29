package sync

import (
	"bytes"
	"sort"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/wire"
)

// DefaultMaxWantSpan is the largest run of sequence numbers one Range asks for
// (DESIGN.md §8.3).
//
// It is a chunk size, not a limit on how far behind a peer may be. A device
// that has been shut for a year still asks for everything; it asks in bounded
// pieces, so the provider streams a bounded amount before the requester has a
// chance to apply, ACK, and be interrupted. One enormous range would be a
// transfer that cannot be paused, resumed, or reported on.
const DefaultMaxWantSpan uint64 = 10_000

// wantRanges derives what we must ask a peer for, from the two head sets.
//
// This is DESIGN.md §8.3's CatchingUp rule, and it is deliberately a pure
// function of two slices: it is the piece most likely to be wrong in a way that
// only shows up after a month offline, so it is the piece that must be testable
// without a network, a clock, or a database.
//
// Only one direction is computed. Where our head is ahead of theirs we send
// nothing — they will derive the mirror-image WANT from the heads we sent them,
// and a system where both sides push what they think the other lacks sends
// everything twice.
func wantRanges(local, remote []Head, maxSpan uint64) []wire.Range {
	if maxSpan == 0 {
		maxSpan = DefaultMaxWantSpan
	}

	have := make(map[oplog.ReplicaID]uint64, len(local))
	for _, h := range local {
		if h.Contiguous > have[h.Replica] {
			have[h.Replica] = h.Contiguous
		}
	}

	// Sorted by replica so two peers derive byte-identical WANTs from the same
	// inputs. Nothing depends on the order for correctness; a test that had to
	// sort the result before comparing would be a test that stopped noticing
	// when the set changed.
	ordered := append([]Head(nil), remote...)
	sort.Slice(ordered, func(i, j int) bool {
		return bytes.Compare(ordered[i].Replica[:], ordered[j].Replica[:]) < 0
	})

	var out []wire.Range
	for _, r := range ordered {
		from := have[r.Replica] + 1
		if from > r.Contiguous {
			continue
		}
		for from <= r.Contiguous {
			to := from + maxSpan - 1
			if to > r.Contiguous {
				to = r.Contiguous
			}
			out = append(out, wire.Range{
				ReplicaID: r.Replica,
				FromSeq:   from,
				ToSeq:     to,
			})
			from = to + 1
		}
	}
	return out
}

// wireHeads converts our heads for the wire. Only Contiguous crosses: see Head
// for why the frontier stays local.
func wireHeads(heads []Head) []wire.Head {
	out := make([]wire.Head, 0, len(heads))
	for _, h := range heads {
		out = append(out, wire.Head{
			ReplicaID:     [32]byte(h.Replica),
			ContiguousSeq: h.Contiguous,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i].ReplicaID[:], out[j].ReplicaID[:]) < 0
	})
	return out
}

// localHeads converts wire heads back. A wire head carries no frontier, so Max
// is set equal to Contiguous — the peer has told us what it promises and
// nothing about what it holds beyond that.
func localHeads(heads []wire.Head) []Head {
	out := make([]Head, 0, len(heads))
	for _, h := range heads {
		out = append(out, Head{
			Replica:    oplog.ReplicaID(h.ReplicaID),
			Contiguous: h.ContiguousSeq,
			Max:        h.ContiguousSeq,
		})
	}
	return out
}
