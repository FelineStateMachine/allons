package local

import (
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// These tests exist to make the freeze in vocabulary.go mechanical rather than
// aspirational. A frozen vocabulary that nothing checks is a comment.
//
// If one of them fails because somebody added a kind, the failure is the
// feature: adding wire vocabulary after 0.1.0 leaves every replica already in
// the field quarantining the new kind (DESIGN.md §10.2), so it must be a
// deliberate decision with the ROADMAP's compatibility ladder open, not a
// side effect of implementing something.

// The literal wire strings, written out rather than referenced.
//
// Referencing the constants would make this test tautological — renaming a
// constant's *value* would still pass. These are the bytes that go on the wire
// and into a signature, so they are spelled here as bytes.
func TestFrozenKindStrings(t *testing.T) {
	want := map[string]string{
		"KindAuthGrant":         "auth.grant",
		"KindAuthRevoke":        "auth.revoke",
		"KindAuthRetire":        "auth.retire",
		"KindAuthRotate":        "auth.rotate",
		"KindAuthTransferOwner": "auth.transfer_owner",
		"KindAuthEnroll":        "auth.enroll",
		"KindAuthForkResolved":  "auth.fork_resolved",
		"KindEpochCut":          "epoch.cut",
		"KindDataPurge":         "data.purge",
		"KindPolicyLimits":      "policy.limits",
	}
	got := map[string]string{
		"KindAuthGrant":         KindAuthGrant,
		"KindAuthRevoke":        KindAuthRevoke,
		"KindAuthRetire":        KindAuthRetire,
		"KindAuthRotate":        KindAuthRotate,
		"KindAuthTransferOwner": KindAuthTransferOwner,
		"KindAuthEnroll":        KindAuthEnroll,
		"KindAuthForkResolved":  KindAuthForkResolved,
		"KindEpochCut":          KindEpochCut,
		"KindDataPurge":         KindDataPurge,
		"KindPolicyLimits":      KindPolicyLimits,
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %q, want %q — this string is in every signature that "+
				"ever used it and cannot change", name, got[name], w)
		}
	}
	if len(FrameworkKinds) != len(want) {
		t.Errorf("FrameworkKinds has %d entries, the frozen set has %d. Adding a kind "+
			"after v0.1.0 means every replica in the field quarantines it (DESIGN.md §10.2); "+
			"if that is genuinely intended, update this test deliberately.",
			len(FrameworkKinds), len(want))
	}
}

// Every framework kind must satisfy the grammar it will be validated against.
// A frozen name that the validator rejects would be unusable forever.
func TestEveryFrozenKindIsWellFormed(t *testing.T) {
	for _, k := range FrameworkKinds {
		if err := ValidateKind(k); err != nil {
			t.Errorf("frozen kind %q does not pass ValidateKind: %v", k, err)
		}
		if !FrameworkKind(k) {
			t.Errorf("frozen kind %q is not recognised as framework vocabulary", k)
		}
	}
	// And a domain kind must not be mistaken for one.
	for _, k := range DomainKinds("notes") {
		if err := ValidateKind(k); err != nil {
			t.Errorf("domain kind %q does not pass ValidateKind: %v", k, err)
		}
		if FrameworkKind(k) {
			t.Errorf("domain kind %q was classified as framework vocabulary", k)
		}
	}
}

// The grammar has exactly one owner.
//
// local.ValidateKind delegates to oplog.ValidateKind, and this test is what
// keeps it delegating: two validators that disagree about whether a kind is
// well-formed are two answers to whether an operation exists at all. oplog owns
// it because oplog owns the wire and cannot import local.
func TestValidateKindDelegatesToTheWire(t *testing.T) {
	cases := []string{
		"notes.update", "notes.update.v2", "auth.grant", "policy.limits",
		"", "notes", "Notes.update", "notes..update", "notes.update ",
		"notes-update", "1notes.update", strings.Repeat("a", oplog.MaxKind+1) + ".b",
		"a.b.c.d.e",
	}
	for _, k := range cases {
		wire := oplog.ValidateKind(k) != nil
		local := ValidateKind(k) != nil
		if wire != local {
			t.Errorf("kind %q: oplog rejects=%v but local rejects=%v — the grammar has "+
				"two answers", k, wire, local)
		}
	}
}

func TestKindLimitsAgree(t *testing.T) {
	if MaxKindLen != oplog.MaxKind {
		t.Errorf("MaxKindLen = %d but oplog.MaxKind = %d", MaxKindLen, oplog.MaxKind)
	}
}

// A model may not take a namespace the framework owns, because `auth.grant`
// must mean membership on every replica forever.
func TestReservedNamespacesAreRefused(t *testing.T) {
	for _, ns := range []string{"auth", "epoch", "data", "policy", "sync", "blob"} {
		if !ReservedNamespace(ns) {
			t.Errorf("%q should be reserved: a model of that name would make its kinds "+
				"collide with framework vocabulary", ns)
		}
	}
	for _, ok := range []string{"notes", "tags", "authors", "policies", "database"} {
		if ReservedNamespace(ok) {
			t.Errorf("%q is not a framework namespace and must remain available; "+
				"the check is matching a prefix rather than the whole name", ok)
		}
	}
}

// The domain verb set is closed. A fourth verb would be new wire vocabulary, so
// an application that wants one adds a field instead.
func TestDomainVerbsAreClosed(t *testing.T) {
	if got := strings.Join(DomainVerbs, ","); got != "create,update,delete" {
		t.Errorf("DomainVerbs = %q, want create,update,delete", got)
	}
	if got := strings.Join(DomainKinds("notes"), " "); got != "notes.create notes.update notes.delete" {
		t.Errorf("DomainKinds(notes) = %q", got)
	}
}

// Every unimplemented kind names the milestone that brings it. A frozen name
// with no milestone is a name nobody has decided to build, which is a different
// and worse thing than a name scheduled for later.
func TestUnimplementedKindsNameTheirMilestone(t *testing.T) {
	for _, s := range FrameworkVocabulary() {
		if s.Implemented {
			continue
		}
		if s.Milestone == "" {
			t.Errorf("kind %q is unimplemented and names no milestone", s.Kind)
		}
	}
	if n := len(FrameworkVocabulary()); n != len(FrameworkKinds) {
		t.Errorf("FrameworkVocabulary reports %d kinds, FrameworkKinds has %d", n, len(FrameworkKinds))
	}
}

// AllKnownKinds is what the inspector diffs a quarantined operation against, so
// it has to include both halves of the vocabulary.
func TestAllKnownKindsSpansFrameworkAndDomain(t *testing.T) {
	s := Schema{Models: []Model{{Name: "Note", Table: "notes"}, {Name: "Tag", Table: "tags"}}}
	known := map[string]bool{}
	for _, k := range s.AllKnownKinds() {
		known[k] = true
	}
	for _, want := range []string{
		"auth.grant", "data.purge", "epoch.cut", "policy.limits",
		"notes.create", "notes.update", "notes.delete",
		"tags.create", "tags.update", "tags.delete",
	} {
		if !known[want] {
			t.Errorf("AllKnownKinds is missing %q", want)
		}
	}
	if known["widgets.create"] {
		t.Error("AllKnownKinds claims a kind for a model the schema does not have")
	}
}
