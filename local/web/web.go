// Package web is the framework's HTTP edge: rendering, the htmx v4 helpers,
// form binding, and the one place where the framework's small error vocabulary
// becomes a status code (DESIGN.md §3.4, §11.2, §11.3).
//
// Two conventions run through the package. Responses write *and* return an
// error, so a handler always ends in `return web.Something(...)`. Validation is
// an error *value* rather than a write, so a service three layers down can
// `return web.Invalid(...)` and the handler's bare `return err` still renders
// it correctly.
//
// Form[T] uses reflection, and that is deliberate: the framework's
// no-reflection rule governs the replication path, not the HTTP edge
// (DESIGN.md §3.4). Nothing here participates in convergence, so a struct-tag
// binder is ordinary Go. Reducers, codecs, and the schema fingerprint stay
// generated.
package web

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"io"
	"net/http"
	"strings"
	"sync"
)

// ── headers ─────────────────────────────────────────────────────────────────

const (
	// The full-page/partial discriminator.
	//
	// DESIGN.md §11.2 names HX-Request-Type as htmx v4's discriminator. No
	// released htmx sends that header — 2.x does not, and neither does the 4.0
	// beta — so relying on it alone would make every swap render a full page
	// inside a fragment. What htmx actually sends is HX-Request on every
	// htmx-initiated request, plus HX-Boosted when hx-boost intercepted an
	// ordinary navigation, which is a full-page request wearing htmx's clothes.
	//
	// So all three are consulted, HX-Request-Type first: if a future htmx does
	// introduce it, this already honours it, and until then the real headers
	// give the same answer. IsPartial is the only reader.
	headerRequestType = "HX-Request-Type"
	headerRequest     = "HX-Request"
	headerBoosted     = "HX-Boosted"

	// headerEcho carries this response's verdict on its own change event
	// (DESIGN.md §11.3). The bridge holds an event until the response that
	// caused it says whether it already rendered the result.
	headerEcho = "X-Allons-Echo"

	headerRedirect = "HX-Redirect"
	headerRetarget = "HX-Retarget"
)

const (
	// echoSuppress means this response already rendered committed state, so
	// firing the change event too would cost a redundant round-trip and a
	// visible flicker.
	echoSuppress = "suppress"

	// echoDispatch means nothing was rendered here; let the event drive the
	// refresh. This is the default everywhere the answer is unclear, because a
	// redundant refresh costs a round-trip while a wrongly suppressed one
	// leaves the user looking at data that silently did not update.
	echoDispatch = "dispatch"
)

const contentTypeHTML = "text/html; charset=utf-8"

// ── components ──────────────────────────────────────────────────────────────

// Component is anything that can render itself. It is structurally identical
// to templ.Component, so templ components satisfy it without templ appearing
// anywhere in the framework's imports (DESIGN.md §3.4).
type Component interface {
	Render(ctx context.Context, w io.Writer) error
}

// Layout wraps a fragment in the page shell. Render applies one for a
// full-page request and skips it for a partial, which is what lets a single
// handler serve both a bookmarkable page and an htmx swap target.
type Layout func(Component) Component

type componentFunc func(context.Context, io.Writer) error

func (f componentFunc) Render(ctx context.Context, w io.Writer) error { return f(ctx, w) }

// ComponentFunc adapts a plain function to Component, for the cases where
// defining a type would be noise.
func ComponentFunc(fn func(context.Context, io.Writer) error) Component {
	return componentFunc(fn)
}

// HTML renders the named template from t with data. An empty name executes t
// itself, so a single-template file needs no name.
func HTML(t *template.Template, name string, data any) Component {
	return componentFunc(func(ctx context.Context, w io.Writer) error {
		if name == "" {
			return t.Execute(w, data)
		}
		return t.ExecuteTemplate(w, name, data)
	})
}

// ── responses ───────────────────────────────────────────────────────────────

// Render picks full page versus fragment from htmx v4's HX-Request-Type header
// (DESIGN.md §11.2). A full request renders layout(frag); a partial renders
// frag alone. The same handler therefore serves a bookmarkable page and a swap
// target, so view-source, back/forward, and a hard reload all keep working.
//
// A nil layout renders the fragment either way.
func Render(w http.ResponseWriter, r *http.Request, layout Layout, frag Component) error {
	// The response body depends on the header, so caches and the WebView must
	// be told not to reuse one form for the other.
	w.Header().Add("Vary", headerRequestType+", "+headerRequest+", "+headerBoosted)

	c := frag
	if !IsPartial(r) && layout != nil {
		c = layout(frag)
	}
	return writeComponent(w, r, http.StatusOK, echoSuppress, c)
}

// Fragment renders just the component, for hx-swap targets and out-of-band
// updates. Like Render it suppresses this request's own change event, because
// the bytes it writes are already committed state.
func Fragment(w http.ResponseWriter, r *http.Request, c Component) error {
	return writeComponent(w, r, http.StatusOK, echoSuppress, c)
}

// Redirect sends the browser elsewhere: HX-Redirect with a 200 for a partial
// request, a 303 otherwise.
//
// The verdict is dispatch. A redirect renders nothing here, and the page that
// results from following it may well be a different one than the change event
// would refresh.
func Redirect(w http.ResponseWriter, r *http.Request, to string) error {
	h := w.Header()
	h.Set(headerEcho, echoDispatch)
	if IsPartial(r) {
		// htmx cannot follow a 303 for a swap — the XHR would follow it
		// transparently and swap the wrong document — so the location travels
		// as a header instead.
		h.Set(headerRedirect, to)
		w.WriteHeader(http.StatusOK)
		return nil
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
	return nil
}

// NoContent returns 204 and lets this request's change event drive the refresh
// instead of rendering here (DESIGN.md §11.3).
func NoContent(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set(headerEcho, echoDispatch)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// Retarget redirects this response's swap to a different element via
// HX-Retarget — an error banner at the top of the page rather than inside the
// form that failed, for instance.
func Retarget(w http.ResponseWriter, sel string) {
	w.Header().Set(headerRetarget, sel)
}

// IsPartial reports whether htmx asked for a fragment rather than a full page.
// It is the only reader of HX-Request-Type in the framework.
//
// An absent header means an ordinary browser navigation — a bookmark, a
// reload, a link opened from outside — which is a full page.
func IsPartial(r *http.Request) bool {
	switch strings.ToLower(r.Header.Get(headerRequestType)) {
	case "full":
		return false
	case "":
		// Fall through to the headers htmx actually sends.
	default:
		return true
	}
	if !truthy(r.Header.Get(headerRequest)) {
		return false
	}
	// A boosted request replaces the whole document, so it wants the layout
	// even though htmx issued it.
	return !truthy(r.Header.Get(headerBoosted))
}

// truthy reads htmx's boolean header convention, which is the literal string
// "true". Anything else — including the header being absent — is false.
func truthy(v string) bool { return strings.EqualFold(v, "true") }

// writeComponent renders into a buffer before touching the ResponseWriter.
//
// Streaming straight to the socket would commit the status line before the
// component finished, so a template that fails halfway would produce a 200
// followed by truncated HTML and no way to report the failure. Buffering keeps
// the status honest: a render error becomes a 500 that Handler can map.
func writeComponent(w http.ResponseWriter, r *http.Request, status int, echo string, c Component) error {
	buf := getBuf()
	defer putBuf(buf)

	if err := c.Render(r.Context(), buf); err != nil {
		return err
	}
	h := w.Header()
	h.Set("Content-Type", contentTypeHTML)
	h.Set(headerEcho, echo)
	w.WriteHeader(status)
	_, err := w.Write(buf.Bytes())
	return err
}

// ── out-of-band swaps ───────────────────────────────────────────────────────

const oobAttr = ` hx-swap-oob="true"`

// OOB marks a component as an out-of-band swap, so it updates its own element
// rather than the request's target — an unread badge alongside the card that
// changed, for instance.
//
// The attribute is injected into the component's first element rather than
// added to a new wrapper, because htmx matches an out-of-band swap by the
// element's own id: a wrapper would swap the wrong node.
func OOB(c Component) Component {
	return componentFunc(func(ctx context.Context, w io.Writer) error {
		buf := getBuf()
		defer putBuf(buf)

		if err := c.Render(ctx, buf); err != nil {
			return err
		}
		out, err := injectOOB(buf.Bytes())
		if err != nil {
			return err
		}
		_, err = w.Write(out)
		return err
	})
}

// errNoElement means OOB was handed a component that rendered no element to
// mark. It is a programming error rather than a user-visible failure, so it
// travels as an ordinary error and lands in the 500 path with the detail in
// the log.
var errNoElement = errors.New("web: OOB: component rendered no element to mark; " +
	"an out-of-band swap needs an element with an id")

func injectOOB(b []byte) ([]byte, error) {
	i := 0
	for i < len(b) {
		for i < len(b) && isSpaceByte(b[i]) {
			i++
		}
		if i >= len(b) || b[i] != '<' {
			return nil, errNoElement
		}
		// Doctypes, comments, and processing instructions are not elements;
		// skip them and keep looking for the first real tag.
		if bytes.HasPrefix(b[i:], []byte("<!")) || bytes.HasPrefix(b[i:], []byte("<?")) {
			j := bytes.IndexByte(b[i:], '>')
			if j < 0 {
				return nil, errNoElement
			}
			i += j + 1
			continue
		}
		end := tagEnd(b, i)
		if end < 0 {
			return nil, errNoElement
		}
		at := end
		if b[at-1] == '/' { // <br/> keeps its slash last
			at--
		}
		out := make([]byte, 0, len(b)+len(oobAttr))
		out = append(out, b[:at]...)
		out = append(out, oobAttr...)
		out = append(out, b[at:]...)
		return out, nil
	}
	return nil, errNoElement
}

// tagEnd returns the index of the '>' closing the tag that starts at i,
// ignoring '>' inside a quoted attribute value.
func tagEnd(b []byte, i int) int {
	var quote byte
	for j := i; j < len(b); j++ {
		switch {
		case quote != 0:
			if b[j] == quote {
				quote = 0
			}
		case b[j] == '"' || b[j] == '\'':
			quote = b[j]
		case b[j] == '>':
			return j
		}
	}
	return -1
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

// ── buffer pool ─────────────────────────────────────────────────────────────

var bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func getBuf() *bytes.Buffer {
	b, _ := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

// putBuf drops buffers that one huge response grew, so a single large page
// does not pin megabytes for the life of the process.
func putBuf(b *bytes.Buffer) {
	const maxRetained = 1 << 20
	if b.Cap() > maxRetained {
		return
	}
	bufPool.Put(b)
}
