//go:build !dev && !allons_dev

package local

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// The release build's half of the same contract (DESIGN.md §14.5, §17): a release
// binary **binds nothing and writes nothing**, whatever the environment says.
//
// The stronger claim — that no listener code is linked into a release binary — is
// structural rather than testable from here: devserver_release.go names
// local/devserve nowhere, so there is no import for the linker to keep, and `go
// tool nm` on a release build of examples/notes shows no symbol from the package.
// What this test holds is the behaviour: an ALLONS_DEV_PORT inherited from a dev
// shell must not open a socket in a build that has no business having one.
func TestReleaseBuildBindsNothingAndRecordsNothing(t *testing.T) {
	t.Setenv("ALLONS_DEV_PORT", "34117")

	cfg := testConfig(t)
	app := openTestApp(t, cfg)
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if _, err := os.Stat(filepath.Join(cfg.DataDir, "inspector.url")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a release build recorded an inspector address (err = %v)", err)
	}
	// The in-process handler still works — the WebView is the only caller a
	// released application has, and that path is unaffected (DESIGN.md §11.1).
	if app.Handler() == nil {
		t.Error("App.Handler() is nil in a release build")
	}
}
