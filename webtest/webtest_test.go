package webtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/web"
)

// The fixture is a whole application: a config, routes, and hand-written
// handlers. It is deliberately not the notes example — webtest must be provable
// without generated code, or every failure here would have two suspects.

const topicThings = "local:things-changed"

type fixture struct{ app *local.App }

func fixtureConfig() local.Config {
	return local.Config{
		AppID: "dev.example.webtest",
		Schema: local.Schema{
			Models: []local.Model{{Name: "Thing", Package: "things", Table: "things", Topic: topicThings}},
		},
		// The welcome path is the application's to own, so NoWorkspace has
		// something specific to assert the redirect against (DESIGN.md §11.1).
		Bootstrap: local.CustomBootstrap("/welcome"),
		Routes:    func(a *local.App) http.Handler { return fixtureRoutes(&fixture{app: a}) },
	}
}

func fixtureRoutes(h *fixture) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /page", web.Handler(h.page))
	mux.Handle("GET /welcome", web.Handler(h.welcome))
	mux.Handle("GET /redirect", web.Handler(h.redirect))
	mux.Handle("POST /things", web.Handler(h.create))
	mux.Handle("POST /upload", web.Handler(h.upload))
	mux.Handle("GET /guarded", local.RequireWorkspace(web.Handler(h.page)))
	return mux
}

// page serves the same markup as a bookmarkable page and as a swap target.
func (h *fixture) page(w http.ResponseWriter, r *http.Request) error {
	return web.Render(w, r, layout, markup(listHTML))
}

func (h *fixture) welcome(w http.ResponseWriter, r *http.Request) error {
	return web.Render(w, r, layout, markup(`<h1 id="welcome">Create a workspace</h1>`))
}

func (h *fixture) redirect(w http.ResponseWriter, r *http.Request) error {
	return web.Redirect(w, r, "/page")
}

type thingForm struct {
	Title string `form:"title" validate:"required"`
}

// create is the shape DESIGN.md §13.5's worked example posts to: a 422 fragment
// naming the field for an empty title, a committed change and a rendered card
// otherwise.
func (h *fixture) create(w http.ResponseWriter, r *http.Request) error {
	form, err := web.Bind[thingForm](r, fieldErrors)
	if err != nil {
		return err
	}

	ws := local.WorkspaceFrom(r.Context())
	id := local.NewID()
	err = ws.Commit(r.Context(), func(tx *local.Tx) error {
		tx.Notify(topicThings, local.EntityRef{Model: "things", ID: id, Fields: []string{"title"}})
		return nil
	})
	if err != nil {
		return err
	}
	return web.Fragment(w, r, markup(fmt.Sprintf(
		`<article class="card" data-id=%q><h2>%s</h2></article>`, id.String(), form.Title)))
}

type uploadForm struct {
	Note string `form:"note"`
}

func (h *fixture) upload(w http.ResponseWriter, r *http.Request) error {
	form, err := web.Bind[uploadForm](r, fieldErrors)
	if err != nil {
		return err
	}
	f, hdr, err := web.File(r, "cover")
	if errors.Is(err, web.ErrNoFile) {
		// An absent file is a different failure from a broken one, and the
		// framework keeps them distinguishable so a handler can say which
		// (DESIGN.md §3.4).
		return local.Malformed("no cover was attached", nil)
	}
	if err != nil {
		return err
	}
	defer f.Close()

	content, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	return web.Fragment(w, r, markup(fmt.Sprintf(
		`<p id="upload" data-file="%s" data-bytes="%d" data-note="%s">%s</p>`,
		hdr.Filename, len(content), form.Note, content)))
}

// fieldErrors renders the 422 body. The wording lives in the application, which
// is the whole point of ValidationError carrying codes rather than sentences
// (DESIGN.md §3.4).
func fieldErrors(err error) web.Component {
	var ve *local.ValidationError
	if !errors.As(err, &ve) {
		return markup(`<div class="error">Something was wrong with that form.</div>`)
	}
	var b strings.Builder
	b.WriteString(`<form id="new-thing">`)
	for _, f := range ve.Fields {
		fmt.Fprintf(&b, `<div class="error" data-error="%s">%s</div>`, f.Field, sentence(f))
	}
	b.WriteString(`</form>`)
	return markup(b.String())
}

func sentence(f local.FieldError) string {
	if f.Field == "title" && f.Code == "required" {
		return "Title is required"
	}
	return f.Field + " is not valid"
}

const listHTML = `<main id="app" class="page wide" data-view="things">
  <ul id="list" class="items">
    <li class="item first" data-id="1">alpha</li>
    <li class="item" data-id="2">beta</li>
    <li class="item featured" data-id="3"><b>gamma</b> tail</li>
  </ul>
  <p class="item">loose text</p>
</main>`

func markup(s string) web.Component {
	return web.ComponentFunc(func(_ context.Context, w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	})
}

func layout(c web.Component) web.Component {
	return web.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		if _, err := io.WriteString(w, `<!doctype html><html lang="en"><head><title>fixture</title></head><body>`); err != nil {
			return err
		}
		if err := c.Render(ctx, w); err != nil {
			return err
		}
		_, err := io.WriteString(w, `</body></html>`)
		return err
	})
}

// ── the replica ─────────────────────────────────────────────────────────────

func TestNewActivatesAWorkspace(t *testing.T) {
	c := New(t, fixtureConfig())

	if got := c.Workspace().Name(); got != WorkspaceName {
		t.Errorf("workspace name = %q, want %q", got, WorkspaceName)
	}
	if got := len(c.App().Workspaces()); got != 1 {
		t.Errorf("%d workspaces, want exactly 1 — New must not leave a bootstrap workspace behind", got)
	}
	// The workspace resolves through the middleware, not just through the App:
	// a route that requires one is reachable.
	c.Get("/guarded").AssertStatus(http.StatusOK)
}

func TestNoWorkspaceReachesTheWelcomePath(t *testing.T) {
	c := New(t, fixtureConfig()).NoWorkspace()

	if _, ok := c.App().Active(); ok {
		t.Fatal("NoWorkspace left a workspace active")
	}
	if n := len(c.App().Workspaces()); n != 0 {
		t.Errorf("%d workspaces, want none", n)
	}

	// RequireWorkspace redirects rather than erroring, in both forms
	// (DESIGN.md §11.1).
	c.Get("/guarded").
		AssertStatus(http.StatusSeeOther).
		AssertRedirect("/welcome")
	c.Partial().Get("/guarded").
		AssertStatus(http.StatusOK).
		AssertRedirect("/welcome")
}

// A default-configured application creates a workspace during Open, so
// NoWorkspace has to discard it to reach first launch at all.
func TestNoWorkspaceDiscardsWhatTheBootstrapCreated(t *testing.T) {
	cfg := fixtureConfig()
	cfg.Bootstrap = nil // the default: AutoWorkspace("Personal")

	c := New(t, cfg).NoWorkspace()
	if _, ok := c.App().Active(); ok {
		t.Fatal("NoWorkspace left the auto-created workspace active")
	}
	if n := len(c.App().Workspaces()); n != 0 {
		t.Errorf("%d workspaces, want none", n)
	}
}

func TestNoWorkspaceAfterARequestFailsLoudly(t *testing.T) {
	msg := expectFailure(t, func(c *Client) {
		c.Get("/page")
		c.NoWorkspace()
	})
	if !strings.Contains(msg, "before the first request") {
		t.Errorf("message = %q, want it to say when NoWorkspace must be called", msg)
	}
}

// ── full page versus fragment ───────────────────────────────────────────────

func TestOneHandlerServesBothForms(t *testing.T) {
	c := New(t, fixtureConfig())

	c.Get("/page").
		AssertStatus(http.StatusOK).
		AssertFullPage().
		Select("main#app ul#list li").AssertCount(3)

	c.Partial().Get("/page").
		AssertStatus(http.StatusOK).
		AssertFragment().
		Select("#list").AssertCount(1)

	// The same client issued both, which is the property that makes the
	// comparison meaningful: one replica, one handler, one dataset.
	if v := c.Get("/page").Header("Vary"); !strings.Contains(v, "HX-Request") {
		t.Errorf("Vary = %q, want it to name the headers the body depends on", v)
	}
}

// A boosted request is an ordinary navigation wearing htmx's clothes, so it
// wants the layout. It is the case that proves Partial() sets the headers the
// framework actually branches on rather than one nothing sends.
func TestBoostedRequestIsAFullPage(t *testing.T) {
	c := New(t, fixtureConfig())
	c.Partial().Header("HX-Boosted", "true").Get("/page").AssertFullPage()
}

func TestFragmentAssertionsExplainTheWrongForm(t *testing.T) {
	full := expectFailure(t, func(c *Client) { c.Get("/page").AssertFragment() })
	if !strings.Contains(full, "full page") || !strings.Contains(full, "Partial()") {
		t.Errorf("message = %q, want it to name the cause and the fix", full)
	}

	frag := expectFailure(t, func(c *Client) { c.Partial().Get("/page").AssertFullPage() })
	if !strings.Contains(frag, "doctype") {
		t.Errorf("message = %q, want it to name what a full page is missing", frag)
	}
}

// ── failure messages ────────────────────────────────────────────────────────

func TestStatusFailureCarriesTheBody(t *testing.T) {
	msg := expectFailure(t, func(c *Client) {
		c.Partial().Post("/things", url.Values{"title": {""}}).AssertStatus(http.StatusOK)
	})

	for _, want := range []string{
		"status = 422, want 200",
		"POST /things",
		`data-error="title"`,
		"Title is required",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("failure message does not contain %q:\n%s", want, msg)
		}
	}
}

func TestFailureMessageTruncatesAHugeBody(t *testing.T) {
	r := &Response{
		method: "GET",
		path:   "/x",
		rec:    httptest.NewRecorder(),
		body:   strings.Repeat("a", maxBodyBytes*2),
	}

	got := r.describe()
	if !strings.Contains(got, "more bytes") {
		t.Errorf("a %d-byte body was not truncated", maxBodyBytes*2)
	}
	if len(got) > maxBodyBytes*2 {
		t.Errorf("described %d bytes for a truncated body", len(got))
	}
}

// ── redirects ───────────────────────────────────────────────────────────────

func TestAssertRedirectAcceptsBothForms(t *testing.T) {
	c := New(t, fixtureConfig())

	// A full request gets a 303 the browser follows.
	c.Get("/redirect").
		AssertStatus(http.StatusSeeOther).
		AssertRedirect("/page")

	// A partial gets HX-Redirect with a 200: htmx cannot follow a 303 for a
	// swap (DESIGN.md §3.4).
	c.Partial().Get("/redirect").
		AssertStatus(http.StatusOK).
		AssertRedirect("/page")
}

func TestAssertRedirectFailures(t *testing.T) {
	wrong := expectFailure(t, func(c *Client) { c.Get("/redirect").AssertRedirect("/elsewhere") })
	if !strings.Contains(wrong, `Location = "/page", want "/elsewhere"`) {
		t.Errorf("message = %q, want both locations", wrong)
	}

	none := expectFailure(t, func(c *Client) { c.Get("/page").AssertRedirect("/page") })
	if !strings.Contains(none, "not a redirect") {
		t.Errorf("message = %q, want it to say the response was not a redirect", none)
	}
}

// ── events ──────────────────────────────────────────────────────────────────

func TestEventsAreObservedNotAwaited(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()

	c.Post("/things", url.Values{"title": {"draft"}}).
		AssertStatus(http.StatusOK).
		AssertEvents(topicThings)

	// A read publishes nothing, and neither does a mutation that never
	// committed.
	c.Get("/page").AssertNoEvents()
	c.Post("/things", url.Values{"title": {""}}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertNoEvents()
}

// The event a mutation causes carries the origin the bridge suppresses on
// (DESIGN.md §11.3). Asserting it here is what makes Events() worth exposing.
func TestEventCarriesItsOrigin(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()

	resp := c.Post("/things", url.Values{"title": {"draft"}}).AssertEvents(topicThings)
	ev := resp.Events()[0]
	if ev.Detail.Workspace != c.Workspace().ID().String() {
		t.Errorf("event workspace = %q, want the active workspace", ev.Detail.Workspace)
	}
	if ev.Detail.Origin == nil || ev.Detail.Origin.Request == "" {
		t.Errorf("event has no request origin: %+v", ev.Detail)
	}
	if got := resp.Header("X-Allons-Request"); got != ev.Detail.Origin.Request {
		t.Errorf("origin request = %q, response says %q — the bridge matches these",
			ev.Detail.Origin.Request, got)
	}
}

// The bus coalesces on an 80 ms debounce with a 500 ms ceiling (DESIGN.md
// §11.3), so a helper that got this wrong would pass most of the time. Fifty
// iterations under -race is what turns "passed" into evidence.
func TestEventAssertionsAreNotTimingDependent(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()

	for i := range 50 {
		c.Post("/things", url.Values{"title": {fmt.Sprintf("draft-%d", i)}}).
			AssertStatus(http.StatusOK).
			AssertEvents(topicThings)
		c.Get("/page").AssertNoEvents()
	}
}

func TestEventAssertionFailuresListWhatFired(t *testing.T) {
	missing := expectFailure(t, func(c *Client) {
		c.Partial().Post("/things", url.Values{"title": {"draft"}}).AssertEvents("local:notes-changed")
	})
	if !strings.Contains(missing, "no local:notes-changed event") || !strings.Contains(missing, topicThings) {
		t.Errorf("message = %q, want the missing topic and the published one", missing)
	}

	extra := expectFailure(t, func(c *Client) {
		c.Partial().Post("/things", url.Values{"title": {"draft"}}).AssertNoEvents()
	})
	if !strings.Contains(extra, topicThings) {
		t.Errorf("message = %q, want the topic that fired", extra)
	}
}

// ── uploads ─────────────────────────────────────────────────────────────────

func TestUploadReachesAMultipartHandler(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()

	// Text fields and the file travel in one body, which is what a browser
	// posts and what web.Bind plus web.File read (DESIGN.md §3.4).
	c.Upload("cover", "shot.png", strings.NewReader("hello")).
		Post("/upload", url.Values{"note": {"a caption"}}).
		AssertStatus(http.StatusOK).
		AssertFragment().
		Select("#upload").
		AssertAttr("data-file", "shot.png").
		AssertAttr("data-bytes", "5").
		AssertAttr("data-note", "a caption").
		AssertText("hello")
}

func TestUploadDoesNotLeakToTheParentClient(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()
	c.Upload("cover", "shot.png", strings.NewReader("hello")).
		Post("/upload", nil).AssertStatus(http.StatusOK)

	// The client Upload derived from is untouched, so the next request has no
	// file part and the handler's web.File says so.
	c.Post("/upload", nil).AssertStatus(http.StatusBadRequest)
}

// ── selection ───────────────────────────────────────────────────────────────

func TestSelectorSubset(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()
	page := c.Get("/page")

	for _, tc := range []struct {
		sel   string
		count int
		text  string
	}{
		{"li", 3, "alpha"},
		{"#list", 1, "alpha beta gamma tail"},
		{".featured", 1, "gamma tail"},
		{".item", 4, "alpha"},
		{"[data-id]", 3, "alpha"},
		{"[data-id=2]", 1, "beta"},
		{`[data-view="things"]`, 1, "alpha beta gamma tail loose text"},
		{"[data-view='things']", 1, "alpha beta gamma tail loose text"},
		{"li.item.featured", 1, "gamma tail"},
		{"ul#list", 1, "alpha beta gamma tail"},
		{"li[data-id=3]", 1, "gamma tail"},
		{"ul li", 3, "alpha"},
		{"#list .item", 3, "alpha"},
		{"main ul li.featured", 1, "gamma tail"},
		{"main .item", 4, "alpha"},
		{"ol li", 0, ""},
		{"[data-id=99]", 0, ""},
	} {
		t.Run(tc.sel, func(t *testing.T) {
			n := page.Select(tc.sel)
			n.AssertCount(tc.count)
			if tc.count > 0 {
				n.AssertText(tc.text)
			}
		})
	}
}

// Parsing a fragment in body context is what keeps this honest: html.Parse
// would synthesise the very element the fragment is asserted not to have.
func TestFragmentHasNoSynthesisedDocument(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()
	c.Get("/page").Select("html").AssertCount(0)
	c.Get("/page").Select("body").AssertCount(0)

	// The full page has both, from its own markup.
	full := New(t, fixtureConfig()).Get("/page")
	full.Select("html").AssertCount(1)
	full.Select("head title").AssertText("fixture")
}

func TestUnsupportedSelectorsFailByName(t *testing.T) {
	for _, tc := range []struct{ sel, want string }{
		{"ul > li", "child combinator"},
		{"ul>li", "child combinator"},
		{"li + li", "adjacent-sibling"},
		{"li ~ li", "sibling combinator"},
		{"li, p", "selector lists"},
		{"li:first-child", "pseudo-class"},
		{"li::before", "pseudo-element"},
		{"*", "universal selector"},
		{"[data-id^=1]", `"^="`},
		{"[data-id*=1]", `"*="`},
		{"", "empty CSS selector"},
		{"#", "missing an id"},
		{".", "missing a class"},
		{"[data-id", "unclosed ["},
		{"[]", "no name"},
		{"!bad", "cannot parse"},
	} {
		t.Run(tc.sel, func(t *testing.T) {
			msg := expectFailure(t, func(c *Client) { c.Get("/page").Select(tc.sel) })
			if !strings.Contains(msg, tc.want) {
				t.Errorf("message = %q, want it to name %q", msg, tc.want)
			}
			if !strings.Contains(msg, "webtest supports") {
				t.Errorf("message = %q, want the supported grammar", msg)
			}
		})
	}
}

func TestNodeAssertions(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()
	page := c.Get("/page")

	page.Select("li.first").
		AssertText("alpha").
		AssertContains("alph").
		AssertAttr("data-id", "1").
		AssertCount(1)

	if got := page.Select("li").Count(); got != 3 {
		t.Errorf("Count = %d, want 3", got)
	}
	if v, ok := page.Select("#app").Attr("data-view"); !ok || v != "things" {
		t.Errorf("Attr = %q, %v", v, ok)
	}
	if _, ok := page.Select("#app").Attr("data-missing"); ok {
		t.Error("Attr reported an absent attribute as present")
	}
	if _, ok := page.Select("#nothing").Attr("id"); ok {
		t.Error("Attr on an empty selection reported a value")
	}
}

func TestNodeAssertionsExplainAnEmptySelection(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func(*Node)
	}{
		{"AssertText", func(n *Node) { n.AssertText("x") }},
		{"AssertContains", func(n *Node) { n.AssertContains("x") }},
		{"AssertAttr", func(n *Node) { n.AssertAttr("id", "x") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := expectFailure(t, func(c *Client) { tc.fn(c.Get("/page").Select("#nothing")) })
			if !strings.Contains(msg, "matched no element") {
				t.Errorf("message = %q, want it to say the selector matched nothing", msg)
			}
			// The body travels with it, which is how a developer sees what the
			// markup actually was.
			if !strings.Contains(msg, `id="app"`) {
				t.Errorf("message = %q, want the response body", msg)
			}
		})
	}
}

func TestNodeFailuresNameTheSelector(t *testing.T) {
	msg := expectFailure(t, func(c *Client) { c.Get("/page").Select("li").AssertText("beta") })
	if !strings.Contains(msg, `"li" text = "alpha", want "beta"`) {
		t.Errorf("message = %q", msg)
	}

	count := expectFailure(t, func(c *Client) { c.Get("/page").Select("li").AssertCount(9) })
	if !strings.Contains(count, `matched 3 element(s), want 9`) {
		t.Errorf("message = %q", count)
	}

	attr := expectFailure(t, func(c *Client) { c.Get("/page").Select("#app").AssertAttr("data-view", "notes") })
	if !strings.Contains(attr, `data-view = "things", want "notes"`) {
		t.Errorf("message = %q", attr)
	}
}

// ── the worked example ──────────────────────────────────────────────────────

// DESIGN.md §13.5's example, against the fixture. If this stops compiling or
// stops passing, the documented API and the shipped one have diverged.
func TestTheDesignExample(t *testing.T) {
	c := New(t, fixtureConfig()).Partial()

	c.Post("/things", url.Values{"title": {""}}).
		AssertStatus(422).
		AssertFragment().
		Select("[data-error=title]").AssertText("Title is required")

	c.Post("/things", url.Values{"title": {"draft"}}).
		AssertStatus(200).
		AssertEvents(topicThings)
}

// ── failure capture ─────────────────────────────────────────────────────────

// errAssertionFailed unwinds an assertion the way testing.T.FailNow does, so a
// chained assertion after a failure never runs.
var errAssertionFailed = errors.New("webtest: assertion failed")

// recorder stands in for *testing.T so that this package can read the messages
// its own assertions produce. Everything that is not a failure delegates to the
// real T, so temporary directories and cleanups behave normally.
type recorder struct {
	t   *testing.T
	msg string
}

func (r *recorder) Helper()                         {}
func (r *recorder) Cleanup(fn func())               { r.t.Cleanup(fn) }
func (r *recorder) TempDir() string                 { return r.t.TempDir() }
func (r *recorder) Logf(format string, args ...any) { r.t.Logf(format, args...) }
func (r *recorder) Fatalf(format string, args ...any) {
	r.msg = fmt.Sprintf(format, args...)
	panic(errAssertionFailed)
}

// expectFailure runs fn against a client whose failures are captured, and
// returns the message. A failure is what it is testing for, so fn not failing
// is itself a failure.
func expectFailure(t *testing.T, fn func(c *Client)) string {
	t.Helper()

	rec := &recorder{t: t}
	failed := false
	func() {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v != errAssertionFailed {
				panic(v)
			}
			failed = true
		}()
		fn(newClient(rec, fixtureConfig()))
	}()

	if !failed {
		t.Fatal("expected an assertion failure, got none")
	}
	return rec.msg
}
