//go:build !dev && !allons_dev

package local

import "net/http"

// The release build of the developer inspector's mount point (DESIGN.md §14.5).
//
// This file names local/inspector nowhere, which is the entire point: a release
// binary holds no reference to the package, so nothing it contains — templates,
// SQL, the request recorder — is linked in. "Behind a build tag that excludes it
// from release binaries entirely" is a claim about the binary, and the only way
// to keep it is for the release build to have no import to drop.
//
// The route still exists and still answers, because the alternative is a 404
// that reads as a broken framework. It answers with the one sentence that names
// the fix (§14.6).

// devKit is the release counterpart: no members, no behaviour, and no cost.
type devKit struct{}

func (a *appImpl) newDevKit() devKit { return devKit{} }

func (k devKit) mount(mux *http.ServeMux) {
	mux.HandleFunc("/_allons/dev", devCompiledOut)
	mux.HandleFunc("/_allons/dev/", devCompiledOut)
}

// trace is the identity wrapper. The inspector's request recorder does not exist
// in this build, so there is nothing to record and nothing to pay for.
func (k devKit) trace(next http.Handler) http.Handler { return next }

func devCompiledOut(w http.ResponseWriter, r *http.Request) {
	http.Error(w,
		"the developer inspector is not in this build"+
			"\n  Rebuild with `-tags dev` (which is what `allons dev` does) to mount it "+
			"at /_allons/dev. Release builds compile it out entirely (DESIGN.md §14.5).",
		http.StatusNotFound)
}
