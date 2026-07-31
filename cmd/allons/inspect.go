package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local/devserve"
	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/inspector"
)

// `allons inspect` and `allons explain` are the terminal half of the developer
// inspector (DESIGN.md §14.5). Both are *clients*: every number they print comes
// from a panel route that local/inspector already serves, fetched with
// `?format=json`. Nothing here re-derives a count, a head, or a chain — the
// panels do that against a real workspace and are tested against one, and a
// second implementation in the CLI would be the one that quietly disagrees.
//
// They decode into local/inspector's own types for the same reason. A field
// renamed on a panel then breaks this build instead of silently rendering an
// empty column, which is the failure a diagnostics client can least afford.
//
// # They address a running replica, and usually there is not one
//
// The inspector is mounted on the application's own HTTP handler, and only in a
// dev build (local/inspector_dev.go). That is not an accident of the mount: a
// correlation chain lives in the running process's memory and is deliberately
// not persisted, because persisting it would make the inspector write (§3.2a).
// So these verbs cannot read a stopped replica out of SQLite, and **"there is no
// running replica" is the common case rather than an edge case.** It must read
// as a sentence naming what to start:
//
//	error: replica alice is not running — nothing under .allons/dev/alice records an inspector address
//	  Start it with `allons dev` and run this again, or name a running replica's
//	  address with `--url`. The inspector is served by the application itself at
//	  /_allons/dev, so nothing answers while the process is stopped.
//
// A dial error with a port number in it would be the wrong answer to the same
// question: it describes what this command tried instead of what the developer
// should do (§14.6).
//
// A **release build** is the second case that must not read as a crash. It
// answers /_allons/dev with 404 and one sentence naming the fix
// (local/inspector_release.go). So anything that is not the JSON we asked for is
// relayed as cause and action rather than parsed — which covers the release
// build, and also covers the third case of an address that belongs to something
// else entirely.

// inspectorRoute is where package local mounts the panels (DESIGN.md §14.5).
// The framework owns /_allons/ (§11.1), so this is a constant rather than
// something to discover.
const inspectorRoute = "/_allons/dev"

// endpointFile is where a running replica records the base address its inspector
// answers on, inside that replica's own data directory. One line, e.g.
// `http://127.0.0.1:34117`.
//
// The data directory rather than `.allons/dev.json`: one writer per replica
// instead of one file several replicas would race on, and it is the only
// rendezvous that exists for `--app <AppID>`, which resolves an installed
// application's real data directory and has no project manifest at all
// (DESIGN.md §17.1). It also means the four targeting flags select the address,
// so they are load-bearing here rather than decorative.
//
// **A dev build writes it and removes it.** local/devserve binds the port
// `allons dev` reserved — 127.0.0.1 only — records the address here at
// App.Start, and unlinks it at App.Close. So the two failures below say different
// things and both are true: a *missing* file means no dev replica is running
// here, and a file whose address nothing answers means the process that wrote it
// died. The name is the writing side's constant rather than a second spelling of
// the same string, because a reader and a writer that agree about nothing is
// precisely the bug this file's earlier revision documented.
const endpointFile = devserve.EndpointFile

// inspectTimeout bounds one panel fetch. The inspector reads a local SQLite file
// over loopback, so a request that has not answered by now is a hung process, and
// a diagnostic that can hang is one nobody runs twice (the same reason `doctor`
// has a deadline).
const inspectTimeout = 15 * time.Second

// maxBody caps what is read from a reply. It bounds a relayed refusal — an
// address that turns out to be something else entirely could otherwise stream a
// megabyte of HTML into a terminal — and the panels' own JSON is orders of
// magnitude smaller than this.
const maxBody = 8 << 20

func cmdInspect(e *env, args []string) int {
	c := newFlags(e, "inspect")
	c.targeting()
	var (
		open bool
		url  string
		from uint64
	)
	c.BoolVar(&open, "open", false, "open a running dev replica's inspector in a browser")
	c.StringVar(&url, "url", "", "address of a running replica's inspector, instead of the one it recorded")
	// No backquotes in this usage string: the flag package reads a backquoted
	// word as the value's type name, so "(`allons inspect ops`)" would render as
	// `-from allons inspect ops`.
	c.Uint64Var(&from, "from", 0, "list operations from this sequence number, for the ops subcommand")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	sub := c.Arg(0)
	if open {
		// §14.5 spells the verb `allons inspect --open [replica]`, so with --open
		// the positional argument is a replica name and not a subcommand.
		if sub != "" {
			if c.target.replica != "" && c.target.replica != sub {
				return u.failWith(&usageError{
					Cause: fmt.Sprintf("--open names replica %q and --replica names %q", sub, c.target.replica),
					Action: "Name it once: `allons inspect --open " + sub +
						"` or `allons inspect --open --replica " + c.target.replica + "`.",
				}, exitUsage)
			}
			c.target.replica = sub
		}
		sub = ""
	}

	switch sub {
	case "", "ops", "quarantine", "invites":
	case "bundle":
		// §14.4's zip is a different surface from the panels: it needs the
		// integrity check, the conflict records, and log rotation, which land
		// together (ROADMAP 0.6.0).
		return notImplemented(u, "inspect bundle", "the diagnostics bundle at v0.6.0")
	default:
		return u.failWith(&usageError{
			Cause: fmt.Sprintf("unknown inspect subcommand %q", sub),
			Action: "Known subcommands: ops, quarantine, invites, bundle.\n" +
				"`allons inspect` with none of them prints the summary.",
		}, exitUsage)
	}
	if from > 0 && sub != "ops" {
		// Accepting and ignoring it would be the worst outcome available: the
		// command would print something plausible that answers a different
		// question than the one typed.
		return u.failWith(&usageError{
			Cause:  "--from selects a starting sequence number, which only `allons inspect ops` lists",
			Action: "Run `allons inspect ops --from " + strconv.FormatUint(from, 10) + "`.",
		}, exitUsage)
	}

	rep, err := resolveReplica(c, e, url)
	if err != nil {
		return failReplica(u, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
	defer cancel()

	if open {
		return openInspector(ctx, u, rep)
	}

	var snap inspector.Snapshot
	if err := rep.get(ctx, inspectorRoute, &snap); err != nil {
		return failReplica(u, err)
	}
	switch sub {
	case "ops":
		return reportOps(u, rep, snap, c.target.workspace, from)
	case "quarantine":
		return reportQuarantine(u, rep, snap, c.target.workspace)
	case "invites":
		return reportInvites(u, rep, snap, c.target.workspace)
	default:
		return reportSnapshot(u, rep, snap)
	}
}

// ── reaching a replica ──────────────────────────────────────────────────────

// replica is one running replica's inspector, and how this command found it. The
// "how" is kept because it decides what an unreachable address means: an address
// that was recorded by a process implies that process has since stopped, and an
// address that was typed implies a typo or a tunnel that is not up.
type replica struct {
	// base is the scheme, host, and port, with no trailing slash.
	base string
	// name is the dev replica this address belongs to, empty when --url named it.
	name string
	// explicit records that --url named the address.
	explicit bool
	// stopped is the action clause for "this replica is not answering", worded
	// for how the replica would be started — which is not the same sentence for a
	// dev session and for an installed application.
	stopped string

	client *http.Client
}

// resolveReplica answers "which replica, at which address" — the §17.1 question,
// plus the one thing §17.1 does not cover: an address. §17.1's four answers
// resolve a data directory, and the address comes from the file the running
// replica recorded inside it, so `--replica bob` is enough.
//
// `--url` short-circuits the whole of §17.1 deliberately: a replica reached over
// an SSH tunnel or from a CI job has no project, no manifest, and no data
// directory on this machine, and requiring one would make the flag useless
// exactly where §14.5 says the terminal form earns its keep.
func resolveReplica(c *cmdFlags, e *env, url string) (*replica, error) {
	client := &http.Client{
		// The inspector is a plain handler on loopback; a redirect would mean the
		// address belongs to something else, and following it would report on
		// whatever that is.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if url != "" {
		return &replica{base: normalizeBase(url), explicit: true, client: client}, nil
	}

	tgt, err := resolveTarget(c, e)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(tgt.DataDir, endpointFile)
	shown := path
	if tgt.Project != nil {
		shown = tgt.Project.rel(path)
	}

	start := startClause(tgt)
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil, &replicaError{
			Cause:  notRunningCause(tgt) + " — no inspector address is recorded at " + shown,
			Action: start + servedByTheApp,
		}
	default:
		return nil, &replicaError{
			Cause:  fmt.Sprintf("cannot read %s: %s", shown, firstLine(err.Error())),
			Action: "Check the directory's permissions, or name the address directly with `--url`.",
		}
	}
	base := normalizeBase(string(b))
	if base == "" {
		return nil, &replicaError{
			Cause:  shown + " is empty, so " + notRunningCause(tgt) + " at a known address",
			Action: start + servedByTheApp,
		}
	}
	return &replica{base: base, name: tgt.Replica, stopped: start, client: client}, nil
}

// startClause names what to start. An installed application gets a different
// sentence from a dev session: `allons dev` cannot start one — it refuses to be
// pointed at an installed application — and the likelier reason nothing answers
// there is that it is a release build with the inspector compiled out.
func startClause(tgt *target) string {
	if tgt.Project == nil {
		return "Launch the application and run this again, or name its address with `--url`. " +
			"Only a dev build mounts the inspector; a release binary compiles it out entirely."
	}
	return "Start it with `allons dev` and run this again, or name a running replica's " +
		"address with `--url`."
}

// servedByTheApp is the second half of a "not answering" action: why nothing
// answers, because the reader's next guess is otherwise that the inspector itself
// is broken (DESIGN.md §14.6).
const servedByTheApp = " The inspector is served by the application itself at " +
	inspectorRoute + ", so nothing answers while the process is stopped."

// notRunningCause names the replica in the words §17.1's targeting resolved it
// with, so the sentence describes the thing the developer asked about.
func notRunningCause(tgt *target) string {
	switch {
	case tgt.Replica != "":
		return "replica " + tgt.Replica + " is not running"
	case tgt.AppID != "":
		return tgt.AppID + " is not running"
	default:
		return "no replica is running here"
	}
}

// normalizeBase makes a recorded or typed address usable, and is forgiving on
// purpose: a bare `localhost:34117` from a `--url` typed under pressure, and a
// full panel URL pasted out of a browser, both name the same replica.
func normalizeBase(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, inspectorRoute)
	return strings.TrimRight(s, "/")
}

// url renders the address of one panel, as a browser would be pointed at it.
func (r *replica) url(path string) string { return r.base + path }

// get fetches one panel as JSON.
//
// Everything that is not the JSON asked for becomes a replicaError carrying a
// cause and an action, because all three failures a developer actually meets
// here are answers rather than crashes: the process is gone, the inspector was
// compiled out of the build, or the address belongs to something else.
func (r *replica) get(ctx context.Context, path string, into any) error {
	target := r.url(path) + "?format=json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return &replicaError{
			Cause:  fmt.Sprintf("%s is not a usable address: %s", r.base, firstLine(err.Error())),
			Action: "Pass `--url http://host:port` — scheme, host, and port, without a path.",
		}
	}
	req.Header.Set("Accept", "application/json")

	resp, err := r.client.Do(req)
	if err != nil {
		return r.unreachable(err)
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode != http.StatusOK {
		return r.refusal(resp, body)
	}
	if readErr != nil {
		return &replicaError{
			Cause:  fmt.Sprintf("the reply from %s was cut short: %s", r.base, firstLine(readErr.Error())),
			Action: "Run it again; if it repeats, the replica died mid-request and its log will say why.",
		}
	}
	if err := json.Unmarshal(body, into); err != nil {
		return &replicaError{
			Cause: fmt.Sprintf("%s answered with something other than an inspector panel: %s",
				target, firstLine(err.Error())),
			Action: "Check that `--url` names an allons dev replica — the panels are served at " +
				inspectorRoute + ".",
		}
	}
	return nil
}

// unreachable turns a dial failure into the sentence §14.6 asks for. The two
// cases read differently because the fix differs: an address a process recorded
// means that process has stopped, and an address that was typed means it was
// typed wrong or the tunnel is down.
func (r *replica) unreachable(err error) error {
	if r.explicit {
		return &replicaError{
			Cause: fmt.Sprintf("nothing is listening at %s: %s", r.base, firstLine(err.Error())),
			Action: "Check the address and that the replica is running. `allons dev` starts one in " +
				"this project.",
		}
	}
	who := "the replica"
	if r.name != "" {
		who = "replica " + r.name
	}
	return &replicaError{
		Cause: fmt.Sprintf("%s recorded its inspector at %s, but nothing is listening there",
			who, r.base),
		Action: "The process it belonged to has stopped. " + r.stopped,
	}
}

// refusal relays a non-200 rather than interpreting it.
//
// A release build answers this route with 404 and one sentence naming the fix
// (local/inspector_release.go), and the correlation route answers 404 for an
// identifier it has no chain for. Both are already written as cause and action,
// so relaying beats re-describing: this command cannot know what the next build
// of the framework will refuse with, and inventing a sentence for it would drop
// the one that was accurate.
func (r *replica) refusal(resp *http.Response, body []byte) error {
	ct := resp.Header.Get("Content-Type")

	if strings.Contains(ct, "application/json") {
		var payload struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &payload); err == nil && payload.Error != "" {
			return relayed(payload.Error)
		}
	}
	if strings.HasPrefix(ct, "text/plain") {
		if text := strings.TrimSpace(string(body)); text != "" {
			return relayed(text)
		}
	}
	// Not an inspector at all: some other server holds the port. Its body is
	// arbitrary — possibly a page of HTML — so it is described rather than
	// reprinted.
	return &replicaError{
		Cause: fmt.Sprintf("%s answered %s and is not an allons inspector", r.url(inspectorRoute), resp.Status),
		Action: "Another process is on that port, or the address is wrong. `allons dev` prints the " +
			"one it started.",
	}
}

// relayed splits a framework refusal into its two sentences. The framework's own
// style is one line of cause and an indented action (§14.6), which is the same
// shape this CLI prints, so the split is a re-indent rather than a rewrite.
func relayed(text string) error {
	cause, action, found := strings.Cut(strings.TrimSpace(text), "\n")
	e := &replicaError{Cause: strings.TrimSpace(cause)}
	if found {
		lines := strings.Split(action, "\n")
		for i, l := range lines {
			lines[i] = strings.TrimSpace(l)
		}
		e.Action = strings.TrimSpace(strings.Join(lines, " "))
	}
	return e
}

// replicaError is a replica that could not answer: the process is stopped, the
// inspector is not in the build, or the identifier is not recorded. It is exit 1
// — the command ran and the answer is no — rather than exit 2, so that a script
// can tell it from a malformed invocation (exit.go).
type replicaError struct {
	Cause  string
	Action string
}

func (e *replicaError) Error() string {
	if e.Action == "" {
		return e.Cause
	}
	return e.Cause + "\n  " + e.Action
}

// failReplica renders a failure from either half of this file's work: §17.1
// targeting, which is a usage error, or an unreachable replica, which is not.
//
// The JSON form keeps cause and action as separate fields. An editor showing a
// diagnostic wants to render the action as the fix, and it cannot do that with
// the two glued into one message.
func failReplica(u *ui, err error) int {
	var re *replicaError
	if !errors.As(err, &re) {
		return u.failWith(err, exitCodeFor(err))
	}
	if u.asJSON {
		u.emit("unreachable", map[string]any{
			"cause": re.Cause, "action": re.Action, "exit": exitFailed,
		})
		return exitFailed
	}
	fmt.Fprintf(u.err, "error: %s\n", re.Cause)
	if re.Action != "" {
		for _, line := range wrap(re.Action, reasonWrap-2) {
			fmt.Fprintln(u.err, "  "+line)
		}
	}
	return exitFailed
}

// ── allons inspect --open ───────────────────────────────────────────────────

// openInspector opens the panels in a browser (DESIGN.md §14.5; the in-app
// shortcut is Cmd-Shift-I).
//
// It fetches one panel first. Opening a browser tab at a dead address turns "the
// replica is not running" into a connection error rendered by the browser, which
// is the one outcome this file exists to avoid — and the probe costs one loopback
// request.
func openInspector(ctx context.Context, u *ui, rep *replica) int {
	var snap inspector.Snapshot
	if err := rep.get(ctx, inspectorRoute, &snap); err != nil {
		return failReplica(u, err)
	}
	page := rep.url(inspectorRoute)

	opened, openErr := openInBrowser(ctx, page)
	if u.asJSON {
		fields := map[string]any{"url": page, "opened": opened, "exit": exitOK}
		if rep.name != "" {
			fields["replica"] = rep.name
		}
		if openErr != nil {
			fields["open_error"] = firstLine(openErr.Error())
		}
		u.emit("inspector", fields)
		return exitOK
	}

	parts := []string{"inspector", page}
	if rep.name != "" {
		parts = append(parts, "replica "+rep.name)
	}
	u.note("inspector", nil, parts...)
	if openErr != nil {
		// Advice rather than a failure: the address is on the stream above, which
		// is the part the developer actually needs.
		u.advise(advice{
			Cause:  "could not launch a browser: " + firstLine(openErr.Error()),
			Action: "Open the address above yourself.",
		})
	}
	return exitOK
}

// openInBrowser hands the URL to the desktop's opener. It reports whether a
// launch was attempted, so `--json` does not claim a tab that never opened.
func openInBrowser(ctx context.Context, url string) (bool, error) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", url)
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", url)
	default:
		// xdg-open is the freedesktop standard and is absent on a headless box,
		// which is a normal place to run this — hence the error path rather than
		// an assumption.
		cmd = exec.CommandContext(ctx, "xdg-open", url)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		if text := strings.TrimSpace(string(out)); text != "" {
			return false, fmt.Errorf("%s: %s", err, firstLine(text))
		}
		return false, err
	}
	return true, nil
}

// ── allons inspect ──────────────────────────────────────────────────────────

// reportSnapshot prints the §17 line — endpoint, peers, heads, pending,
// conflicts — from the panels, keeping the five states of §14.1 as five things.
//
// There is deliberately no aggregate verdict. "Saved on this device" and "every
// known peer has it" are different promises, and one summary word for both is
// how a local-first application loses user trust (§14.1). The plain-language
// summary is printed *as well*, because diag.Status.Summary is the same string
// the UI renders and a developer comparing the two should see one string.
func reportSnapshot(u *ui, rep *replica, snap inspector.Snapshot) int {
	if u.asJSON {
		// The inspector's own object, relayed whole, plus how it was reached.
		// Re-shaping it here would give an editor two answers to one question and
		// leave the CLI's version untested against a real workspace.
		fields := map[string]any{"url": rep.url(inspectorRoute), "snapshot": snap, "exit": exitOK}
		if rep.name != "" {
			fields["replica"] = rep.name
		}
		u.emit("inspect", fields)
		return exitOK
	}

	head := []string{"inspect"}
	if id := snap.Process.AppID; id != "" {
		head = append(head, id)
	}
	if rep.name != "" {
		head = append(head, "replica "+rep.name)
	}
	head = append(head, rep.url(inspectorRoute))
	u.note("inspect", nil, head...)

	st := snap.Process.Status
	rows := []kv{
		{"status", st.Summary()},
		{"network", st.Network.String()},
		{"local", localLine(snap)},
		{"replication", fmt.Sprintf("%s · %d of %d devices current",
			st.Replication, st.PartialCurrent, st.PartialTotal)},
		{"storage", withReason(st.Storage.String(), st.StorageReason)},
		{"workspace", st.Workspace.String()},
		// §17's `inspect` line promises an endpoint id, a ticket, and paths. Two
		// of the three are not on any panel, and printing nothing at all would
		// read as "there are none" rather than "this build does not report them".
		{"endpoint", "the inspector reports no endpoint id or ticket yet; peer paths appear " +
			"under each workspace's peers line (see docs/deferred.md)"},
		{"schema", fmt.Sprintf("version %d, min readable %d, hash %s",
			snap.Process.SchemaVersion, snap.Process.SchemaMinReadable,
			or(ids(u, snap.Process.SchemaHash), "not set — this build's schema was not generated"))},
		{"build", or(snap.Process.Build, "unknown — the binary carries no build info")},
		{"data dir", or(snap.Process.DataDir, "unknown")},
	}
	fmt.Fprint(u.out, renderKV(rows))
	for _, note := range snap.Notes {
		fmt.Fprintln(u.err, "note"+sep+note)
	}
	for _, w := range snap.Workspaces {
		printWorkspace(u, w)
	}
	return exitOK
}

// printWorkspace prints one workspace's peers, heads, pending work, and
// conflicts. A panel that failed prints its own error: a count that could not be
// computed must never render as a zero, because a zero meaning "nothing
// happened" and a zero meaning "the query failed" send a developer to two
// different places.
func printWorkspace(u *ui, w inspector.WorkspacePanels) {
	parts := []string{"workspace", or(w.Name, ids(u, w.ID))}
	if w.Active {
		parts = append(parts, "active")
	}
	parts = append(parts, plural(w.LastCommand.Total, "operation"))
	u.note("workspace", nil, parts...)

	rows := []kv{
		{"state", withReason(w.Status.State.String(), w.Status.StateReason)},
		{"storage", withReason(w.Status.Storage.String(), w.Status.StorageReason)},
		{"replica", ids(u, w.Replica) + " (this device, in this workspace)"},
		{"heads", headsLine(u, w.Peers)},
		{"peers", peersLine(u, w.Peers)},
		{"pending", pendingLine(w)},
		{"quarantine", quarantineLine(w.Quarantine)},
		{"conflicts", conflictsLine(w)},
	}
	if w.Err != "" {
		rows = append(rows, kv{"error", w.Err})
	}
	if w.Degraded != "" {
		rows = append(rows, kv{"degraded", w.Degraded})
	}
	if w.StateNote != "" {
		rows = append(rows, kv{"note", w.StateNote})
	}
	fmt.Fprint(u.out, renderKV(rows))
}

// localLine is the one state that carries a real claim with no peers at all:
// "saved on this device" is true offline and alone (DESIGN.md §14.1).
func localLine(snap inspector.Snapshot) string {
	l := snap.Process.Status.Local
	saved := "committed"
	if !l.Committed {
		saved = "not yet committed"
	}
	return saved + " · " + plural(int(l.PendingOps), "operation") + " pending to send"
}

func headsLine(u *ui, p inspector.PeersPanel) string {
	if p.Err != "" {
		return "unavailable — " + p.Err
	}
	parts := []string{"ours " + strconv.FormatUint(p.OurHead, 10)}
	for _, h := range p.Held {
		who := ids(u, h.Replica)
		if h.Ours {
			who += " (ours)"
		}
		row := fmt.Sprintf("%s contiguous %d of %d", who, h.Contiguous, h.Max)
		if h.Missing > 0 {
			row += fmt.Sprintf(", %d missing", h.Missing)
		}
		parts = append(parts, row)
	}
	if p.Synced {
		parts = append(parts, "synced")
	} else if p.Note != "" {
		parts = append(parts, "not synced: "+p.Note)
	}
	return strings.Join(parts, " · ")
}

// peersLine renders each session's position *and why it is there*: not
// "backoff" but "backoff after handshake rejected: schema_hash_mismatch"
// (DESIGN.md §14.5). The Why string is built by the panel, so both surfaces say
// the same thing.
func peersLine(u *ui, p inspector.PeersPanel) string {
	if len(p.Sessions) == 0 {
		return "no sessions in this process"
	}
	rows := make([]string, 0, len(p.Sessions))
	for _, s := range p.Sessions {
		row := ids(u, s.Replica) + " " + s.Why
		if s.Path != diag.PathNone {
			row += " · path " + s.Path.String()
		}
		if s.RTT > 0 {
			row += " · rtt " + s.RTT.Round(time.Millisecond).String()
		}
		rows = append(rows, row)
	}
	return strings.Join(rows, " · ")
}

func pendingLine(w inspector.WorkspacePanels) string {
	q := w.Queues
	if q.Err != "" {
		return "unavailable — " + q.Err
	}
	o := q.Outbox
	if o.Err != "" {
		return "outbox unavailable — " + o.Err
	}
	line := fmt.Sprintf("outbox %d pending · %d running · %d dead", o.Pending, o.Running, o.Dead)
	if q.Dropped > 0 {
		line += fmt.Sprintf(" · %d change events dropped (a freshness symptom, not data loss)", q.Dropped)
	}
	return line
}

// conflictsLine reports unresolved conflict records, and where the number came
// from.
//
// The rest of `diag.WorkspaceStatus` is now derived from the log by the panels;
// Conflicts is not, and the reason is on the panel's own Unfed list: the schema
// has no conflict-record table at all, so a zero here is the absence of a
// mechanism rather than a count. A bare "0" would be a number meaning "nobody
// computed this" rendered as "there are none", and those two send a developer to
// different places — which is the one thing the panels refuse to do, and this
// relays them rather than improving on them.
func conflictsLine(w inspector.WorkspacePanels) string {
	if w.Status.Conflicts > 0 {
		return strconv.Itoa(w.Status.Conflicts)
	}
	return "0 reported — no conflict-record table exists in the schema, so this is not a measurement"
}

func quarantineLine(q inspector.QuarantinePanel) string {
	if q.Err != "" {
		return "unavailable — " + q.Err
	}
	if q.Total == 0 {
		return "none stored unapplied"
	}
	kinds := make([]string, 0, len(q.Groups))
	for _, g := range q.Groups {
		kinds = append(kinds, fmt.Sprintf("%s@%d ×%d (%s)", g.Kind, g.SchemaVersion, g.Count, g.Reason))
	}
	return plural(q.Total, "operation") + " stored unapplied · " + strings.Join(kinds, " · ")
}

// ── allons inspect ops ──────────────────────────────────────────────────────

// reportOps lists the operation log as the panels see it.
//
// `--replica` keeps its §17.1 meaning here — which replica to *address* — rather
// than §17's sketch of `ops --replica R`, which would filter by author. Two
// meanings for one flag is exactly the ambiguity §17.1 forbids, and §17.1 is the
// section that requires identical spelling on every command. The author is a
// column instead, marked ours or theirs.
func reportOps(u *ui, rep *replica, snap inspector.Snapshot, workspace string, from uint64) int {
	w, err := pickWorkspace(snap, workspace)
	if err != nil {
		return failReplica(u, err)
	}

	kept := make([]inspector.Op, 0, len(w.LastCommand.Ops))
	oldest := ^uint64(0)
	for _, op := range w.LastCommand.Ops {
		if op.Seq < oldest {
			oldest = op.Seq
		}
		if op.Seq >= from {
			kept = append(kept, op)
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].HLC < kept[j].HLC })

	// The panels are bounded so that a million-operation log cannot make the
	// inspector the slowest page in the application (inspector.DefaultRecent). A
	// --from below the window would otherwise silently look like an empty log.
	truncated := len(w.LastCommand.Ops) < w.LastCommand.Total
	windowNote := ""
	if truncated && len(w.LastCommand.Ops) > 0 {
		windowNote = fmt.Sprintf("the inspector serves the most recent %d of %d operations, "+
			"so anything before seq %d is not in this view",
			len(w.LastCommand.Ops), w.LastCommand.Total, oldest)
	}

	if u.asJSON {
		fields := map[string]any{
			"url": rep.url(inspectorRoute), "workspace": w.ID, "ops": kept,
			"total": w.LastCommand.Total, "truncated": truncated, "exit": exitOK,
		}
		if rep.name != "" {
			fields["replica"] = rep.name
		}
		if windowNote != "" {
			fields["note"] = windowNote
		}
		u.emit("ops", fields)
		return exitOK
	}

	head := []string{"ops", "workspace " + or(w.Name, ids(u, w.ID)),
		fmt.Sprintf("%d of %s", len(kept), plural(w.LastCommand.Total, "operation"))}
	u.note("ops", nil, head...)
	if w.LastCommand.Err != "" {
		fmt.Fprintln(u.err, "error: "+w.LastCommand.Err)
		return exitFailed
	}
	if len(kept) == 0 {
		fmt.Fprintln(u.out, "  no operation in this window")
	} else {
		// A header, because six unlabelled columns of identifiers is a puzzle
		// rather than a diagnostic.
		fmt.Fprintf(u.out, "  %-8s %-20s %-10s %-16s %-6s %s\n",
			"seq", "kind", "op", "hlc", "author", "state")
	}
	for _, op := range kept {
		author := "theirs"
		if op.Ours {
			author = "ours"
		}
		state := "applied"
		if !op.Applied {
			state = "quarantined"
		}
		fmt.Fprintf(u.out, "  %-8d %-20s %-10s %-16s %-6s %s\n",
			op.Seq, op.Kind, opID(u, op), hlcAt(op), author, state)
	}
	if windowNote != "" {
		fmt.Fprintln(u.err, "note"+sep+windowNote)
	}
	return exitOK
}

// ── allons inspect quarantine ───────────────────────────────────────────────

// reportQuarantine lists stored-but-unapplied operations grouped by (kind,
// schema_ver) with the reason, because the reason is what makes the fix legible:
// upgrade this build, or drain what it already understands (DESIGN.md §14.5).
func reportQuarantine(u *ui, rep *replica, snap inspector.Snapshot, workspace string) int {
	w, err := pickWorkspace(snap, workspace)
	if err != nil {
		return failReplica(u, err)
	}
	q := w.Quarantine

	if u.asJSON {
		fields := map[string]any{
			"url": rep.url(inspectorRoute), "workspace": w.ID,
			"groups": q.Groups, "total": q.Total, "exit": exitOK,
		}
		if rep.name != "" {
			fields["replica"] = rep.name
		}
		u.emit("quarantine", fields)
		return exitOK
	}

	u.note("quarantine", nil, "quarantine",
		"workspace "+or(w.Name, ids(u, w.ID)), plural(q.Total, "operation"))
	if q.Err != "" {
		fmt.Fprintln(u.err, "error: "+q.Err)
		return exitFailed
	}
	if q.Note != "" {
		fmt.Fprint(u.out, renderKV([]kv{{"note", q.Note}}))
	}
	for _, g := range q.Groups {
		u.note("group", nil, g.Kind,
			fmt.Sprintf("schema_ver %d", g.SchemaVersion), plural(g.Count, "operation"), g.Reason)
		rows := []kv{{"why", g.Explain}}
		if g.Milestone != "" {
			rows = append(rows, kv{"arrives", g.Milestone})
		}
		rows = append(rows, kv{"seen", g.First.Format(time.RFC3339) + " to " + g.Last.Format(time.RFC3339)})
		fmt.Fprint(u.out, renderKV(rows))
	}
	return exitOK
}

// ── allons inspect invites ──────────────────────────────────────────────────

// reportInvites lists this replica's invitations, who holds a capability, and —
// the part that would be dishonest to omit — what an invitation at v0.2.0 cannot
// do (DESIGN.md §9.5, §3.1).
//
// It replaced a stub that said "roles and invitations at v0.2.0". That message
// was true when it was written and became false the moment §9 landed, which is
// the worst state a refusal can be in: it names a milestone that has shipped, so
// a reader concludes the command is broken rather than that they are.
//
// The caveats are printed rather than left to documentation, and they are the
// panel's own strings rather than a second copy written here. Three of them
// matter enough to be on the screen where somebody is about to paste a link into
// a chat window:
//
//   - `invites` does not replicate, so this list is what *this* device holds and
//     a third peer cannot verify an enrollment against an invitation it never
//     saw. §9.5's "any peer can verify" is not yet true.
//   - An invitation confers a capability and does not hand over the workspace.
//     `App.JoinWorkspace` does not exist, so only a device that already holds
//     this log can redeem one.
//   - `uses` is what this replica observed. The cap is advisory by §9.5's own
//     words, and two devices redeeming a single-use link across a partition is
//     not prevented — see localtest's fault-matrix row for what that costs.
//
// Members are printed alongside because an invitation and the membership it
// produces are one question: "who is in, and who is on their way in".
func reportInvites(u *ui, rep *replica, snap inspector.Snapshot, workspace string) int {
	w, err := pickWorkspace(snap, workspace)
	if err != nil {
		return failReplica(u, err)
	}
	inv, mem := w.Invites, w.Members

	if u.asJSON {
		fields := map[string]any{
			"url": rep.url(inspectorRoute), "workspace": w.ID,
			"invites": inv, "members": mem, "governance": w.Governance, "exit": exitOK,
		}
		if rep.name != "" {
			fields["replica"] = rep.name
		}
		u.emit("invites", fields)
		return exitOK
	}

	u.note("invites", nil, "invites", "workspace "+or(w.Name, ids(u, w.ID)),
		fmt.Sprintf("%d of %s redeemable", inv.Live, plural(inv.Total, "invitation")))
	if inv.Err != "" {
		fmt.Fprintln(u.err, "error: "+inv.Err)
		return exitFailed
	}
	if len(inv.Rows) == 0 {
		fmt.Fprint(u.out, renderKV([]kv{{"none", or(inv.Note, "this device holds no invitation")}}))
	}
	for _, r := range inv.Rows {
		state := "live"
		switch {
		case r.Revoked:
			state = "revoked"
		case r.Expired:
			state = "expired"
		case r.Spent:
			state = "spent"
		}
		u.note("invite", nil, ids(u, r.ID), r.Role, state)
		rows := []kv{
			{"uses", inviteUses(r)},
			{"expires", "hlc " + strconv.FormatUint(r.NotAfter, 10)},
			{"issued by", ids(u, r.IssuedBy) + " at hlc " + strconv.FormatUint(r.IssuedHLC, 10)},
		}
		if r.Label != "" {
			rows = append(rows, kv{"label", r.Label})
		}
		if len(r.Redeemers) > 0 {
			who := make([]string, 0, len(r.Redeemers))
			for _, d := range r.Redeemers {
				who = append(who, ids(u, d))
			}
			rows = append(rows, kv{"redeemed by", strings.Join(who, ", ")})
		}
		if r.Note != "" {
			rows = append(rows, kv{"note", r.Note})
		}
		fmt.Fprint(u.out, renderKV(rows))
	}

	u.note("members", nil, "members",
		fmt.Sprintf("%s across %s", plural(mem.Total, "device"), plural(mem.Users, "user")))
	if mem.Err != "" {
		fmt.Fprintln(u.err, "error: "+mem.Err)
	}
	if len(mem.Rows) == 0 && mem.Note != "" {
		fmt.Fprint(u.out, renderKV([]kv{{"none", mem.Note}}))
	}
	for _, r := range mem.Rows {
		who := ids(u, r.Replica)
		if r.Ours {
			who += " (this device)"
		}
		rows := []kv{{"role", r.Role}, {"granted by", ids(u, r.GrantedBy)}, {"window", memberWindow(r)}}
		if r.Invite != "" {
			rows = append(rows, kv{"via invite", ids(u, r.Invite)})
		}
		if r.Note != "" {
			rows = append(rows, kv{"note", r.Note})
		}
		u.note("member", nil, who, r.Role)
		fmt.Fprint(u.out, renderKV(rows))
	}
	for _, r := range mem.Revoked {
		u.note("revoked", nil, ids(u, r.Key), "from hlc "+strconv.FormatUint(r.Effective, 10))
		rows := []kv{{"revoked by", ids(u, r.RevokedBy)}}
		if r.Reason != "" {
			rows = append(rows, kv{"reason", r.Reason})
		}
		if r.Retroactive {
			rows = append(rows, kv{"retroactive",
				"it reaches back before the operation that ordered it, so §9.4's " +
					"re-evaluation pass un-applied what this key wrote in between"})
		}
		fmt.Fprint(u.out, renderKV(rows))
	}

	if g := w.Governance; g.Forked {
		u.note("governance", nil, "ownership fork", fmt.Sprintf("%d claimants", len(g.Claimants)))
		fmt.Fprint(u.out, renderKV([]kv{{"why", g.Note}}))
	}
	for _, c := range inv.Caveats {
		fmt.Fprintln(u.err, "note"+sep+c)
	}
	return exitOK
}

// inviteUses renders §9.5's advisory cap and this replica's observation of it.
func inviteUses(r inspector.InviteRow) string {
	if r.MaxUses == 0 {
		return strconv.Itoa(r.Uses) + " observed here, unbounded"
	}
	return fmt.Sprintf("%d of %d observed here (advisory: a concurrent overuse across a "+
		"partition is not prevented)", r.Uses, r.MaxUses)
}

// memberWindow renders §9.3 rule 5's half-open window, and says what "expired"
// was measured against — the log's newest reading, never a wall clock.
func memberWindow(r inspector.MemberRow) string {
	if !r.Expiring {
		return "[" + strconv.FormatUint(r.NotBefore, 10) + ", no expiry)"
	}
	s := fmt.Sprintf("[%d, %d)", r.NotBefore, r.NotAfter)
	if r.Expired {
		s += " — closed, as of the newest operation this replica holds"
	}
	return s
}

// ── shared rendering ────────────────────────────────────────────────────────

// pickWorkspace applies §17.1's rule to what the replica reports: an explicit
// `--workspace` wins, one open workspace needs no choice, and anything else is an
// error carrying the list. The manifest's own workspace list cannot answer this —
// it records what a project has seen, not what the process has open.
func pickWorkspace(snap inspector.Snapshot, want string) (inspector.WorkspacePanels, error) {
	if len(snap.Workspaces) == 0 {
		return inspector.WorkspacePanels{}, &replicaError{
			Cause: "this replica has no workspace open, so there is nothing to list",
			Action: "The framework's routes work with none open (DESIGN.md §11.1) — create one in " +
				"the application, then run this again.",
		}
	}
	if want == "" {
		if len(snap.Workspaces) == 1 {
			return snap.Workspaces[0], nil
		}
		names := make([]string, 0, len(snap.Workspaces))
		for _, w := range snap.Workspaces {
			names = append(names, or(w.Name, "")+" "+shortID(w.ID))
		}
		return inspector.WorkspacePanels{}, &replicaError{
			Cause:  fmt.Sprintf("this replica has %d workspaces open and none was named", len(snap.Workspaces)),
			Action: "Pass --workspace with one of:\n" + list(names),
		}
	}
	for _, w := range snap.Workspaces {
		if w.Name == want || w.ID == want || shortID(w.ID) == want {
			return w, nil
		}
	}
	names := make([]string, 0, len(snap.Workspaces))
	for _, w := range snap.Workspaces {
		names = append(names, or(w.Name, "")+" "+shortID(w.ID))
	}
	return inspector.WorkspacePanels{}, &replicaError{
		Cause:  fmt.Sprintf("no open workspace named %q on this replica", want),
		Action: "Open workspaces:\n" + list(names),
	}
}

// ids renders an identifier the way §14.6 asks for: §14.2's first-eight-hex
// convention by default, and the whole value under --verbose. The `--json` form
// always carries the full identifier, because a machine has no reason to be
// spared it.
func ids(u *ui, s string) string {
	if u.verbose {
		return s
	}
	return shortID(s)
}

// opID renders an operation's identifier from the two forms the panel already
// computed, so the CLI never truncates one itself.
func opID(u *ui, op inspector.Op) string {
	if u.verbose {
		return op.OpID
	}
	return op.Short
}

// shortID is §14.2's identifier convention: the first 8 hex characters.
func shortID(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8] + "…"
}

// hlcAt renders a packed clock reading the way a developer reads one: the wall
// component they correlate against, and the counter that makes two operations in
// the same millisecond orderable (DESIGN.md §7.2).
func hlcAt(op inspector.Op) string {
	return op.Wall.Format("15:04:05.000") + "+" + strconv.Itoa(int(op.Counter))
}

// withReason keeps a state and its cause together. A degraded store without a
// reason is not a diagnosis (DESIGN.md §14.1).
func withReason(state, reason string) string {
	if reason == "" {
		return state
	}
	return state + " — " + reason
}

// or renders a placeholder for an absent value, so a blank never reads as a
// value nobody bothered to fill in. It mirrors the inspector template's own
// helper so the two surfaces agree.
func or(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
