//go:build dev || allons_dev

package local

import (
	"context"
	"log/slog"

	"github.com/FelineStateMachine/allons/local/devserve"
)

// The dev build's localhost listener (DESIGN.md §14.5, §17).
//
// `dev` binds a real localhost port per replica so the inspector is reachable
// from outside the application process. Wails' asset server hands the WebView
// requests in-process, which is enough for the window and no help at all to
// `allons inspect`, to a browser tab, or to `curl` — so this file adds a second
// front door onto the *same* handler rather than a second handler.
//
// It lives beside inspector_dev.go and shares its tag split for one reason: a
// release binary must contain no reference to local/devserve, so the linker
// keeps none of it. §14.5's promise is about the binary, and the only way to keep
// that promise is for the release build to have no import to drop — see
// devserver_release.go, which names the package nowhere.
//
// The security bargain this port makes, and why it is a dev-only one, is written
// out in local/devserve's package comment. In one line: an attacker who can
// reach this port can already read the workspace's SQLite files, which hold
// strictly more than the panels do — which is true on a developer's machine and
// is exactly what must never be assumed about a user's.

// listen binds the port and records the address. A pointer receiver because the
// server is stored back into the appImpl's own devKit field.
func (k *devKit) listen(a *appImpl) error {
	port, err := devserve.PortFromEnv()
	if err != nil {
		return err
	}
	srv, err := devserve.Start(devserve.Options{
		Handler: a.handler,
		DataDir: a.dataDir,
		Port:    port,
		Log:     a.log,
	})
	if err != nil {
		return err
	}
	k.srv = srv

	// The inspector's own address, not just the base: this line is what a
	// developer copies when the ready line has scrolled away.
	a.log.Info("developer inspector listening",
		slog.String("url", srv.URL()+"/_allons/dev"),
		slog.String("recorded", devserve.EndpointFile))
	return nil
}

// stop closes the listener and removes the recorded address. Called first in
// App.Close, because §16.4's order starts with "stop accepting HTTP" — and
// because a recorded address that outlives the process is what makes `allons
// inspect` report a crash for an orderly quit.
func (k *devKit) stop(ctx context.Context) error {
	if k.srv == nil {
		return nil
	}
	srv := k.srv
	k.srv = nil
	return srv.Close(ctx)
}
