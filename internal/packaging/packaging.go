// Package packaging owns the shape of the framework's one native dependency.
//
// `modernc.org/sqlite` keeps SQLite pure Go, so iroh-ffi is the only C in the
// entire build (DESIGN.md §15.1). That single fact is what this package is
// organised around: which per-platform module carries the static archive for a
// given GOOS/GOARCH, what `checksums.json` promises about the bytes inside it,
// which linker inputs §15.1 pins, and the live loopback dial §15.2 calls the
// check that catches ~90% of "it builds but nothing connects" reports.
//
// Two boundaries are deliberate.
//
// It never imports a transport implementation. [Loopback] takes
// `local/transport` interfaces, so the dial that proves the native stack works
// is the same code whether the endpoints come from iroh, from the simulator, or
// from a test — and a build with no native transport at all still compiles and
// reports honestly instead of failing to link (see native.go).
//
// It owns the *wording* of every diagnosis, not just the verdict. A [Check] that
// fails carries the cause and the command to type next, exactly as
// `codegen.Change` carries a reason and an alternative: the CLI's job is layout,
// and a diagnosis that only the CLI knows how to phrase cannot be tested.
package packaging

import (
	"fmt"
	"runtime"
)

// modulePrefix is the stem of the per-platform module path.
//
// DESIGN.md §15.2 spells it `allons.dev/irohffi-<platform>` beside a framework
// module of `allons.dev/allons`; this repository's module is
// `github.com/FelineStateMachine/allons`, so the same scheme reads as below. The
// scheme is what is load-bearing, not the host: one module per platform means
// `go mod download` on a developer's machine fetches one ~30 MB archive rather
// than four, and Go's module cache — not a build script — is what verifies it
// against `go.sum`.
const modulePrefix = "github.com/FelineStateMachine/allons-irohffi-"

// archiveName is the static library every platform module ships.
//
// A `.a`, never a `.dylib` (DESIGN.md §15.1): it links straight into the Go
// binary, so there is no `@rpath` fixup, no `install_name_tool`, no second file
// to ship, and no `DYLD_*` surprise at launch. It is also the reason
// `go install` is a viable channel at all — a user compiling from source needs a
// C linker but never Rust, Cargo, or UniFFI (§15.3).
const archiveName = "libiroh_ffi.a"

// Platform is one GOOS/GOARCH pair the release matrix covers.
type Platform struct {
	GOOS   string
	GOARCH string
}

// Platforms is the release matrix from DESIGN.md §15.1.
//
// It is a closed list on purpose. A platform absent from it has no published
// archive, so a build for it must fail with "no native module for linux/arm64"
// rather than link against whatever happened to be in the cache.
var Platforms = []Platform{
	{"darwin", "arm64"},
	{"darwin", "amd64"},
	{"linux", "amd64"},
	{"windows", "amd64"},
}

// Current is the platform this binary runs on.
func Current() Platform {
	return Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
}

// String renders the platform the way the Go toolchain names it.
func (p Platform) String() string { return p.GOOS + "/" + p.GOARCH }

// Slug renders the platform the way DESIGN.md §15.1 names directories and
// modules: underscore-joined, so it is legal in both a path and a module suffix.
func (p Platform) Slug() string { return p.GOOS + "_" + p.GOARCH }

// Module is the per-platform module path carrying this platform's archive.
func (p Platform) Module() string { return modulePrefix + p.GOOS + "-" + p.GOARCH }

// Archive is the archive's path relative to the platform module's root, in
// slash form, matching the `lib/<platform>/libiroh_ffi.a` layout of §15.1.
func (p Platform) Archive() string {
	return "lib/" + p.Slug() + "/" + archiveName
}

// Supported reports whether the release matrix covers this platform.
func (p Platform) Supported() bool {
	for _, q := range Platforms {
		if p == q {
			return true
		}
	}
	return false
}

// Frameworks are the system frameworks the native archive links on this
// platform. `doctor` checks each against the SDK, because a missing framework is
// a link error a hundred lines long whose first line does not name the framework
// it wanted — and worse, an Objective-C class lookup against a framework that was
// never linked can fail at *runtime*, inside the first call that needs it.
func (p Platform) Frameworks() []string {
	if p.GOOS != "darwin" {
		return nil
	}
	// The first three are DESIGN.md §15.1's own list: CoreFoundation and Security
	// for the keychain-backed TLS stack, SystemConfiguration so iroh notices that
	// the network changed underneath it — the difference between a laptop that
	// reconnects after a Wi-Fi switch and one that silently stops syncing.
	//
	// The rest are what `cargo rustc -- --print native-static-libs` reports for
	// the pinned iroh-ffi release, which internal/irohbuild writes into the
	// generated cgo directives. §15.1's list is illustrative; a static archive
	// carries no record of its own dependencies, so the derived line is the real
	// one and checking only §15.1's three would pass a machine that cannot link.
	return []string{
		"CoreFoundation", "Security", "SystemConfiguration",
		"CoreWLAN", "SecurityFoundation", "Foundation",
	}
}

// Libraries are the non-framework link inputs §15.1 pins for this platform.
func (p Platform) Libraries() []string {
	if p.GOOS != "darwin" {
		return nil
	}
	return []string{"resolv", "c++"}
}

// ParsePlatform reads a "goos/goarch" or "goos_goarch" spelling, so a flag and a
// directory name can be written the same way.
func ParsePlatform(s string) (Platform, error) {
	for i, r := range s {
		if r == '/' || r == '_' {
			p := Platform{GOOS: s[:i], GOARCH: s[i+1:]}
			if p.GOOS == "" || p.GOARCH == "" {
				break
			}
			return p, nil
		}
	}
	return Platform{}, fmt.Errorf("packaging: %q is not a platform — write it as goos/goarch", s)
}
