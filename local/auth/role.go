package auth

import "fmt"

// Role is what a member may do. The four values and their integer encodings
// are fixed by the schema, not chosen here:
//
//	local/store/migrations/0001_framework.sql:33
//	role INTEGER NOT NULL, -- 0 reader 1 editor 2 admin 3 owner
//
// That file's SHA-256 is checked on every open (local/store/migrate.go), so it
// cannot be edited even to add a comment. The numbering is therefore as frozen
// as a wire format: a build that renumbered would read every stored membership
// row as a different role, silently, with no signature to fail.
//
// They are ordered, and the order is the authorization lattice — a higher role
// may do everything a lower one may. [Role.AtLeast] is the only comparison
// callers should need; comparing the integers directly works and says less.
type Role uint8

const (
	// RoleReader may read the workspace and emit nothing at all
	// (DESIGN.md §3.3). A reader is a full replica: it verifies, stores and
	// forwards every operation, it just authors none.
	RoleReader Role = 0

	// RoleEditor may emit any domain operation — anything outside the
	// framework's reserved namespaces (DESIGN.md §3.3, local/vocabulary.go).
	RoleEditor Role = 1

	// RoleAdmin may emit membership operations: grants, revocations,
	// invitations, enrollments. Not ownership transfer, and structurally not a
	// revocation of the owner (DESIGN.md §9.3 rule 4).
	RoleAdmin Role = 2

	// RoleOwner is the root of the trust chain. Exactly one replica holds it
	// at any HLC, it is conferred either by the workspace's self-signed
	// genesis grant or by an unbroken chain of transfers from it, and two
	// concurrent transfers fork that chain rather than tying (DESIGN.md §9.3
	// rule 3, §9.6).
	RoleOwner Role = 3
)

// maxRole is the highest defined role. The decoder refuses anything above it
// rather than storing a role no build understands: an unrecognised role is not
// a value to preserve for a future version, it is a value this build would have
// to guess the privileges of, and guessing upward is a hole while guessing
// downward is a lockout.
const maxRole = RoleOwner

// Valid reports whether r is one of the four defined roles.
func (r Role) Valid() bool { return r <= maxRole }

// AtLeast reports whether r carries at least the authority of min.
func (r Role) AtLeast(min Role) bool { return r >= min }

// String returns the lower-case name used in the CLI, the inspector, and
// [ParseRole]. An undefined value prints its number rather than a name, so a
// corrupt row is visible in a log line instead of reading as "reader".
func (r Role) String() string {
	switch r {
	case RoleReader:
		return "reader"
	case RoleEditor:
		return "editor"
	case RoleAdmin:
		return "admin"
	case RoleOwner:
		return "owner"
	default:
		return fmt.Sprintf("Role(%d)", uint8(r))
	}
}

// ParseRole is the inverse of [Role.String], for the CLI, `webtest.AsRole`, and
// anywhere a role arrives as text. It refuses an unknown name rather than
// defaulting to reader: "role: raeder" silently meaning "no permissions" is a
// bug report about the wrong thing.
func ParseRole(s string) (Role, error) {
	switch s {
	case "reader":
		return RoleReader, nil
	case "editor":
		return RoleEditor, nil
	case "admin":
		return RoleAdmin, nil
	case "owner":
		return RoleOwner, nil
	default:
		return 0, fmt.Errorf("auth: %q is not a role — one of reader, editor, admin, owner", s)
	}
}

// Min returns the lower of two roles. It is the whole of DESIGN.md §9.3 rule 2
// once the caller has decided which grants are concurrent, and it exists as a
// named function because "lower role wins" reads as `min` at the call site and
// as an inverted comparison when written inline.
func Min(a, b Role) Role {
	if a < b {
		return a
	}
	return b
}
