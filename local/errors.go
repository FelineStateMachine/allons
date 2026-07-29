package local

import (
	"errors"
	"fmt"
	"strings"
)

// The framework's error vocabulary is deliberately small. Every one of these
// maps to exactly one HTTP status in web.Handler (DESIGN.md §3.4), and the
// mapping is the only place that translation happens — domain code three
// layers down returns one of these and never imports net/http.

var (
	// ErrNotFound means the entity does not exist, or exists but is
	// tombstoned. → 404
	ErrNotFound = errors.New("not found")

	// ErrForbidden means the actor's role does not permit this operation.
	// → 403 with a fragment.
	ErrForbidden = errors.New("forbidden")

	// ErrNoWorkspace means a route that requires a workspace was reached
	// without one. RequireWorkspace redirects rather than surfacing this.
	ErrNoWorkspace = errors.New("no active workspace")

	// ErrClosed means the App or Workspace has been closed. Returned rather
	// than panicking so that shutdown races produce a clean 500 and a log
	// line instead of a crash.
	ErrClosed = errors.New("closed")

	// ErrReadOnly means the store is recovering and cannot accept writes.
	// The HTTP middleware turns this into a 503 explanation fragment.
	ErrReadOnly = errors.New("store is read-only")
)

// ── malformed requests ──────────────────────────────────────────────────────

// MalformedError means the request could not be parsed at all: an unreadable
// body, broken multipart framing, a body over the size limit, or an ID that is
// not an ID. → 400.
//
// This is a different failure from a well-formed request carrying bad values,
// which is ValidationError → 422, and htmx should treat them differently.
type MalformedError struct {
	What string
	Err  error
}

func (e *MalformedError) Error() string {
	if e.Err == nil {
		return "malformed request: " + e.What
	}
	return fmt.Sprintf("malformed request: %s: %v", e.What, e.Err)
}

func (e *MalformedError) Unwrap() error { return e.Err }

// Malformed builds a MalformedError.
func Malformed(what string, err error) error { return &MalformedError{What: what, Err: err} }

// ── validation ──────────────────────────────────────────────────────────────

// FieldError names one field that failed validation. Field matches the
// `form:` tag so a fragment can mark the exact input; Code is a stable
// machine-readable reason, never a sentence.
//
// Codes emitted by the framework's binder:
//
//	required        the field was absent or empty and is required
//	not_a_number    an int or float field did not parse
//	not_a_bool      a bool field did not parse
//	not_a_time      a time field matched neither RFC3339 nor a date
//	not_an_id       a local.ID field did not parse
//	too_short       below the `min` constraint (length for strings)
//	too_long        above the `max` constraint (length for strings)
//	wrong_length    not equal to the `len` constraint
//	not_allowed     not one of the `oneof` values
//	repeated        a repeated value was bound to a scalar field
type FieldError struct {
	Field  string
	Code   string
	Params map[string]string // e.g. {"min": "3"}; may be nil
}

func (e FieldError) Error() string {
	if len(e.Params) == 0 {
		return e.Field + ": " + e.Code
	}
	parts := make([]string, 0, len(e.Params))
	for k, v := range e.Params {
		parts = append(parts, k+"="+v)
	}
	// Sorted so the message is stable across runs — map iteration is not.
	sortStrings(parts)
	return e.Field + ": " + e.Code + " (" + strings.Join(parts, " ") + ")"
}

// ValidationError is a well-formed request carrying values the application
// rejects. → 422 with a fragment.
//
// It is presentation-neutral on purpose: it carries stable field codes and no
// HTML, so domain code can return one without importing the views package.
// The mapping to a component happens once, at the handler boundary
// (DESIGN.md §3.4).
type ValidationError struct {
	Fields []FieldError
}

func (e *ValidationError) Error() string {
	if len(e.Fields) == 0 {
		return "validation failed"
	}
	parts := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		parts[i] = f.Error()
	}
	return "validation failed: " + strings.Join(parts, "; ")
}

// Add appends a field failure and returns the receiver, so building one up is
// a chain rather than a sequence of statements.
func (e *ValidationError) Add(field, code string, params ...string) *ValidationError {
	fe := FieldError{Field: field, Code: code}
	if len(params) >= 2 {
		fe.Params = make(map[string]string, len(params)/2)
		for i := 0; i+1 < len(params); i += 2 {
			fe.Params[params[i]] = params[i+1]
		}
	}
	e.Fields = append(e.Fields, fe)
	return e
}

// Has reports whether the named field failed.
func (e *ValidationError) Has(field string) bool {
	for _, f := range e.Fields {
		if f.Field == field {
			return true
		}
	}
	return false
}

// Code returns the failure code for the named field, or "".
func (e *ValidationError) Code(field string) string {
	for _, f := range e.Fields {
		if f.Field == field {
			return f.Code
		}
	}
	return ""
}

// OrNil returns nil when nothing failed, so a validator can end with
// `return v.OrNil()` rather than branching.
func (e *ValidationError) OrNil() error {
	if e == nil || len(e.Fields) == 0 {
		return nil
	}
	return e
}

// Invalid starts a ValidationError with one field failure.
func Invalid(field, code string, params ...string) *ValidationError {
	return (&ValidationError{}).Add(field, code, params...)
}

// sortStrings is a tiny insertion sort; the slices here are field-parameter
// counts, never large enough to justify pulling in sort for one call site.
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
