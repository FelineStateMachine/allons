package local_test

import (
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
)

// The seven auth.* kind strings are spelled twice, and this is what stops the
// two copies from drifting apart.
//
// DESIGN.md §2 forbids local/auth from importing local — the authorization
// vocabulary has to be usable without dragging in the workspace runtime — so
// local/auth cannot reference local.KindAuthGrant and has to spell "auth.grant"
// a second time. A test is the only thing that can hold them together, and it
// has to live here, in a package that may import both.
//
// The failure this prevents is not a compile error, which is why it is worth a
// file. The kinds were frozen at v0.1.0 (DESIGN.md §10.2) and every replica in
// the field routes on the exact bytes. If a later edit corrected a spelling on
// one side only, authorization would be checked for "auth.revoke" while the
// reducer registry dispatched on something else — every replica would keep
// converging, and the operation would simply stop being authorized, quietly, on
// the one path nobody re-reads.
func TestTheAuthKindsAreSpelledIdenticallyInBothPackages(t *testing.T) {
	t.Parallel()

	for _, k := range []struct {
		name       string
		vocabulary string
		authPkg    string
	}{
		{"grant", local.KindAuthGrant, auth.KindGrant},
		{"revoke", local.KindAuthRevoke, auth.KindRevoke},
		{"retire", local.KindAuthRetire, auth.KindRetire},
		{"rotate", local.KindAuthRotate, auth.KindRotate},
		{"transfer_owner", local.KindAuthTransferOwner, auth.KindTransferOwner},
		{"enroll", local.KindAuthEnroll, auth.KindEnroll},
		{"fork_resolved", local.KindAuthForkResolved, auth.KindForkResolved},
	} {
		if k.vocabulary != k.authPkg {
			t.Errorf("%s: the frozen vocabulary says %q and local/auth says %q — "+
				"these name the same operation and the wire vocabulary is frozen, "+
				"so whichever one changed is the one that is wrong",
				k.name, k.vocabulary, k.authPkg)
		}
	}
}

// A count check, because the table above can only catch a kind that changed —
// not one that was added to the vocabulary and never taught to the authorizer.
//
// An auth.* kind that local/auth does not recognize is worse than an unknown
// kind: the vocabulary claims the framework understands it, so a peer will send
// it rather than quarantining it, and it arrives at an authorizer with no rule
// for it. Adding the eighth auth kind should fail here first.
func TestEveryAuthKindInTheVocabularyIsKnownToTheAuthorizer(t *testing.T) {
	t.Parallel()

	known := map[string]bool{
		auth.KindGrant: true, auth.KindRevoke: true, auth.KindRetire: true,
		auth.KindRotate: true, auth.KindTransferOwner: true,
		auth.KindEnroll: true, auth.KindForkResolved: true,
	}

	var found int
	for _, k := range local.FrameworkVocabulary() {
		if !strings.HasPrefix(k.Kind, "auth.") {
			continue
		}
		found++
		if !known[k.Kind] {
			t.Errorf("the frozen vocabulary carries %q and local/auth has no constant for it: "+
				"a peer will send this kind rather than quarantining it, and it reaches "+
				"an authorizer with no rule for it", k.Kind)
		}
	}
	if found != len(known) {
		t.Errorf("the vocabulary carries %d auth.* kinds and local/auth names %d; "+
			"they are the same set or one of them is wrong", found, len(known))
	}
}
