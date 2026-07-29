// Package webtest tests an application's HTTP edge the way the application
// actually runs it.
//
// localtest covers replication. Most application bugs are not replication bugs,
// and handlers, fragments, and events deserve testing that is as ordinary as
// the convergence story (DESIGN.md §13.5). So a Client is a real local.App with
// the application's real routes: the workspace middleware, the first-launch
// bootstrap, Commit, the reducers, the projections, and the change bus all run.
// Nothing here is a double. The pieces that specifically need this coverage —
// full page versus fragment, validation fragments, the RequireWorkspace
// redirect, multipart handlers, and which events a mutation emits — are exactly
// the ones that break silently otherwise.
//
// A failed assertion prints the request, the status, and the body. That is
// deliberate: "got 422" is useless when the 422 body says which field was
// invalid, and chasing it costs a re-run with a print statement.
//
// # No AsRole
//
// DESIGN.md §13.5 lists AsRole(auth.Role). There is no auth package and no role
// vocabulary yet — v0.1.0 ships a single implicit editor role and roles arrive
// at v0.2.0 (ROADMAP) — so the method is absent rather than stubbed against an
// invented type. A test helper's signature is a promise, and one made up here
// would have to break when the real one lands.
package webtest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/events"
)

// WorkspaceName is the workspace New creates and activates, per DESIGN.md
// §13.5. It is exported so a test asserting on a workspace switcher can name
// what it expects to see.
const WorkspaceName = "test"

// testingT is the slice of *testing.T this package uses.
//
// It is an interface so that webtest can test its own failure messages: an
// assertion whose whole job is to explain a failure needs a test that reads
// what it wrote, and that is impossible through a *testing.T that would fail
// the test doing the reading.
type testingT interface {
	Helper()
	Cleanup(func())
	TempDir() string
	Logf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// Client issues requests against one replica.
//
// The request-shaping methods — Partial, Header, Upload — return a derived
// client rather than mutating the receiver, so one test can issue both a full
// navigation and an htmx swap against the same replica and the same data.
// NoWorkspace is the exception: it configures the replica itself and must be
// called before the first request.
type Client struct {
	rep     *replica
	partial bool
	header  http.Header
	uploads []upload
}

type upload struct {
	field    string
	filename string
	content  []byte
}

// replica is the App shared by a client and everything derived from it.
//
// It opens lazily. NoWorkspace has to take effect before the first-launch
// bootstrap runs, and DESIGN.md §13.5 spells the call as a chain off New, so
// there is no other moment at which to apply it.
type replica struct {
	t   testingT
	cfg local.Config

	noWorkspace bool

	once sync.Once
	app  *local.App
	err  error
}

// New builds a real replica with the application's real routes, then creates
// and activates a workspace named "test" — the state a running app is in
// (DESIGN.md §13.5).
//
// Config.DataDir is overridden with the test's temporary directory and the App
// is closed on cleanup, so nothing leaks between tests. A nil Config.Logger is
// filled with one that writes to t.Log, where it stays invisible until the test
// fails.
func New(t *testing.T, cfg local.Config) *Client {
	t.Helper()
	return newClient(t, cfg)
}

func newClient(t testingT, cfg local.Config) *Client {
	return &Client{rep: &replica{t: t, cfg: cfg}, header: http.Header{}}
}

// NoWorkspace opens the replica with no active workspace, which is first launch
// — the state that makes RequireWorkspace redirect to the welcome path
// (DESIGN.md §11.1).
//
// The application's configured Bootstrap is left in place, because it owns
// where that redirect goes. Whatever it creates is then left, so the welcome
// path is reached the same way a genuinely new install reaches it.
func (c *Client) NoWorkspace() *Client {
	c.rep.t.Helper()
	if c.rep.app != nil {
		c.rep.t.Fatalf("webtest: NoWorkspace was called after the replica opened.\n" +
			"  Call it on the client New returned, before the first request.")
	}
	c.rep.noWorkspace = true
	return c
}

// Partial makes every request from the returned client an htmx partial, which
// is what selects the fragment branch of web.Render (DESIGN.md §11.2).
//
// It sets HX-Request: true and nothing else, because that is what a real htmx
// request carries. DESIGN.md §13.5 says HX-Request-Type: partial, but no
// released htmx sends that header — see the note above headerRequestType in
// local/web/web.go. Setting the header nothing sends would prove the framework
// honours a header no browser will ever present.
func (c *Client) Partial() *Client {
	d := c.clone()
	d.partial = true
	return d
}

// Header sets a request header on the returned client — HX-Boosted, a
// Content-Type an application parses itself, an X-Allons-Request the events
// this test asserts on will carry.
func (c *Client) Header(name, value string) *Client {
	d := c.clone()
	d.header.Set(name, value)
	return d
}

// Upload attaches a file part to the returned client's next request, which
// makes that request multipart. Form values passed to Post travel in the same
// body, exactly as a browser posts an <input type=file> alongside its text
// inputs (DESIGN.md §3.4).
//
// The reader is drained now rather than at request time, so a failure to read
// it is reported at the line that supplied it. The file belongs to the client
// returned here and to nothing else: the client Upload was called on keeps
// posting without it.
func (c *Client) Upload(field, filename string, r io.Reader) *Client {
	c.rep.t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		c.rep.t.Fatalf("webtest: reading the %q upload: %v", field, err)
	}
	d := c.clone()
	d.uploads = append(d.uploads, upload{field: field, filename: filename, content: b})
	return d
}

// App returns the replica, opening it if this is the first use. Tests reach
// through it for CreateWorkspace, SetActive, Status, and the event bus.
func (c *Client) App() *local.App { c.rep.t.Helper(); return c.rep.open() }

// Workspace returns the active workspace, which is where the repository API
// lives: notes.Of(c.Workspace()).Query() and friends.
//
// It fails the test when nothing is active, because every caller is about to
// dereference it. Use App().Active() on a NoWorkspace client.
func (c *Client) Workspace() *local.Workspace {
	c.rep.t.Helper()
	ws, ok := c.rep.open().Active()
	if !ok {
		c.rep.t.Fatalf("webtest: no active workspace.\n" +
			"  This client was built with NoWorkspace; use App().Active() instead.")
	}
	return ws
}

// Get issues a GET.
func (c *Client) Get(path string) *Response { c.rep.t.Helper(); return c.Do(http.MethodGet, path, nil) }

// Post issues a POST with a form-encoded body, or multipart when Upload
// attached a file.
func (c *Client) Post(path string, form url.Values) *Response {
	c.rep.t.Helper()
	return c.Do(http.MethodPost, path, form)
}

// Put issues a PUT with a form-encoded body.
func (c *Client) Put(path string, form url.Values) *Response {
	c.rep.t.Helper()
	return c.Do(http.MethodPut, path, form)
}

// Delete issues a DELETE. It takes no form: the framework's own delete route
// carries everything it needs in the path.
func (c *Client) Delete(path string) *Response {
	c.rep.t.Helper()
	return c.Do(http.MethodDelete, path, nil)
}

// Do issues any method, for the verbs the named helpers do not cover.
func (c *Client) Do(method, path string, form url.Values) *Response {
	t := c.rep.t
	t.Helper()
	app := c.rep.open()

	req := c.request(method, path, form)
	rec := httptest.NewRecorder()

	// Subscribing before the request is what makes the assertion reliable
	// rather than timing-dependent: the bus coalesces on a trailing debounce
	// (DESIGN.md §11.3), so an event published by the handler is delivered on
	// the dispatch goroutine at some later instant, and a subscription opened
	// afterwards would race it.
	//
	// The flush first expels anything a previous request left pending, so a
	// stale window cannot be attributed to this request.
	bus := app.Events()
	bus.Flush()
	ch, unsubscribe := bus.Subscribe("")
	defer unsubscribe()

	app.Handler().ServeHTTP(rec, req)

	// Flush round-trips through the dispatch goroutine and returns once
	// delivery has happened, so everything published before this line is in the
	// channel by the time it returns. No sleeping, and nothing to be flaky
	// about.
	bus.Flush()

	return &Response{
		t:       t,
		method:  method,
		path:    path,
		partial: c.partial,
		rec:     rec,
		body:    rec.Body.String(),
		events:  drain(ch),
	}
}

func (c *Client) clone() *Client {
	d := *c
	d.header = c.header.Clone()
	if d.header == nil {
		d.header = http.Header{}
	}
	d.uploads = append([]upload(nil), c.uploads...)
	return &d
}

func (c *Client) request(method, path string, form url.Values) *http.Request {
	c.rep.t.Helper()

	var body io.Reader
	contentType := ""
	switch {
	case len(c.uploads) > 0:
		body, contentType = c.multipart(form)
	case form != nil:
		body = strings.NewReader(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	}

	req := httptest.NewRequest(method, path, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.partial {
		req.Header.Set("HX-Request", "true")
	}
	for name, values := range c.header {
		req.Header[name] = append([]string(nil), values...)
	}
	return req
}

func (c *Client) multipart(form url.Values) (io.Reader, string) {
	c.rep.t.Helper()

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for field, values := range form {
		for _, v := range values {
			if err := w.WriteField(field, v); err != nil {
				c.rep.t.Fatalf("webtest: encoding multipart field %q: %v", field, err)
			}
		}
	}
	for _, u := range c.uploads {
		part, err := w.CreateFormFile(u.field, u.filename)
		if err != nil {
			c.rep.t.Fatalf("webtest: encoding multipart file %q: %v", u.field, err)
		}
		if _, err := part.Write(u.content); err != nil {
			c.rep.t.Fatalf("webtest: writing multipart file %q: %v", u.field, err)
		}
	}
	if err := w.Close(); err != nil {
		c.rep.t.Fatalf("webtest: closing the multipart body: %v", err)
	}
	return &buf, w.FormDataContentType()
}

// drain takes what is already in the channel. Everything published before the
// Flush that precedes it has been delivered, so an empty channel here means the
// request published nothing — not that the bus has not caught up yet.
func drain(ch <-chan events.Event) []events.Event {
	var out []events.Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

// ── the replica ─────────────────────────────────────────────────────────────

func (r *replica) open() *local.App {
	r.t.Helper()
	r.once.Do(func() { r.err = r.start() })
	if r.err != nil {
		r.t.Fatalf("webtest: %v", r.err)
	}
	return r.app
}

func (r *replica) start() error {
	ctx := context.Background()

	cfg := r.cfg
	cfg.DataDir = r.t.TempDir()
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(newTestWriter(r.t), &slog.HandlerOptions{
			// Warn and above only. The framework logs a line per request at
			// debug, and a test that fails wants the one line that explains the
			// failure, not a transcript.
			Level: slog.LevelWarn,
		}))
	}
	if !r.noWorkspace {
		// DESIGN.md §13.5 promises a workspace named "test", and routing that
		// through the configured Bootstrap rather than creating one afterwards
		// means first launch is exercised too — and leaves exactly one
		// workspace, so a switcher test counts what it expects.
		cfg.Bootstrap = local.AutoWorkspace(WorkspaceName)
	}

	app, err := local.Open(ctx, cfg)
	if err != nil {
		return fmt.Errorf("opening the replica: %w", err)
	}
	r.app = app
	r.t.Cleanup(func() {
		if err := app.Close(context.Background()); err != nil {
			r.t.Logf("webtest: closing the replica: %v", err)
		}
	})

	// Start is what a running application does next, and the effect dispatchers
	// live behind it (DESIGN.md §3.1). Skipping it would make every effect test
	// pass for the wrong reason.
	if err := app.Start(ctx); err != nil {
		return fmt.Errorf("starting the replica: %w", err)
	}

	if r.noWorkspace {
		// The Bootstrap stays the application's own so RequireWorkspace
		// redirects where the application says; what it created is discarded
		// here, which is the only way to reach first launch without owning the
		// unexported Bootstrap interface.
		for _, ref := range app.Workspaces() {
			if err := app.LeaveWorkspace(ctx, ref.ID); err != nil {
				return fmt.Errorf("discarding workspace %s for NoWorkspace: %w", ref.Name, err)
			}
		}
		if _, ok := app.Active(); ok {
			return fmt.Errorf("NoWorkspace left a workspace active")
		}
	} else if _, ok := app.Active(); !ok {
		return fmt.Errorf("no workspace is active after bootstrap")
	}

	// Bootstrap publishes local:workspace-changed. Draining it here keeps it
	// out of the first request's event assertions, where it would be a change
	// that request did not cause.
	app.Events().Flush()
	return nil
}

// ── logging ─────────────────────────────────────────────────────────────────

// testWriter routes framework logs to t.Log, which prints them only when the
// test fails or runs under -v. Writing to stderr instead would interleave every
// replica's output with every other's under -race and t.Parallel.
type testWriter struct {
	mu   sync.Mutex
	t    testingT
	done bool
}

func newTestWriter(t testingT) *testWriter {
	w := &testWriter{t: t}
	// Registered before the App's own cleanup, so it runs after it (cleanups
	// are LIFO): a shutdown log line still lands, and a stray goroutine logging
	// after the test finishes cannot panic the run.
	t.Cleanup(func() {
		w.mu.Lock()
		w.done = true
		w.mu.Unlock()
	})
	return w
}

func (w *testWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return len(p), nil
	}
	w.t.Logf("%s", bytes.TrimRight(p, "\n"))
	return len(p), nil
}
