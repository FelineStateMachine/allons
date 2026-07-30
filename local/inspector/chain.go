package inspector

import (
	"net/http"
	"sync"
	"time"
)

// The correlation chain (DESIGN.md §14.5).
//
// This is the panel that turns a vague report into a five-minute fix: for one
// request id, what was authorized, what was committed, what was reduced, what
// was notified, what was queued, and who acknowledged it. The value is in the
// joins — each of those facts is individually findable, and finding all six by
// hand for one request is the afternoon this panel exists to save.
//
// Two deliberate limits, both of which the panel states rather than hides:
//
// **It is in memory and bounded.** A chain is not persisted, because persisting
// it would mean the inspector writes, and the read path has no Exec on purpose
// (DESIGN.md §3.2a). A restart loses the chains and keeps the log, which is the
// right way round: the log is the truth and a chain is a lens on it.
//
// **Only mutations are recorded.** A read emits no operation, so a chain for one
// would carry a request line and nothing else — and recording them would let a
// polling fragment evict the command a developer is actually looking for from a
// bounded ring. Reads are counted instead.

// Chain is one request's path through the framework.
type Chain struct {
	// Request is the X-Allons-Request correlation id, the same value the bridge
	// matches an event's origin against (DESIGN.md §11.3).
	Request string    `json:"request"`
	Method  string    `json:"method"`
	Path    string    `json:"path"`
	Status  int       `json:"status"`
	Started time.Time `json:"started"`
	// Duration is the whole request, handler and commit included. It is not the
	// commit duration §14.5 asks for — see docs/deferred.md — and it is labelled
	// as what it is, because a number on a diagnostics panel that means
	// something other than its name is worse than an absent one.
	Duration time.Duration `json:"duration_ns"`
	// Echo is this response's verdict on its own change event: suppress means it
	// already rendered committed state, dispatch means the event should drive
	// the refresh (DESIGN.md §11.3). A missing refresh is almost always a
	// suppress that should have been a dispatch.
	Echo string `json:"echo,omitempty"`

	// Workspace is the workspace that was active when the request ran.
	Workspace string `json:"workspace,omitempty"`
	// SeqFrom and SeqTo bracket the sequence numbers our replica allocated
	// while the request ran, which is how operations are attributed to it: seq
	// is gapless and monotonic per (workspace, replica), so the range is exact
	// unless two mutations were genuinely in flight at once.
	SeqFrom uint64 `json:"seq_from,omitempty"`
	SeqTo   uint64 `json:"seq_to,omitempty"`

	// Ops, Notices, and Effects are joined in at collection time from the log,
	// the recorded change events, and the outbox.
	Ops     []Op        `json:"ops,omitempty"`
	Notices []Notice    `json:"notices,omitempty"`
	Effects []OutboxRow `json:"effects,omitempty"`
	// Notes are what the chain cannot claim: an unresolved attribution, a
	// workspace that has since closed, an authorization step that does not
	// exist in this build.
	Notes []string `json:"notes,omitempty"`
}

// Notice is one delivered change event.
type Notice struct {
	Topic     string    `json:"topic"`
	Workspace string    `json:"workspace,omitempty"`
	Request   string    `json:"request,omitempty"`
	Replica   string    `json:"replica,omitempty"`
	Entities  []string  `json:"entities,omitempty"`
	Fields    []string  `json:"fields,omitempty"`
	At        time.Time `json:"at"`
	// NoOrigin means the delivery carried no single origin: either it came from
	// a remote apply, or two requests' publishes merged in one coalescing window
	// and the bus dropped the origin rather than risk suppressing an echo for a
	// change the response never rendered (DESIGN.md §11.3).
	NoOrigin bool `json:"no_origin,omitempty"`
}

// Recorder holds the bounded ring of chains and change events.
//
// It is safe for concurrent use: the middleware runs on request goroutines and
// the change-event feed runs on the bus's dispatch goroutine.
type Recorder struct {
	max  int
	now  func() time.Time
	head func() (workspace string, nextSeq uint64, ok bool)

	mu      sync.Mutex
	chains  []Chain
	notices []Notice
	reads   uint64
}

// RecorderOptions configures a Recorder.
type RecorderOptions struct {
	// Max is how many chains and how many change events to retain. Non-positive
	// means DefaultRing.
	Max int
	// Now is the clock.
	Now func() time.Time
	// Head reports the active workspace and the sequence number our next
	// operation there will take. It is a hook rather than a query so that this
	// package needs no knowledge of which workspace a request will reach; the
	// mount supplies it. A false ok leaves the chain's operations unattributed
	// and says so.
	Head func() (workspace string, nextSeq uint64, ok bool)
}

// DefaultRing is how many chains and change events a Recorder retains. Small
// enough to stay cheap on every request in a dev build, large enough that the
// command you are debugging is still there after a few refreshes.
const DefaultRing = 50

// NewRecorder returns a Recorder. A nil Recorder is usable and records nothing,
// so a mount that has no use for one does not need a branch.
func NewRecorder(opts RecorderOptions) *Recorder {
	r := &Recorder{max: opts.Max, now: opts.Now, head: opts.Head}
	if r.max <= 0 {
		r.max = DefaultRing
	}
	if r.now == nil {
		r.now = time.Now
	}
	return r
}

// Middleware records every mutating request. It belongs immediately inside the
// framework's request-id middleware, because it reads the correlation id that
// one sets on the response.
//
// It never alters the response: a diagnostic that changes behaviour is a
// diagnostic that gets blamed for bugs it only observed.
func (r *Recorder) Middleware(next http.Handler) http.Handler {
	if r == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The inspector's own requests are not commands and would evict real
		// ones from the ring.
		if isRead(req.Method) || isInspectorPath(req.URL.Path) {
			if isRead(req.Method) {
				r.mu.Lock()
				r.reads++
				r.mu.Unlock()
			}
			next.ServeHTTP(w, req)
			return
		}

		start := r.now()
		c := Chain{
			Request: w.Header().Get(requestHeader),
			Method:  req.Method,
			Path:    req.URL.Path,
			Started: start,
		}
		ws, from, ok := r.readHead()
		if ok {
			c.Workspace, c.SeqFrom = ws, from
		} else {
			c.Notes = append(c.Notes,
				"no workspace was active, so nothing here authored an operation")
		}

		rec := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(rec, req)

		c.Status = rec.code()
		c.Duration = r.now().Sub(start)
		c.Echo = w.Header().Get(echoHeader)
		if ws2, to, ok2 := r.readHead(); ok && ok2 {
			if ws2 != ws {
				// The workspace was switched under the request. Attributing
				// operations across that boundary would put another workspace's
				// work on this chain.
				c.Notes = append(c.Notes,
					"the active workspace changed while this request ran, so its "+
						"operations are not attributed")
			} else {
				c.SeqTo = to
			}
		}
		if c.SeqTo == c.SeqFrom && c.Status < 400 {
			c.Notes = append(c.Notes,
				"this request emitted no operation — if it was supposed to write, "+
					"the commit either rolled back or never ran")
		}

		r.mu.Lock()
		r.chains = appendRing(r.chains, c, r.max)
		r.mu.Unlock()
	})
}

// Notice records one delivered change event. The mount calls it from a
// subscription to the change bus, which is the only place a *delivered* event
// can be observed — and delivery, not publication, is what the UI reacts to.
func (r *Recorder) Notice(n Notice) {
	if r == nil {
		return
	}
	if n.At.IsZero() {
		n.At = r.now()
	}
	n.NoOrigin = n.Request == "" && n.Replica == ""
	r.mu.Lock()
	r.notices = appendRing(r.notices, n, r.max)
	r.mu.Unlock()
}

// Chains returns the recorded chains, newest first.
func (r *Recorder) Chains() []Chain {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return reversed(r.chains)
}

// Notices returns the recorded change events, newest first.
func (r *Recorder) Notices() []Notice {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return reversed(r.notices)
}

// Reads counts requests that were not recorded because they emit nothing. It is
// here so the queues and last-command panels can say what they are not showing
// rather than appearing to show everything.
func (r *Recorder) Reads() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

func (r *Recorder) readHead() (string, uint64, bool) {
	if r.head == nil {
		return "", 0, false
	}
	return r.head()
}

// ── joining a chain to the log ──────────────────────────────────────────────

// enrich fills in the operations, change events, and outbox rows for each chain.
//
// It runs at collection time rather than at record time on purpose: the log is
// the truth, and a chain that had cached what it believed it emitted would
// disagree with the log exactly when the disagreement is the bug.
func enrich(chains []Chain, notices []Notice, byWorkspace map[string]*WorkspacePanels) []Chain {
	out := make([]Chain, 0, len(chains))
	for _, c := range chains {
		w := byWorkspace[c.Workspace]
		if w == nil {
			c.Notes = append(c.Notes,
				"the workspace this ran against is no longer open, so its "+
					"operations cannot be listed")
			out = append(out, c)
			continue
		}
		for _, op := range w.LastCommand.Ops {
			if op.Ours && op.Seq >= c.SeqFrom && c.SeqTo > c.SeqFrom && op.Seq < c.SeqTo {
				c.Ops = append(c.Ops, op)
			}
		}
		if c.SeqTo > c.SeqFrom && len(c.Ops) == 0 {
			c.Notes = append(c.Notes,
				"its operations are no longer in the log's recent window — "+
					"raise Options.Recent or use allons explain")
		}
		for _, n := range notices {
			if n.Request != "" && n.Request == c.Request {
				c.Notices = append(c.Notices, n)
			}
		}
		if len(c.Ops) > 0 && len(c.Notices) == 0 {
			c.Notes = append(c.Notes,
				"it committed but no change event carrying its request id was "+
					"delivered: either the reducer notified nothing, or two requests "+
					"merged in one coalescing window and the bus dropped the origin")
		}
		for _, row := range w.Queues.Outbox.Rows {
			for _, op := range c.Ops {
				if row.Op != "" && row.Op == op.OpID {
					c.Effects = append(c.Effects, row)
				}
			}
		}
		out = append(out, c)
	}
	return out
}

// ── plumbing ────────────────────────────────────────────────────────────────

// requestHeader and echoHeader are the framework's correlation and echo headers
// (DESIGN.md §11.3). They are string constants rather than an import because
// this package cannot import local or local/web (see the package comment); they
// are read, never written, so a drift would show up as an empty field on a panel
// rather than as a behaviour change — and TestChainReadsTheFrameworkHeaders
// keeps them honest against a real response.
const (
	requestHeader = "X-Allons-Request"
	echoHeader    = "X-Allons-Echo"
)

// inspectorPrefix is where the panels are mounted (DESIGN.md §14.5).
const inspectorPrefix = "/_allons/dev"

func isInspectorPath(p string) bool {
	return p == inspectorPrefix || len(p) > len(inspectorPrefix) && p[:len(inspectorPrefix)+1] == inspectorPrefix+"/"
}

func isRead(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// statusWriter captures the status code without touching the response.
//
// It forwards Unwrap so http.ResponseController still reaches the real writer:
// a flush or a deadline that stopped working because a diagnostic wrapped the
// response would be a bug the inspector caused, which is the one thing it must
// never do.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusWriter) code() int {
	if s.status == 0 {
		// A handler that wrote nothing at all still produced a 200.
		return http.StatusOK
	}
	return s.status
}

func appendRing[T any](ring []T, v T, max int) []T {
	ring = append(ring, v)
	if len(ring) > max {
		// Copy down rather than reslice, so the backing array does not grow
		// without bound in a long-running dev session.
		n := copy(ring, ring[len(ring)-max:])
		ring = ring[:n]
	}
	return ring
}

func reversed[T any](in []T) []T {
	out := make([]T, len(in))
	for i, v := range in {
		out[len(in)-1-i] = v
	}
	return out
}
