package inspector

import (
	"bytes"
	"embed"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
)

//go:embed panels.html
var files embed.FS

// Parsed at init so a broken template fails at startup rather than on the
// request that happens to reach it — the same rule the example application
// follows, and it matters more here: the request that reaches the inspector is
// one where something is already wrong.
var tmpl = template.Must(template.New("inspector").Funcs(funcs).ParseFS(files, "panels.html"))

var funcs = template.FuncMap{
	// short is §14.2's identifier convention: the first 8 hex characters. Full
	// identifiers are available in the JSON form and behind the explain links,
	// which is the progressive disclosure §14.6 asks for.
	"short": shortHex,

	"join": func(v []string) string {
		if len(v) == 0 {
			return "—"
		}
		return strings.Join(v, ", ")
	},

	// or renders a placeholder for an absent value, so a blank cell never reads
	// as a zero or as a value nobody bothered to fill in.
	"or": func(v, fallback string) string {
		if v == "" {
			return fallback
		}
		return v
	},

	// plural keeps "1 operation" from reading as machine output. A diagnostics
	// page is read under pressure and small wrongnesses cost attention.
	"plural": func(n int, noun string) string {
		if n == 1 {
			return "1 " + noun
		}
		return strconv.Itoa(n) + " " + noun + "s"
	},

	// ms renders a duration the way a developer reads one. Anything under a
	// millisecond is shown in microseconds rather than rounded to 0ms, because
	// "0ms" reads as "not measured".
	"ms": func(d time.Duration) string {
		switch {
		case d == 0:
			return "—"
		case d < time.Millisecond:
			return strconv.FormatInt(d.Microseconds(), 10) + "µs"
		case d < time.Second:
			return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 1, 64) + "ms"
		default:
			return d.Round(time.Millisecond).String()
		}
	},

	// hlc shows both halves of a packed clock reading: the wall component, which
	// is what a human correlates against, and the counter, which is what makes
	// two operations in the same millisecond orderable (DESIGN.md §7.2).
	"hlc": func(v uint64) string {
		h := oplog.HLC(v)
		return time.UnixMilli(int64(h.Wall())).Format("15:04:05.000") +
			"+" + strconv.Itoa(int(h.Counter()))
	},
}

// page is the template's view of a snapshot.
type page struct {
	Snapshot
	// Panels is the panel order §14.5's table uses.
	Panels []string
	// Prefix is where the inspector is mounted, so every link inside works
	// whatever the mount point.
	Prefix string
	// Refresh is the meta-refresh interval in seconds, zero for none.
	Refresh int
	// Only renders a single panel, which is what the per-panel URLs serve.
	Only string
	// Focus is the identifier an explain request asked about.
	Focus string
}

// Now is the snapshot's own timestamp, so a rendered page states when it was
// true rather than implying "now".
func (p page) Now() time.Time { return p.CollectedAt }

// Shows reports whether a panel belongs on this render: everything on the index,
// one panel on a per-panel URL.
func (p page) Shows(name string) bool { return p.Only == "" || p.Only == name }

func renderPage(w http.ResponseWriter, p page) {
	writeHTML(w, p)
}

func renderPanel(w http.ResponseWriter, p page, name string) {
	p.Only = name
	writeHTML(w, p)
}

// writeHTML renders into a buffer before touching the ResponseWriter, for the
// reason web.writeComponent does: streaming would commit a 200 before the
// template finished, so a failure halfway would produce truncated HTML with a
// success status and no way to report the fault. On a diagnostics page that is
// the worst possible outcome — it would look like missing data rather than a
// broken renderer.
func writeHTML(w http.ResponseWriter, p page) {
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "page", p); err != nil {
		http.Error(w, "inspector: render: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
