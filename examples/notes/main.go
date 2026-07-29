// Command notes is the framework's compile-checked vertical slice: every line
// needed to create a workspace, create a note, edit it, and render the result.
//
// It is a contract rather than a demo (DESIGN.md §4.5). It is built and vetted
// by CI, so a signature that drifts between the design document and the
// compiler fails a build instead of quietly landing on the daily experience.
package main

import (
	"embed"
	"fmt"
	"net/http"
	"os"

	"github.com/FelineStateMachine/allons/examples/notes/app"
	"github.com/FelineStateMachine/allons/examples/notes/gen"
	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/wailsapp"
	"github.com/wailsapp/wails/v2/pkg/options"
)

//go:embed all:assets
var assets embed.FS

func main() {
	err := wailsapp.Run(
		local.Config{
			AppID:  "dev.example.notes",
			Schema: gen.Schema(),
			Assets: assets,
			Routes: func(a *local.App) http.Handler {
				return app.Routes(&app.Handlers{App: a})
			},
		},
		&options.App{Title: "Notes", Width: 900, Height: 700},
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, "notes:", err)
		os.Exit(1)
	}
}
