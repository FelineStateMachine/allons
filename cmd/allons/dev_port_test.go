//go:build dev || allons_dev

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
)

// The round trip the two halves of this milestone make together (DESIGN.md
// §14.5, §17): a dev build binds a loopback port and records the address, and
// `allons inspect` — with no flags, inside a project — finds it there.
//
// This is the test the discovery path did not have. Before the framework bound a
// port, `inspect` reported "not running" for every replica including a running
// one, and the only way to see that was to read two files and believe them. Here
// the CLI is the reader and a real local.App is the writer.

// startedReplica opens and starts a real application in a project-shaped
// directory, so §17.1's targeting resolves it with no flags at all.
func startedReplica(t *testing.T) (*local.App, string, string) {
	t.Helper()
	// An unset ALLONS_DEV_PORT: the framework binds an ephemeral port, which is
	// the case that proves discovery does not depend on knowing the number.
	t.Setenv("ALLONS_DEV_PORT", "")
	os.Unsetenv("ALLONS_DEV_PORT")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/notes\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, manifestDir, "dev", defaultReplica)

	app, err := local.Open(context.Background(), local.Config{
		AppID:   "dev.example.bound",
		DataDir: dataDir,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Routes: func(*local.App) http.Handler {
			return http.NotFoundHandler()
		},
	})
	if err != nil {
		t.Fatalf("opening the application: %v", err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("Start must bind the inspector's port: %v", err)
	}
	// App.Close is idempotent, so a test that closes it deliberately — to assert
	// what a stopped replica looks like — can share this.
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return app, dir, dataDir
}

func TestInspectFindsARunningReplicaThroughTheRecordedPort(t *testing.T) {
	app, dir, dataDir := startedReplica(t)

	base, err := os.ReadFile(filepath.Join(dataDir, endpointFile))
	if err != nil {
		t.Fatalf("a started dev build must record its address: %v", err)
	}
	if !strings.HasPrefix(string(base), "http://127.0.0.1:") {
		t.Fatalf("recorded %q, want a loopback address", base)
	}

	// No flags: the project manifest resolves the replica and the replica's data
	// directory holds the address (§17.1).
	res := cli(t, dir, "inspect")
	if res.Code != exitOK {
		t.Fatalf("allons inspect exited %d against a running replica\n%s%s", res.Code, res.Out, res.Err)
	}
	for _, want := range []string{"dev.example.bound", strings.TrimSpace(string(base)), dataDir} {
		if !strings.Contains(res.Out, want) {
			t.Errorf("`allons inspect` does not report %q:\n%s", want, res.Out)
		}
	}

	// And the panels are really being fetched over that port: `ops` reads a
	// second route on the same address.
	if res := cli(t, dir, "inspect", "ops"); res.Code != exitOK {
		t.Errorf("allons inspect ops exited %d\n%s%s", res.Code, res.Out, res.Err)
	}

	// After a clean shutdown the address is gone, so the CLI reports the replica
	// as stopped rather than as a crash — a stale file is what makes "nothing is
	// listening there" mean something.
	if err := app.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	res = cli(t, dir, "inspect")
	if res.Code != exitFailed {
		t.Fatalf("after Close, `allons inspect` exited %d, want %d\n%s%s",
			res.Code, exitFailed, res.Out, res.Err)
	}
	for _, want := range []string{"is not running", "no inspector address is recorded", "allons dev"} {
		if !strings.Contains(res.Err, want) {
			t.Errorf("the stopped-replica message does not say %q:\n%s", want, res.Err)
		}
	}
	if strings.Contains(res.Err, "nothing is listening there") {
		t.Errorf("a clean shutdown left a stale address behind, so the crash signature fired:\n%s", res.Err)
	}
}

// `allons inspect --open` probes the panels before launching a browser, so it is
// the other verb that depends on the port existing — and now resolves the address
// without `--url`.
//
// PATH is emptied so the suite launches no browser: the probe and the resolved
// address are what this asserts, and a test that opened a tab on every run would
// be uninstallable in CI and unbearable locally.
func TestInspectOpenResolvesTheRecordedAddress(t *testing.T) {
	_, dir, dataDir := startedReplica(t)
	t.Setenv("PATH", t.TempDir())

	base, err := os.ReadFile(filepath.Join(dataDir, endpointFile))
	if err != nil {
		t.Fatal(err)
	}
	res := cli(t, dir, "inspect", "--open", "--json")
	if res.Code != exitOK {
		t.Fatalf("allons inspect --open exited %d\n%s%s", res.Code, res.Out, res.Err)
	}
	want := strings.TrimSpace(string(base)) + inspectorRoute
	if !strings.Contains(res.Out, want) {
		t.Errorf("--open did not resolve %q:\n%s", want, res.Out)
	}
}
