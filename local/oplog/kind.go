package oplog

import (
	"fmt"
	"strings"
)

// Model is the part of Kind before the first dot: "notes.update" → "notes".
// For a framework namespace such as "auth.grant" it is the namespace, which is
// the same thing from the router's point of view — the segment that decides who
// handles the operation.
func (h Header) Model() string {
	if i := strings.IndexByte(h.Kind, '.'); i >= 0 {
		return h.Kind[:i]
	}
	return h.Kind
}

// Topic is the change topic this operation notifies on reduction, derived from
// the kind's first segment: "notes.update" → "local:notes-changed"
// (DESIGN.md §7.4 step 9).
//
// Deriving it rather than storing it is what keeps the wire format free of
// presentation concerns: the topic is a local UI convention, so it must not be
// something a peer can choose for us by putting a string in an envelope.
//
// The "local:<table>-changed" shape is local.TopicFor's, spelled out here
// rather than called, because oplog sits below local (DESIGN.md §2). The two
// are pinned together by TestHeaderTopicAndModel's literal expectations.
func (h Header) Topic() string { return "local:" + h.Model() + "-changed" }

// ValidateKind reports whether kind is well-formed: two or more dot-separated
// segments, each starting with a lowercase letter and continuing in lowercase
// letters, digits, and underscores.
//
// The alphabet is narrow because a kind is a permanent, cross-version
// identifier. DESIGN.md §10.2 forbids ever reusing a kind string with changed
// payload semantics — the successor to "notes.update" is "notes.update.v2",
// never a redefinition — and `allons protocol-check` enforces that against
// migrations/lock.json. That enforcement can only be mechanical if the kinds it
// compares are drawn from a set where equality is unambiguous: no case
// folding, no Unicode confusables, no leading or trailing whitespace that a
// diff would not show.
func ValidateKind(kind string) error {
	switch {
	case kind == "":
		return fmt.Errorf("%w: empty", ErrBadKind)
	case len(kind) > MaxKind:
		return fmt.Errorf("%w: %d bytes, limit %d", ErrBadKind, len(kind), MaxKind)
	}

	segments := strings.Split(kind, ".")
	if len(segments) < 2 {
		return fmt.Errorf("%w: %q is not <namespace>.<verb>", ErrBadKind, kind)
	}
	for _, seg := range segments {
		if seg == "" {
			return fmt.Errorf("%w: %q has an empty segment", ErrBadKind, kind)
		}
		if c := seg[0]; c < 'a' || c > 'z' {
			return fmt.Errorf("%w: segment %q must start with a lowercase letter", ErrBadKind, seg)
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
			if !ok {
				return fmt.Errorf("%w: segment %q contains %q", ErrBadKind, seg, string(rune(c)))
			}
		}
	}
	return nil
}
