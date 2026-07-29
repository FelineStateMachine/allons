// Package wailsapp is the desktop adapter: one function that owns an
// application's whole lifecycle.
//
// local.Open, local.App.Start, and local.App.Close stay public for tests, the
// CLI, and headless operation. But every desktop application repeats the same
// four-step dance — bind the Wails context, start after startup, close on
// shutdown, own cancellation correctly — and getting the context ownership
// subtly wrong is a real failure mode: events emitted against a dead context
// are silently dropped, which looks exactly like a replication bug and is not
// one (DESIGN.md §3.7).
package wailsapp

import (
	"context"
	"errors"
	"fmt"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/events"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// Run opens the application, hands its handler to the Wails asset server,
// starts it once the WebView context exists, and closes it cleanly on
// shutdown. It returns when the window closes.
//
// opts may be nil. Any OnStartup or OnShutdown the caller supplies still runs:
// the framework's own work wraps it rather than replacing it, so an
// application does not have to choose between its own hooks and the framework
// lifecycle.
func Run(cfg local.Config, opts *options.App) error {
	// A background context, not one derived from Wails: Open must complete
	// before the window exists, and tying it to a context Wails owns would make
	// startup failures depend on window creation succeeding first.
	ctx := context.Background()

	app, err := local.Open(ctx, cfg)
	if err != nil {
		return fmt.Errorf("wailsapp: open: %w", err)
	}

	if opts == nil {
		opts = &options.App{}
	}
	if opts.Title == "" {
		opts.Title = cfg.AppID
	}
	if opts.AssetServer == nil {
		opts.AssetServer = &assetserver.Options{}
	}
	if opts.AssetServer.Handler != nil {
		return errors.New("wailsapp: options.App.AssetServer.Handler is already set — " +
			"the framework installs its own handler, which wraps Config.Routes. " +
			"Put application routes in Config.Routes instead")
	}
	opts.AssetServer.Handler = app.Handler()

	userStartup, userShutdown := opts.OnStartup, opts.OnShutdown
	var startErr error

	opts.OnStartup = func(wctx context.Context) {
		// The bus emits against the Wails context, which is only valid between
		// startup and shutdown. Binding here rather than in Open is what keeps
		// events from being emitted against a context that is not yet — or no
		// longer — alive.
		app.Events().BindEmitter(func(topic string, detail events.Detail) {
			wailsruntime.EventsEmit(wctx, topic, detail)
		})
		if err := app.Start(wctx); err != nil {
			startErr = fmt.Errorf("wailsapp: start: %w", err)
			wailsruntime.Quit(wctx)
			return
		}
		if userStartup != nil {
			userStartup(wctx)
		}
	}

	opts.OnShutdown = func(wctx context.Context) {
		if userShutdown != nil {
			userShutdown(wctx)
		}
		// Detached from the Wails context on purpose: shutdown has already
		// begun cancelling it, and a Close that inherits a cancelled context
		// skips the WAL checkpoint. local.App.Close applies its own bounded
		// deadline (DESIGN.md §16.4), so this cannot hang the quit.
		if err := app.Close(context.WithoutCancel(wctx)); err != nil {
			wailsruntime.LogErrorf(wctx, "allons: shutdown: %v", err)
		}
	}

	if err := wails.Run(opts); err != nil {
		return fmt.Errorf("wailsapp: run: %w", err)
	}
	return startErr
}
