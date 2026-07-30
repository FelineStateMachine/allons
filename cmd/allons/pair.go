package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/pairing"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/transport/iroh"
)

// `allons pair` is the command you run on a pairing offer *before* you act on it
// (ROADMAP 0.1-e). It says what the string is, what redeeming it would give away,
// when it stops being honoured, and — with `--dial` — whether the device that
// minted it still answers.
//
// # Why it checks an offer rather than performing one
//
// Redeeming an offer means adding a peer to a running replica's sync engine, and
// this binary cannot reach one. Two independent reasons, and both are structural
// rather than missing plumbing:
//
//   - **This binary has no reducers.** A workspace is opened with the
//     application's generated `local.Schema` (DESIGN.md §3.1), and `allons` is one
//     generic executable that has never seen it. It cannot open a workspace, so it
//     cannot own an engine for one. This is the same reason `allons inspect` is an
//     HTTP client of the running application rather than a reader of its database.
//   - **The inspector is read-only, by design.** §14.5's panels are served by the
//     application itself and §3.2a makes every framework read query-only, so there
//     is no route through which a CLI could ask a running replica to add a peer.
//
// So minting and redeeming live in the application, on `local/pairing` plus
// `(*sync.Engine).AddPeer` — which is where DESIGN.md §4.5 puts them too: the
// invitation flow there is a pair of the application's own HTTP handlers, and §17
// lists no `pair` verb at all. Both halves are reachable there as of 0.1.0:
// `(*local.Workspace).Ticket` mints the address and `(*local.Workspace).Sync` is
// the engine `pairing.Redeem` consumes, so an application needs the eight lines in
// docs/daily.md §13 and no engine of its own. What a generic binary *can* do with
// an offer is read it, judge it, and dial it, and that turns out to be the moment
// the warning matters: it is the command to run on the string in the chat log,
// before it becomes a device.
//
// # The warning is not suppressible
//
// An offer is a bearer token that admits its holder to everything, and v0.1.0
// cannot revoke that. So the caveat lines are part of the report rather than
// advice a flag can turn off. See local/pairing for what they mean; the phrasing
// here is deliberately blunt, because "treat like a password" in the first
// paragraph is the mitigation DESIGN.md §19.1 lists for this exact risk.

// pairDialTimeout bounds a `--dial` reachability probe.
//
// Ten seconds, which is sync.DefaultHandshakeTimeout: a device that has not
// answered in the time the replication engine would give it is a device
// replication would also give up on, so reporting "no" here matches what pairing
// would actually do. A diagnostic that can hang is one nobody runs twice, which
// is the same reason `doctor` has a deadline — and this one is the whole cost of
// probing an address nobody is listening on.
const pairDialTimeout = 10 * time.Second

// grantsAtThisRelease is what redeeming an offer confers. One sentence, printed
// every time, because it is the whole content of "single implicit editor role":
// there are no roles to choose between, so every joiner gets this one.
const grantsAtThisRelease = "full read and write on this workspace — every operation, past and future. " +
	"There are no roles at v0.1.0, so a joining device is an editor by construction (ROADMAP 0.1-e)."

// recordsAtThisRelease is the half that a reader is most likely to assume wrongly.
const recordsAtThisRelease = "nothing. Joining emits no operation, because the auth.enroll and auth.grant " +
	"reducers arrive at v0.2.0, so there is no membership record and no way to revoke a device that " +
	"redeemed this (DESIGN.md §9.2, §9.5)."

func cmdPair(e *env, args []string) int {
	c := newFlags(e, "pair")
	c.targeting()
	dial := c.Bool("dial", false, "dial the endpoint the offer names, to see whether that device answers")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	if c.NArg() == 0 {
		return u.failWith(&usageError{
			Cause: "allons pair needs a pairing offer",
			Action: "Pass the `" + pairing.Scheme + ":" + pairing.Version + ":…` string a device offered:\n" +
				"  allons pair allons-pair:v1:…\n" +
				"An application mints one with local/pairing and its own endpoint's ticket; this " +
				"command reads and checks one, and cannot mint or redeem — see cmd/allons/pair.go.",
		}, exitUsage)
	}
	if c.NArg() > 1 {
		return u.failWith(usagef("allons pair takes one offer, and %d were given", c.NArg()), exitUsage)
	}

	rep := checkOffer(c, e, c.Arg(0), *dial)
	return reportOffer(u, rep)
}

// ── the report ──────────────────────────────────────────────────────────────

// offerReport is everything the command found out, gathered before anything is
// printed so that the human and `--json` renderings are two views of one answer
// rather than two code paths (DESIGN.md §17.2).
type offerReport struct {
	// Err is set when the string is not an offer at all. Everything else is then
	// zero, and the report is one sentence.
	Err error

	Offer   pairing.Offer
	Expired bool
	// In is the time until expiry, negative once it has passed.
	In time.Duration
	// Now is the instant every judgement in this report was made against,
	// recorded because "expires in 4 minutes" is only meaningful beside it.
	Now time.Time

	// Endpoint is the address the ticket resolves to, when this build can parse
	// one. EndpointErr says why not.
	Endpoint    transport.Addr
	EndpointErr error

	// Local is what the targeted replica already holds, for the one question a
	// reader always has next: is this the workspace I am already in?
	Local    localWorkspace
	LocalErr error
	// ALPN is the application protocol `--dial` will negotiate, derived from the
	// resolved AppID exactly as local.Config derives it. Empty when no
	// application is known, which is a reason not to dial rather than a fault.
	ALPN string
	// Reach is nil unless `--dial` was passed.
	Reach *reachability
}

// localWorkspace is one workspace found in the targeted data directory.
type localWorkspace struct {
	ID    oplog.WorkspaceID
	Name  string
	Found bool
	// Matches records whether the offer names it. Kept separate from Found
	// because "this project holds two workspaces and neither matches" and "this
	// project holds nothing" are different answers.
	Matches bool
	Dir     string
}

// reachability is the outcome of `--dial`.
type reachability struct {
	OK     bool
	Path   transport.PathInfo
	Reason string
}

// checkOffer does every read the report needs. It is separate from printing so
// the tests can assert on the findings rather than on the layout.
func checkOffer(c *cmdFlags, e *env, token string, dial bool) offerReport {
	rep := offerReport{Now: time.Now()}

	off, err := pairing.Parse(token)
	if err != nil {
		rep.Err = err
		return rep
	}
	rep.Offer = off
	rep.Expired = off.Expired(rep.Now)
	rep.In = off.NotAfter.Sub(rep.Now)

	// The ticket is opaque to everything but the transport that minted it
	// (DESIGN.md §9.5), so this is a real capability question and not a parsing
	// convenience: a build without networking cannot say which endpoint the offer
	// points at, and saying so is better than leaving the row out.
	rep.Endpoint, rep.EndpointErr = iroh.ParseTicket(off.Ticket)

	// Resolved once, and both of the two things it answers are optional: which
	// replica to compare against, and which application's ALPN to dial. Neither
	// failing is a reason to withhold the report, because the caveats are the part
	// that matters and they do not depend on either.
	tgt, tgtErr := resolveTarget(c, e)
	rep.Local, rep.LocalErr = localWorkspaceIn(tgt, tgtErr, off.Workspace)

	appID := c.target.app
	if appID == "" && tgt != nil {
		appID = tgt.AppID
	}
	if appID != "" {
		// Derived exactly as local.Config derives it, because a dial on any other
		// ALPN is refused by the peer's own check and would report "unreachable"
		// about a device that is answering perfectly
		// (local/transport/iroh/endpoint.go).
		rep.ALPN = appID + "/sync/1"
	}
	if dial {
		rep.Reach = dialOffer(rep)
	}
	return rep
}

// dialOffer opens a throwaway endpoint and connects, which answers exactly one
// question: does something at that address speak this application's protocol
// right now.
//
// It stops there, and the report says so. A HELLO would need this workspace's
// replica key to sign the channel binding (DESIGN.md §8.1) and a workspace to
// announce heads for, and this binary has neither — so "reachable" here means
// bytes can flow, never "this device would accept you".
func dialOffer(rep offerReport) *reachability {
	switch {
	case rep.EndpointErr != nil:
		return &reachability{Reason: "the ticket cannot be read by this build: " + firstLine(rep.EndpointErr.Error())}
	case rep.ALPN == "":
		return &reachability{Reason: "no AppID is known, and a dial needs the application's ALPN. " +
			"Run this inside the project, or name the application with `--app dev.example.notes`."}
	}

	ctx, cancel := context.WithTimeout(context.Background(), pairDialTimeout)
	defer cancel()

	// Relays are deliberately left enabled, unlike in the transport's own tests: a
	// probe that disabled them would report "unreachable" for every device behind
	// a NAT, which is most of them, and the question here is whether pairing would
	// work rather than whether a direct path exists. The `reachable` row prints
	// which path it got, so a relayed answer is visible as itself (DESIGN.md §14.1).
	tr, err := iroh.New(ctx, iroh.Options{ALPN: rep.ALPN})
	if err != nil {
		if errors.Is(err, iroh.ErrUnavailable) {
			return &reachability{Reason: "this build has no networking — it was compiled without " +
				"the iroh build tag, so there is no endpoint to dial from (docs/gate-b.md)."}
		}
		return &reachability{Reason: "cannot open a local endpoint: " + firstLine(err.Error())}
	}
	defer func() { _ = tr.Close(context.WithoutCancel(ctx)) }()

	conn, err := tr.Dial(ctx, rep.Endpoint)
	if err != nil {
		return &reachability{Reason: firstLine(err.Error())}
	}
	path := conn.Path()
	// Closed with a reason, so the other side's log says what happened rather
	// than showing a session that started and vanished (DESIGN.md §8.3).
	_ = conn.CloseWith(transport.CloseNormal, "pairing reachability check, no handshake attempted")
	return &reachability{OK: true, Path: path}
}

// reportOffer prints the findings and returns the exit code.
//
// An offer that cannot be parsed, or has expired, or was probed and did not
// answer, is exit 1: the command ran and the answer is no (see exit.go). Only a
// malformed *invocation* is 2.
func reportOffer(u *ui, rep offerReport) int {
	if rep.Err != nil {
		if u.asJSON {
			u.emit("pair", map[string]any{
				"ok": false, "valid": false, "exit": exitFailed, "error": rep.Err.Error(),
			})
			return exitFailed
		}
		return u.failWith(rep.Err, exitFailed)
	}

	code := exitOK
	if rep.Expired {
		code = exitFailed
	}
	if rep.Reach != nil && !rep.Reach.OK {
		code = exitFailed
	}

	if u.asJSON {
		u.emit("pair", pairJSON(rep, code))
		return code
	}

	head := []string{"pair", "offer " + rep.Offer.ID.Short(),
		"workspace " + rep.Offer.Workspace.Short()}
	if rep.Offer.Name != "" {
		head = append(head, fmt.Sprintf("%q", rep.Offer.Name))
	}
	if rep.Expired {
		head = append(head, "EXPIRED")
	}
	u.note("pair", nil, head...)

	rows := []kv{
		{"expires", expiryLine(rep)},
		{"fingerprint", rep.Offer.Fingerprint()},
		{"endpoint", endpointLine(rep)},
	}
	if rep.Reach != nil {
		rows = append(rows, kv{"reachable", reachLine(rep)})
	}
	rows = append(rows,
		kv{"grants", grantsAtThisRelease},
		kv{"records", recordsAtThisRelease},
		kv{"this device", localLineFor(rep)},
	)
	fmt.Fprint(u.out, renderKV(rows))

	// stderr, so a script capturing stdout still gets the report and a human
	// still gets the warning (DESIGN.md §17).
	u.advise(advice{
		Cause: "a pairing offer is a bearer token: anyone holding this string joins the workspace",
		Action: "Treat it like a password. It cannot be revoked at v0.1.0, and a device that " +
			"redeems it keeps full access even after the offer expires.",
	})
	return code
}

// pairJSON is the machine rendering. The keys are stable and flat enough to
// branch on: `valid`, `expired` and `reachable` are the three questions, and
// `revocable` is there because an editor integration should be able to surface
// the caveat without parsing prose.
func pairJSON(rep offerReport, code int) map[string]any {
	offer := map[string]any{
		"id":          rep.Offer.ID.String(),
		"fingerprint": rep.Offer.Fingerprint(),
		"workspace":   rep.Offer.Workspace.String(),
		"name":        rep.Offer.Name,
		"expires":     rep.Offer.NotAfter.Format(time.RFC3339),
		"expires_in":  rep.In.Round(time.Second).String(),
	}
	out := map[string]any{
		"ok":      code == exitOK,
		"exit":    code,
		"valid":   true,
		"expired": rep.Expired,
		"checked": rep.Now.UTC().Format(time.RFC3339),
		"offer":   offer,
		// The two facts a caller must not have to infer.
		"grants":    "editor",
		"recorded":  false,
		"revocable": false,
	}
	if rep.EndpointErr != nil {
		out["endpoint_error"] = firstLine(rep.EndpointErr.Error())
	} else {
		out["endpoint"] = map[string]any{
			"id":     hex.EncodeToString(rep.Endpoint.Endpoint[:]),
			"relay":  rep.Endpoint.Relay,
			"direct": rep.Endpoint.Direct,
		}
	}
	if rep.ALPN != "" {
		out["alpn"] = rep.ALPN
	}
	if rep.Reach != nil {
		reach := map[string]any{"ok": rep.Reach.OK}
		if rep.Reach.OK {
			reach["path"] = rep.Reach.Path.Kind.String()
			reach["handshake"] = false
		} else {
			reach["reason"] = rep.Reach.Reason
		}
		out["reachable"] = reach
	}
	local := map[string]any{"found": rep.Local.Found, "matches": rep.Local.Matches}
	if rep.Local.Found {
		local["workspace"] = rep.Local.ID.String()
		local["name"] = rep.Local.Name
		local["dir"] = rep.Local.Dir
	}
	if rep.LocalErr != nil {
		local["error"] = firstLine(rep.LocalErr.Error())
	}
	out["local"] = local
	return out
}

func expiryLine(rep offerReport) string {
	stamp := rep.Offer.NotAfter.Format(time.RFC3339)
	if rep.Expired {
		return fmt.Sprintf("expired %s ago, at %s — this offer will not be redeemed by this build",
			(-rep.In).Round(time.Second), stamp)
	}
	return fmt.Sprintf("in %s, at %s", rep.In.Round(time.Second), stamp)
}

func endpointLine(rep offerReport) string {
	if rep.EndpointErr != nil {
		if errors.Is(rep.EndpointErr, iroh.ErrUnavailable) {
			return "unavailable — this build has no networking, so the ticket cannot be read. " +
				"The offer itself is still readable (docs/gate-b.md)."
		}
		return "unreadable — " + firstLine(rep.EndpointErr.Error())
	}
	parts := []string{shortHex(rep.Endpoint.Endpoint[:])}
	if rep.Endpoint.Relay != "" {
		parts = append(parts, "relay "+rep.Endpoint.Relay)
	}
	parts = append(parts, plural(len(rep.Endpoint.Direct), "direct address"))
	return strings.Join(parts, sep)
}

func reachLine(rep offerReport) string {
	if !rep.Reach.OK {
		return "no — " + rep.Reach.Reason
	}
	line := "yes" + sep + rep.Reach.Path.Kind.String()
	if rtt := rep.Reach.Path.RTT; rtt > 0 {
		line += sep + rtt.Round(time.Millisecond).String()
	}
	return line + sep + "bytes can flow; no handshake was attempted, so this is not " +
		"a statement that the device would accept you"
}

func localLineFor(rep offerReport) string {
	switch {
	case rep.LocalErr != nil:
		return "unknown — " + firstLine(rep.LocalErr.Error())
	case !rep.Local.Found:
		return "does not hold this workspace yet, so redeeming would start it from an empty log"
	case rep.Local.Matches:
		return "already holds " + rep.Local.ID.Short() + " at " + rep.Local.Dir +
			" — redeeming would add a peer for a workspace it is already in"
	default:
		return "holds " + rep.Local.ID.Short() + " at " + rep.Local.Dir +
			", which is a different workspace from the offer's " + rep.Offer.Workspace.Short()
	}
}

// ── reading the targeted replica ────────────────────────────────────────────

// localWorkspaceIn answers "does the replica this command is pointed at already
// hold the offer's workspace" by reading the workspace directory names, which are
// the workspace ids (local/app_impl.go's workspaceDir).
//
// Directory names rather than the database: opening it needs the application's
// reducers, which this binary does not have, and reading the index is enough for
// the question. Nothing here writes, and a data directory that does not exist is
// an answer rather than a fault — a project that has never been run holds no
// workspace, which is exactly what a first pairing looks like.
func localWorkspaceIn(tgt *target, tgtErr error, want oplog.WorkspaceID) (localWorkspace, error) {
	if tgtErr != nil {
		// Outside a project, or two replicas and no `--replica`. Both are honest
		// reasons there is nothing to compare against, and §17.1 forbids guessing
		// between two candidates.
		return localWorkspace{}, tgtErr
	}

	dir := filepath.Join(tgt.DataDir, "workspaces")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return localWorkspace{Dir: tgt.DataDir}, nil
	}
	if err != nil {
		return localWorkspace{}, fmt.Errorf("cannot scan %s: %w", dir, err)
	}

	names := workspaceNames(dir)
	var first localWorkspace
	for _, en := range entries {
		if !en.IsDir() {
			continue
		}
		raw, err := hex.DecodeString(en.Name())
		if err != nil || len(raw) != len(oplog.WorkspaceID{}) {
			continue // a staging directory, or something that is not a workspace
		}
		var id oplog.WorkspaceID
		copy(id[:], raw)

		found := localWorkspace{ID: id, Name: names[en.Name()], Found: true,
			Matches: id == want, Dir: filepath.Join(tgt.DataDir, "workspaces", en.Name())}
		if found.Matches {
			return found, nil
		}
		if !first.Found {
			first = found
		}
	}
	if !first.Found {
		first.Dir = tgt.DataDir
	}
	return first, nil
}

// workspaceNames reads the display names out of the workspace index, which is a
// cache of replicated state and safe to read partially (local/index.go). A
// missing or corrupt index costs a name in the report and nothing else, so it is
// never an error here.
func workspaceNames(dir string) map[string]string {
	b, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return nil
	}
	var idx struct {
		Workspaces []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil
	}
	out := make(map[string]string, len(idx.Workspaces))
	for _, w := range idx.Workspaces {
		out[w.ID] = w.Name
	}
	return out
}

// shortHex abbreviates a raw identifier the way DESIGN.md §14.2 does in a log
// line. Named apart from the inspector's own helper so that neither file has to
// know the other exists.
func shortHex(b []byte) string {
	if len(b) > 4 {
		b = b[:4]
	}
	return hex.EncodeToString(b)
}
