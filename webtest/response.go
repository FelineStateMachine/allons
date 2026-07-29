package webtest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"

	"github.com/FelineStateMachine/allons/local/events"
	"golang.org/x/net/html"
)

// Response is one served request and the change events it caused.
//
// Every assertion fails the test outright rather than marking it failed and
// continuing: the assertions chain, and a chain that keeps going after the
// first failure reports three consequences of one cause.
type Response struct {
	t       testingT
	method  string
	path    string
	partial bool

	rec    *httptest.ResponseRecorder
	body   string
	events []events.Event

	// parsed is the response body as a node tree, produced once on the first
	// Select. Parsing is deferred because most assertions never need it.
	parsed   []*html.Node
	parsedOK bool
}

// Status returns the response status code.
func (r *Response) Status() int { return r.rec.Code }

// Body returns the response body.
func (r *Response) Body() string { return r.body }

// Header returns a response header value, or "".
func (r *Response) Header(name string) string { return r.rec.Header().Get(name) }

// Events returns the change events this request published, coalesced as the bus
// coalesces them (DESIGN.md §11.3).
func (r *Response) Events() []events.Event { return r.events }

// AssertStatus asserts the status code.
func (r *Response) AssertStatus(code int) *Response {
	r.t.Helper()
	if r.rec.Code != code {
		r.fail("status = %d, want %d", r.rec.Code, code)
	}
	return r
}

// AssertHeader asserts a response header's exact value — X-Allons-Echo,
// HX-Retarget, Vary.
func (r *Response) AssertHeader(name, want string) *Response {
	r.t.Helper()
	if got := r.rec.Header().Get(name); got != want {
		r.fail("header %s = %q, want %q", name, got, want)
	}
	return r
}

// AssertContains asserts the body contains a substring. Select is the better
// tool for anything structural; this is for the cases where the markup is not
// the point.
func (r *Response) AssertContains(want string) *Response {
	r.t.Helper()
	if !strings.Contains(r.body, want) {
		r.fail("body does not contain %q", want)
	}
	return r
}

// AssertFragment asserts the response is a fragment: no doctype and no <html>,
// so htmx can swap it into an element (DESIGN.md §11.2).
func (r *Response) AssertFragment() *Response {
	r.t.Helper()
	if marker, ok := pageMarker(r.body); ok {
		hint := ""
		if !r.partial {
			// Overwhelmingly the cause: web.Render only skips the layout for a
			// partial request, and this request did not say it was one.
			hint = "\n  This request was not a partial — use Partial() so web.Render skips the layout."
		}
		r.fail("response is a full page, want a fragment: it contains %s.%s", marker, hint)
	}
	return r
}

// AssertFullPage asserts the response is a whole document: a doctype and an
// <html> element, which is what keeps view-source, bookmarking, and a hard
// reload working (DESIGN.md §11.2).
func (r *Response) AssertFullPage() *Response {
	r.t.Helper()
	lower := strings.ToLower(r.body)
	var missing []string
	if !strings.Contains(lower, "<!doctype") {
		missing = append(missing, "a doctype")
	}
	if !strings.Contains(lower, "<html") {
		missing = append(missing, "an <html> element")
	}
	if len(missing) > 0 {
		hint := ""
		if r.partial {
			hint = "\n  This request was a partial, and web.Render renders the fragment alone for one."
		}
		r.fail("response is missing %s, so it is not a full page.%s",
			strings.Join(missing, " and "), hint)
	}
	return r
}

// AssertRedirect asserts the response redirects to a path, in either of the two
// forms the framework emits: HX-Redirect with a 200 for a partial request, a
// 303 otherwise (DESIGN.md §3.4, §11.1).
func (r *Response) AssertRedirect(to string) *Response {
	r.t.Helper()

	if hx := r.rec.Header().Get("HX-Redirect"); hx != "" {
		if hx != to {
			r.fail("HX-Redirect = %q, want %q", hx, to)
		}
		if r.rec.Code != http.StatusOK {
			// htmx reads the header off the response it got; a 3xx would have
			// been followed by the XHR and swapped as a document instead.
			r.fail("HX-Redirect came with status %d, want 200 — htmx only reads the header off a response it can see", r.rec.Code)
		}
		return r
	}

	loc := r.rec.Header().Get("Location")
	if loc == "" {
		r.fail("not a redirect: neither HX-Redirect nor Location is set, want a redirect to %q", to)
	}
	if r.rec.Code < 300 || r.rec.Code >= 400 {
		r.fail("Location is set but the status is %d, so nothing will follow it", r.rec.Code)
	}
	if loc != to {
		r.fail("Location = %q, want %q", loc, to)
	}
	return r
}

// AssertEvents asserts each named topic was published by this request. Other
// topics may also have fired; AssertNoEvents is the assertion that nothing did.
//
// It is reliable rather than timing-dependent: the client subscribes before the
// request and flushes the bus after it, so no amount of load or coalescing
// changes the answer (DESIGN.md §11.3).
func (r *Response) AssertEvents(topics ...string) *Response {
	r.t.Helper()
	for _, want := range topics {
		found := false
		for _, ev := range r.events {
			if ev.Topic == want {
				found = true
				break
			}
		}
		if !found {
			r.fail("no %s event.\n  published: %s", want, r.topicList())
		}
	}
	return r
}

// AssertNoEvents asserts the request published nothing — a read, or a mutation
// that was rejected before it committed.
func (r *Response) AssertNoEvents() *Response {
	r.t.Helper()
	if len(r.events) > 0 {
		r.fail("published %d event(s), want none.\n  published: %s", len(r.events), r.topicList())
	}
	return r
}

// Select returns the elements matching a CSS selector.
//
// The supported grammar is deliberately small (see selector.go): tag, #id,
// .class, [attr], [attr=value], compounds of those, and descendant combination.
// Anything else fails the test by name rather than silently matching nothing.
//
// A selector that matches no element is not itself a failure — Count reports
// zero, and AssertCount(0) is a real assertion — but every assertion that needs
// an element says so when there is none.
func (r *Response) Select(css string) *Node {
	r.t.Helper()

	sel, err := parseSelector(css)
	if err != nil {
		r.t.Fatalf("webtest: %v", err)
	}
	return &Node{t: r.t, resp: r, sel: css, nodes: sel.match(r.document())}
}

// document parses the body once. A fragment is parsed in body context so that
// the parser does not synthesise the html and body elements the fragment
// deliberately does not have — a `Select("html")` against a fragment must find
// nothing.
func (r *Response) document() []*html.Node {
	r.t.Helper()
	if r.parsedOK {
		return r.parsed
	}
	r.parsedOK = true

	nodes, err := parseDocument(r.body)
	if err != nil {
		r.fail("parsing the response body as HTML: %v", err)
	}
	r.parsed = nodes
	return r.parsed
}

// ── failure messages ────────────────────────────────────────────────────────

// fail reports an assertion failure with the request, the status, and the body.
//
// The body is the point. AssertStatus(200) failing with "got 422" is useless
// when the 422 body names the field that was invalid, and a developer who has
// to re-run with a print statement to find that out has been failed twice.
func (r *Response) fail(format string, args ...any) {
	r.t.Helper()
	r.t.Fatalf("%s\n%s", fmt.Sprintf(format, args...), r.describe())
}

func (r *Response) describe() string {
	var b strings.Builder

	req := r.method + " " + r.path
	if r.partial {
		req += "   (partial: HX-Request: true)"
	}
	fmt.Fprintf(&b, "  request:  %s\n", req)
	fmt.Fprintf(&b, "  status:   %d\n", r.rec.Code)

	// Only the headers that decide something. A dump of all of them buries the
	// one that matters.
	for _, name := range []string{"Location", "HX-Redirect", "HX-Retarget", "X-Allons-Echo"} {
		if v := r.rec.Header().Get(name); v != "" {
			fmt.Fprintf(&b, "  %s: %s\n", name, v)
		}
	}
	if len(r.events) > 0 {
		fmt.Fprintf(&b, "  events:   %s\n", r.topicList())
	}

	body := strings.TrimSpace(r.body)
	if body == "" {
		b.WriteString("  body:     (empty)\n")
		return b.String()
	}
	b.WriteString("  body:\n")
	b.WriteString(indent(truncate(body, maxBodyBytes), "    "))
	return b.String()
}

// maxBodyBytes is what fits on a screen. A test failure that scrolls the
// assertion off the top has hidden the thing it was trying to show.
const maxBodyBytes = 2000

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + fmt.Sprintf("\n… %d more bytes", len(s)-limit)
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n") + "\n"
}

func (r *Response) topicList() string {
	if len(r.events) == 0 {
		return "(none)"
	}
	topics := make([]string, 0, len(r.events))
	for _, ev := range r.events {
		topics = append(topics, ev.Topic)
	}
	sort.Strings(topics)
	return strings.Join(topics, " ")
}

// pageMarker reports the first whole-document marker in the body, for a message
// that names what it found rather than asserting the body "looks wrong".
func pageMarker(body string) (string, bool) {
	lower := strings.ToLower(body)
	doctype := strings.Index(lower, "<!doctype")
	htmlTag := strings.Index(lower, "<html")
	switch {
	case doctype >= 0 && (htmlTag < 0 || doctype < htmlTag):
		return "a doctype", true
	case htmlTag >= 0:
		return "an <html> element", true
	default:
		return "", false
	}
}
