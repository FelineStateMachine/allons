package packaging

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// Every test here is about one property: a manifest must not be able to *pass*
// while checking nothing. That is the only failure mode of a checksum file that
// matters, because a false negative is loud and a false positive is silent
// forever.

func TestManifestRejectsWhatCouldOnlyVerifyVacuously(t *testing.T) {
	t.Parallel()
	good := strings.Repeat("ab", 32)

	cases := map[string]string{
		"no version":      `{"sha256":{"lib/darwin_arm64/libiroh_ffi.a":"` + good + `"}}`,
		"no artifacts":    `{"iroh_ffi_tag":"v0.28.0","sha256":{}}`,
		"absent map":      `{"iroh_ffi_tag":"v0.28.0"}`,
		"short digest":    `{"iroh_ffi_tag":"v0.28.0","sha256":{"a":"abcd"}}`,
		"not hex":         `{"iroh_ffi_tag":"v0.28.0","sha256":{"a":"` + strings.Repeat("zz", 32) + `"}}`,
		"uppercase":       `{"iroh_ffi_tag":"v0.28.0","sha256":{"a":"` + strings.ToUpper(good) + `"}}`,
		"escapes the mod": `{"iroh_ffi_tag":"v0.28.0","sha256":{"../../etc/passwd":"` + good + `"}}`,
		"absolute path":   `{"iroh_ffi_tag":"v0.28.0","sha256":{"/etc/passwd":"` + good + `"}}`,
		"not json":        `iroh_ffi_tag = "v0.28.0"`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fsys := fstest.MapFS{ManifestName: &fstest.MapFile{Data: []byte(body)}}
			if _, err := LoadManifest(fsys); err == nil {
				t.Errorf("loaded a manifest that cannot verify anything: %s", body)
			}
		})
	}
}

func TestVerifyReportsTamperingAndOmissions(t *testing.T) {
	t.Parallel()
	archive := []byte("not really twenty megabytes of iroh")

	build := func(files map[string][]byte, digests map[string]string) fs.FS {
		m := Manifest{IrohFFI: "v0.28.0", Artifacts: digests}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		fsys := fstest.MapFS{ManifestName: &fstest.MapFile{Data: b}}
		for name, data := range files {
			fsys[name] = &fstest.MapFile{Data: data}
		}
		return fsys
	}
	name := Platform{"darwin", "arm64"}.Archive()
	digest := sum(archive)

	t.Run("matching bytes verify", func(t *testing.T) {
		t.Parallel()
		m, err := LoadManifest(build(map[string][]byte{name: archive}, map[string]string{name: digest}))
		if err != nil {
			t.Fatal(err)
		}
		results, err := m.Verify(build(map[string][]byte{name: archive}, map[string]string{name: digest}))
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || !results[0].OK {
			t.Fatalf("a clean module did not verify: %+v", results)
		}
	})

	t.Run("swapped bytes do not", func(t *testing.T) {
		t.Parallel()
		fsys := build(map[string][]byte{name: []byte("a different archive entirely")},
			map[string]string{name: digest})
		m, err := LoadManifest(fsys)
		if err != nil {
			t.Fatal(err)
		}
		results, err := m.Verify(fsys)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].OK {
			t.Fatalf("a swapped archive verified: %+v", results)
		}
		if results[0].Got == results[0].Want || results[0].Problem == "" {
			t.Errorf("the result does not say what was wrong: %+v", results[0])
		}
	})

	t.Run("a missing artifact does not", func(t *testing.T) {
		t.Parallel()
		fsys := build(nil, map[string]string{name: digest})
		m, err := LoadManifest(fsys)
		if err != nil {
			t.Fatal(err)
		}
		results, err := m.Verify(fsys)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].OK {
			t.Fatalf("a missing archive verified: %+v", results)
		}
	})

	// The direction that matters for tampering: a whitelist that only checks its
	// own entries never notices a second archive added beside the listed one.
	t.Run("an unlisted artifact is reported", func(t *testing.T) {
		t.Parallel()
		extra := "lib/darwin_arm64/libiroh_ffi.dylib"
		fsys := build(map[string][]byte{name: archive, extra: []byte("a dylib nobody asked for")},
			map[string]string{name: digest})
		m, err := LoadManifest(fsys)
		if err != nil {
			t.Fatal(err)
		}
		results, err := m.Verify(fsys)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range results {
			if r.Path == extra {
				found = true
				if r.OK || r.Problem == "" {
					t.Errorf("the unlisted file was not reported as a problem: %+v", r)
				}
			}
		}
		if !found {
			t.Errorf("an archive no digest covers went unmentioned: %+v", results)
		}
	})
}

// The check, not just the comparison: `doctor` has to reach a verdict from a
// module directory on disk, and every verdict it reaches must carry a fix.
func TestChecksumCheckOnAModuleDirectory(t *testing.T) {
	t.Parallel()

	t.Run("no module to verify", func(t *testing.T) {
		t.Parallel()
		if c, _ := checksumCheck("", Current()); c.State != Unavailable {
			t.Errorf("state %v, want %v: %+v", c.State, Unavailable, c)
		}
	})

	t.Run("a published module verifies", func(t *testing.T) {
		t.Parallel()
		dir := writeModule(t, "v0.28.0", "v0.28.0", []byte("archive bytes"), true)
		c, _ := checksumCheck(dir, Current())
		if c.State != Pass {
			t.Fatalf("state %v: %+v", c.State, c)
		}
		if !strings.Contains(c.Detail, "v0.28.0") {
			t.Errorf("the detail does not name the iroh-ffi version, which every bug report needs: %q", c.Detail)
		}
	})

	t.Run("a module with no manifest fails with a fix", func(t *testing.T) {
		t.Parallel()
		dir := writeModule(t, "v0.28.0", "v0.28.0", []byte("archive bytes"), false)
		c, _ := checksumCheck(dir, Current())
		if c.State != Fail || c.Action == "" {
			t.Fatalf("state %v action %q: %+v", c.State, c.Action, c)
		}
	})

	t.Run("a module that disagrees with itself fails", func(t *testing.T) {
		t.Parallel()
		dir := writeModule(t, "v0.28.0", "v0.27.0", []byte("archive bytes"), true)
		c, _ := checksumCheck(dir, Current())
		if c.State != Fail {
			t.Fatalf("state %v: %+v", c.State, c)
		}
		if !strings.Contains(c.Cause, VersionName) || c.Action == "" {
			t.Errorf("the disagreement is not explained: %+v", c)
		}
	})

	t.Run("a tampered archive fails with a fix", func(t *testing.T) {
		t.Parallel()
		dir := writeModule(t, "v0.28.0", "v0.28.0", []byte("archive bytes"), true)
		archive := filepath.Join(dir, filepath.FromSlash(Current().Archive()))
		if err := os.WriteFile(archive, []byte("substituted"), 0o600); err != nil {
			t.Fatal(err)
		}
		c, _ := checksumCheck(dir, Current())
		if c.State != Fail || c.Action == "" {
			t.Fatalf("a substituted archive gave %v with action %q: %+v", c.State, c.Action, c)
		}
	})
}

// writeModule lays out a plausible per-platform module: one archive for the
// running platform, a manifest over it, and version.txt beside it.
func writeModule(t *testing.T, manifestTag, versionTag string, archive []byte, withManifest bool) string {
	t.Helper()
	dir := t.TempDir()
	rel := filepath.FromSlash(Current().Archive())
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rel), archive, 0o600); err != nil {
		t.Fatal(err)
	}
	if withManifest {
		b, err := json.Marshal(Manifest{
			IrohFFI:   manifestTag,
			Artifacts: map[string]string{Current().Archive(): sum(archive)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ManifestName), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, VersionName), []byte(versionTag+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
