package packaging

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// `checksums.json`, per DESIGN.md §15.1: one SHA-256 per artifact, verified at
// build time, recorded in the release notes, and produced by CI from a
// reproducible Rust build of a pinned iroh-ffi tag (§15.2).
//
// Go's module cache already verifies the *module* against `go.sum`, so this file
// is not the primary integrity mechanism and does not pretend to be. It answers
// a different question: which upstream iroh-ffi tag are these bytes, and are the
// bytes in the module the ones CI published for that tag? That is what makes a
// mismatch actionable — `go.sum` says "this is not the module I downloaded",
// while a manifest mismatch says "this is iroh-ffi v0.28.0 and it is not the
// v0.28.0 we built", which is the difference between a corrupted cache and a
// tampered archive.

// ManifestName is the file §15.1 places beside the archives.
const ManifestName = "checksums.json"

// VersionName is the file §15.1 records the upstream tag in. It is redundant
// with Manifest.IrohFFI and exists because a human reading the module in the
// cache should not have to parse JSON to answer "which iroh is this".
const VersionName = "version.txt"

// archiveDir is the subtree the manifest must cover completely. An artifact
// under it that no digest names is the failure mode this constant exists for:
// a swapped archive hides most easily in a file nobody is checking.
const archiveDir = "lib"

// Manifest is `checksums.json`, in the shape `internal/irohbuild` writes it.
//
// The field names are the producer's, not this reader's preference: one format
// serves the vendored package at 0.1-b and the published per-platform module
// after it, so moving the archive out of the tree does not change what verifies
// it.
type Manifest struct {
	// IrohFFI is the upstream iroh-ffi tag these artifacts were built from
	// (DESIGN.md §15.2). It is not decoration: `doctor` prints it, and a bug
	// report against the transport is unreadable without it.
	IrohFFI string `json:"iroh_ffi_tag"`
	// Bindgen is the uniffi-bindgen-go release that produced the Go bindings.
	// Two builds from the same iroh tag and different bindgens are not the same
	// build, and only this field can tell them apart.
	Bindgen string `json:"uniffi_bindgen_go_tag,omitempty"`
	// Platform is the platform the archive was built for, in Slug form. An
	// archive for another platform is the failure this field exists to catch:
	// the layout looks right, the digests match, and nothing links.
	Platform string `json:"platform,omitempty"`
	// Artifacts maps a slash-separated path, relative to the module root, to its
	// lowercase hex SHA-256.
	Artifacts map[string]string `json:"sha256"`
}

// digestLen is the hex length of a SHA-256.
const digestLen = sha256.Size * 2

// LoadManifest reads and validates ManifestName from fsys.
//
// Validation is strict at load rather than at compare, because every way a
// manifest can be wrong makes verification *pass* rather than fail: an empty
// artifact map verifies nothing, and a malformed digest can never equal a real
// one, so a comparison that tolerated either would report success over an
// archive nobody checked.
func LoadManifest(fsys fs.FS) (Manifest, error) {
	b, err := fs.ReadFile(fsys, ManifestName)
	if err != nil {
		return Manifest{}, fmt.Errorf("packaging: cannot read %s: %w", ManifestName, err)
	}
	var m Manifest
	// Unknown fields are tolerated and the load-bearing ones are required
	// instead. The producer is `internal/irohbuild`, which grows fields as the
	// pin gains provenance to record; rejecting an unrecognised one would turn
	// every addition there into a false alarm here, while the property that
	// actually matters — that a manifest cannot verify vacuously — is enforced
	// by validate below.
	if err := json.Unmarshal(b, &m); err != nil {
		return Manifest{}, fmt.Errorf("packaging: %s is not a valid manifest: %w", ManifestName, err)
	}
	if err := m.validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// validate rejects a manifest that could only ever verify vacuously.
func (m Manifest) validate() error {
	if strings.TrimSpace(m.IrohFFI) == "" {
		return fmt.Errorf("packaging: %s names no iroh_ffi_tag", ManifestName)
	}
	if len(m.Artifacts) == 0 {
		return fmt.Errorf("packaging: %s lists no sha256 entries", ManifestName)
	}
	for name, digest := range m.Artifacts {
		if name == "" || path.IsAbs(name) || strings.Contains(name, "..") {
			return fmt.Errorf("packaging: %s names an artifact outside the module: %q", ManifestName, name)
		}
		if len(digest) != digestLen {
			return fmt.Errorf("packaging: %s: %s has a %d-character digest, want %d hex characters",
				ManifestName, name, len(digest), digestLen)
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return fmt.Errorf("packaging: %s: %s has a digest that is not hex: %w", ManifestName, name, err)
		}
		if strings.ToLower(digest) != digest {
			return fmt.Errorf("packaging: %s: %s has an uppercase digest — write it lowercase so a "+
				"string comparison is enough", ManifestName, name)
		}
	}
	return nil
}

// ArtifactResult is one artifact's verdict.
type ArtifactResult struct {
	// Path is the artifact, relative to the module root.
	Path string `json:"path"`
	// OK reports whether the bytes on disk hash to the recorded digest.
	OK bool `json:"ok"`
	// Want is the digest the manifest records, empty for an unlisted file.
	Want string `json:"want,omitempty"`
	// Got is the digest the bytes actually produce, empty when they could not
	// be read.
	Got string `json:"got,omitempty"`
	// Problem is one sentence naming what is wrong, empty when OK.
	Problem string `json:"problem,omitempty"`
}

// ErrNoManifest reports that the module carries no checksums.json at all.
var ErrNoManifest = errors.New("packaging: no checksums.json")

// Verify hashes every artifact the manifest names and reports each verdict, in
// sorted order so two runs and two machines produce comparable output.
//
// It also reports every file under lib/ that the manifest does *not* name. That
// direction is the one that matters for tampering: a manifest is a whitelist, and
// an archive added beside the listed one — a `.dylib` next to the `.a`, a second
// architecture's build — passes a whitelist-only check while changing what links.
func (m Manifest) Verify(fsys fs.FS) ([]ArtifactResult, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}

	names := make([]string, 0, len(m.Artifacts))
	for name := range m.Artifacts {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]ArtifactResult, 0, len(names)+1)
	for _, name := range names {
		out = append(out, verifyOne(fsys, name, m.Artifacts[name]))
	}

	extra, err := unlisted(fsys, m.Artifacts)
	if err != nil {
		return out, err
	}
	for _, name := range extra {
		out = append(out, ArtifactResult{
			Path:    name,
			Problem: "present in the module and named by no digest",
		})
	}
	return out, nil
}

// verifyOne hashes one artifact.
func verifyOne(fsys fs.FS, name, want string) ArtifactResult {
	res := ArtifactResult{Path: name, Want: want}
	f, err := fsys.Open(name)
	if err != nil {
		res.Problem = "missing from the module: " + err.Error()
		return res
	}
	defer f.Close()

	h := sha256.New()
	// Streamed rather than read whole: an archive is 20-40 MB (§15.1) and
	// `doctor` should not need 40 MB of heap to answer a yes/no question.
	if _, err := io.Copy(h, f); err != nil {
		res.Problem = "cannot be read: " + err.Error()
		return res
	}
	res.Got = hex.EncodeToString(h.Sum(nil))
	if res.Got != want {
		res.Problem = "does not match the digest CI recorded"
		return res
	}
	res.OK = true
	return res
}

// unlisted walks archiveDir and returns the files no digest covers.
func unlisted(fsys fs.FS, listed map[string]string) ([]string, error) {
	if _, err := fs.Stat(fsys, archiveDir); err != nil {
		// No lib/ at all is not this function's failure to report: the manifest's
		// own entries are already missing, and Verify has said so.
		return nil, nil
	}
	var out []string
	err := fs.WalkDir(fsys, archiveDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if _, ok := listed[p]; !ok {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return out, fmt.Errorf("packaging: cannot walk %s/: %w", archiveDir, err)
	}
	sort.Strings(out)
	return out, nil
}
