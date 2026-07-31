package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
)

// `allons invite` mints an invitation for a replica on this machine and prints
// the URL (DESIGN.md §9.5). It is the command-line half of `Workspace.Invite`,
// for the developer who has a dev replica on disk and wants a second device in
// the workspace without writing a handler first.
//
// # Why this one can open a workspace when `allons pair` cannot
//
// cmd/allons/pair.go states the rule and it still holds: this binary has never
// seen the application's generated `local.Schema`, so it has no reducers, so it
// cannot apply an operation or own an engine. Minting an invitation needs
// neither. An invitation is *not* an operation — §9.5 defines no `auth.invite`
// kind — so nothing here is reduced, nothing is signed into the log, and the only
// row written is the one in `invites` that lets this replica admit the enrollment
// later. A workspace opened with an empty schema runs the framework's own
// migrations, registers the framework's own reducers, and leaves the
// application's tables alone (local/store/migrate.go skips an empty axis).
//
// Redeeming is still not here, and for the original reason: an enrollment is an
// operation, so redeeming one means applying it, which needs the reducers this
// binary does not have. DESIGN.md §3.1's `App.JoinWorkspace` is where that lives.
//
// # It refuses to mint while the replica is running
//
// Two reasons, and the second is the one that would be silent. A running replica
// owns that database and holds the endpoint bound to `keys/endpoint.key`; asking
// for a ticket here would bind a *second* endpoint on the same identity, and two
// sockets claiming one node id is a device that is reachable at whichever of them
// a peer happens to find. So the command stops and names what to do, rather than
// minting an invitation whose address may point at a socket that is about to
// disappear.
//
// The detection is the address file a dev build records at App.Start and unlinks
// at App.Close (local/devserve). A release build records nothing, so this is
// best-effort by construction; SQLite's own locking is the backstop for the
// database half, and there is none for the endpoint half.

// inviteBearerWarning is printed every time and is not suppressible, for the
// reason `allons pair` gives about a pairing offer: an invitation is a bearer
// capability, and "treat it like a password" in the first paragraph is the
// mitigation DESIGN.md §19.1 lists for exactly this risk.
const inviteBearerWarning = "an invitation is a bearer capability: anyone holding this URL joins " +
	"the workspace at that role until it expires"

func cmdInvite(e *env, args []string) int {
	c := newFlags(e, "invite")
	c.targeting()
	var (
		role    string
		expires time.Duration
		maxUses int
		label   string
	)
	// No backquotes in these usage strings: the flag package reads a backquoted
	// word as the value's type name (see cmdInspect's -from).
	c.StringVar(&role, "role", auth.RoleReader.String(),
		"role the invitation confers: reader, editor, admin, owner")
	c.DurationVar(&expires, "expires", auth.DefaultInviteLifetime,
		"how long the invitation stays redeemable")
	c.IntVar(&maxUses, "max-uses", 0,
		"advisory cap on redemptions, 0 for unbounded (see DESIGN.md 9.5)")
	c.StringVar(&label, "label", "",
		"a note to yourself; local to this device and never replicated")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	if c.NArg() > 0 {
		return u.failWith(&usageError{
			Cause:  fmt.Sprintf("allons invite takes no arguments, and %d were given", c.NArg()),
			Action: "Name the workspace with --workspace and the role with --role.",
		}, exitUsage)
	}
	r, err := auth.ParseRole(role)
	if err != nil {
		return u.failWith(&usageError{
			Cause:  fmt.Sprintf("%q is not a role", role),
			Action: "Pass --role with one of:\n  reader\n  editor\n  admin\n  owner",
		}, exitUsage)
	}
	if expires <= 0 {
		return u.failWith(&usageError{
			Cause:  fmt.Sprintf("--expires is %s, and an invitation that has already expired cannot be redeemed", expires),
			Action: "Give a positive duration, for example `--expires 24h`.",
		}, exitUsage)
	}
	if maxUses < 0 {
		return u.failWith(usagef("--max-uses is %d, and a negative cap is not a cap", maxUses), exitUsage)
	}

	tgt, err := resolveTarget(c, e)
	if err != nil {
		return u.fail(err)
	}
	if tgt.AppID == "" {
		return u.failWith(&usageError{
			Cause: "no AppID is known, and opening a replica's data directory needs one",
			Action: "Run this inside the project, or name the application with " +
				"`--app dev.example.notes`.",
		}, exitUsage)
	}
	if err := requireStopped(tgt); err != nil {
		return u.failWith(err, exitFailed)
	}

	rep, err := mintInvite(tgt, auth.InviteOptions{
		Role: r, Expires: expires, MaxUses: maxUses, Label: label,
	}, c.target.workspace)
	if err != nil {
		return u.fail(err)
	}
	return reportInvite(u, rep)
}

// ── minting ─────────────────────────────────────────────────────────────────

// inviteReport is everything the command found out, gathered before anything is
// printed so the human and `--json` renderings are two views of one answer
// rather than two code paths (DESIGN.md §17.2).
type inviteReport struct {
	Invite    auth.Invite
	Workspace local.WorkspaceRef
	// Now is the instant "expires in 24h" is relative to, recorded because the
	// invitation's own deadline is an HLC and a human wants a clock.
	Now     time.Time
	Expires time.Duration
}

// mintInvite opens the replica, mints, and closes. It is separate from printing
// so the tests can assert on the invitation rather than on the layout.
func mintInvite(tgt *target, o auth.InviteOptions, want string) (inviteReport, error) {
	ctx := context.Background()

	app, err := local.Open(ctx, local.Config{
		AppID:   tgt.AppID,
		DataDir: tgt.DataDir,
		// CustomBootstrap creates nothing. AutoWorkspace — the default — would
		// create a workspace named "Personal" in a data directory that has none,
		// so a mistyped --data-dir would leave a workspace behind instead of
		// saying it found none.
		Bootstrap: local.CustomBootstrap("/"),
		// Nothing here replicates: minting reads and writes one local row. The
		// endpoint still binds when the invitation asks for an address, which is
		// what Workspace.Ticket documents and why requireStopped ran first.
		Sync: local.SyncConfig{Autostart: local.AutostartOff},
		// The framework logs one line per migration and per workspace open, and
		// this command's contract is one status line (DESIGN.md §17.2).
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return inviteReport{}, err
	}
	defer func() { _ = app.Close(context.WithoutCancel(ctx)) }()

	ref, err := chooseWorkspace(app.Workspaces(), want, tgt.DataDir)
	if err != nil {
		return inviteReport{}, err
	}
	ws, err := app.OpenWorkspace(ctx, ref.ID)
	if err != nil {
		return inviteReport{}, err
	}
	inv, err := ws.Invite(ctx, o)
	if err != nil {
		return inviteReport{}, err
	}
	return inviteReport{
		Invite:    inv,
		Workspace: ref,
		Now:       time.Now(),
		Expires:   o.WithDefaults().Expires,
	}, nil
}

// chooseWorkspace applies DESIGN.md §17.1's one rule: an explicit choice wins, one
// candidate needs no choice, and anything else is an error carrying the list.
//
// A name or an id prefix, because the two audiences differ — a developer types
// "Personal" and a script pastes what `allons inspect` printed.
func chooseWorkspace(all []local.WorkspaceRef, want, dir string) (local.WorkspaceRef, error) {
	if want != "" {
		var hits []local.WorkspaceRef
		for _, w := range all {
			if w.Name == want || strings.HasPrefix(w.ID.String(), strings.ToLower(want)) {
				hits = append(hits, w)
			}
		}
		switch len(hits) {
		case 1:
			return hits[0], nil
		case 0:
			return local.WorkspaceRef{}, &usageError{
				Cause:  fmt.Sprintf("no workspace named %q in %s", want, dir),
				Action: "Available:\n" + workspaceList(all),
			}
		default:
			return local.WorkspaceRef{}, &usageError{
				Cause:  fmt.Sprintf("%q names %d workspaces", want, len(hits)),
				Action: "Name one exactly:\n" + workspaceList(hits),
			}
		}
	}
	switch len(all) {
	case 1:
		return all[0], nil
	case 0:
		return local.WorkspaceRef{}, &usageError{
			Cause: fmt.Sprintf("%s holds no workspace", dir),
			Action: "Run the application once so it creates one, or point at another " +
				"replica with --replica or --data-dir.",
		}
	default:
		return local.WorkspaceRef{}, &usageError{
			Cause:  fmt.Sprintf("this replica holds %d workspaces and none was named", len(all)),
			Action: "Pass --workspace with one of:\n" + workspaceList(all),
		}
	}
}

func workspaceList(all []local.WorkspaceRef) string {
	var b strings.Builder
	for i, w := range all {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "  %s  %s", w.ID.Short(), w.Name)
	}
	return b.String()
}

// requireStopped refuses to mint into a replica that is running. See the file
// comment for what it is protecting and how far the check reaches.
func requireStopped(tgt *target) error {
	path := filepath.Join(tgt.DataDir, endpointFile)
	addr, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	name := tgt.Replica
	if name == "" {
		name = tgt.AppID
	}
	return &usageError{
		Cause: fmt.Sprintf("replica %s is running — its inspector answers on %s",
			name, strings.TrimSpace(string(addr))),
		Action: "Stop it and run this again. A running replica owns that database and " +
			"holds the endpoint this invitation would advertise, so minting beside it " +
			"would offer an address that stops answering.\n" +
			"An application mints its own invitations with ws.Invite (DESIGN.md §4.5).",
	}
}

// ── the report ──────────────────────────────────────────────────────────────

// reportInvite prints the findings and returns the exit code.
//
// The URL is on a line of its own, last, and never inside the aligned block: it
// is several hundred characters and renderKV wraps, and an invitation broken
// across three indented lines is one a developer pastes wrong. `tail -1` is a
// supported way to get it.
func reportInvite(u *ui, rep inviteReport) int {
	inv := rep.Invite
	if u.asJSON {
		u.emit("invite", inviteJSON(rep))
		return exitOK
	}

	u.note("invite", nil,
		"invite "+inv.ID.String(),
		inv.Role.String(),
		"workspace "+rep.Workspace.ID.Short())

	rows := []kv{
		{"expires", fmt.Sprintf("in %s, at about %s", rep.Expires.Round(time.Second),
			rep.Now.Add(rep.Expires).Format(time.RFC3339))},
		{"redeems", redeemsLine(inv)},
		{"address", addressLine(inv)},
		{"grants", grantsLine(inv)},
	}
	if rep.Workspace.Name != "" {
		rows = append([]kv{{"workspace", fmt.Sprintf("%s · %q", rep.Workspace.ID.Short(), rep.Workspace.Name)}}, rows...)
	}
	fmt.Fprint(u.out, renderKV(rows))

	// stderr, so a script capturing stdout gets the URL and a human still gets
	// the warning (DESIGN.md §17).
	u.advise(advice{
		Cause: inviteBearerWarning,
		Action: "Treat it like a password, and send the whole line including everything " +
			"after the '#' — that fragment is the secret half, and without it the " +
			"invitation cannot be redeemed.",
	})
	fmt.Fprintln(u.out, inv.URL())
	return exitOK
}

func inviteJSON(rep inviteReport) map[string]any {
	inv := rep.Invite
	out := map[string]any{
		"id":         inv.ID.String(),
		"url":        inv.URL(),
		"role":       inv.Role.String(),
		"workspace":  rep.Workspace.ID.String(),
		"expires_in": rep.Expires.Round(time.Second).String(),
		"expires":    rep.Now.Add(rep.Expires).UTC().Format(time.RFC3339),
		"max_uses":   inv.MaxUses,
		// The two facts a caller must not have to infer, spelled the way
		// `allons pair` spells them.
		"bearer": true,
		// Whether a joining device can reach this one from the invitation alone.
		"addressed": inv.Ticket != "",
		"minted_at": rep.Now.UTC().Format(time.RFC3339),
	}
	if rep.Workspace.Name != "" {
		out["workspace_name"] = rep.Workspace.Name
	}
	return out
}

func redeemsLine(inv auth.Invite) string {
	if inv.MaxUses == 0 {
		return "unlimited — DESIGN.md §9.5 makes single use unenforceable without an " +
			"online authority, so a cap is advisory and zero is the honest default"
	}
	return fmt.Sprintf("at most %d, and advisory: peers refuse enrollments beyond it once "+
		"they have observed that many, which converges but does not prevent a concurrent "+
		"overuse across a partition (DESIGN.md §9.5)", inv.MaxUses)
}

func addressLine(inv auth.Invite) string {
	if inv.Ticket == "" {
		return "none — this build has no native transport, so the invitation carries no way " +
			"to reach this device. Give the joining device an address another way, or " +
			"rebuild with -tags iroh (docs/gate-b.md)."
	}
	return "carried — the joining device dials this one from the invitation alone " +
		"(DESIGN.md §4.5)"
}

// grantsLine says what redeeming confers, every time, because it is the one
// thing a reader is most likely to assume wrongly about a link they are about to
// paste into a chat window.
func grantsLine(inv auth.Invite) string {
	switch {
	case inv.Role.AtLeast(auth.RoleAdmin):
		return inv.Role.String() + " — membership operations included, so whoever redeems " +
			"this can invite and revoke others"
	case inv.Role == auth.RoleEditor:
		return "editor — every domain operation, past history included; no membership changes"
	default:
		return "reader — a full replica of the whole history, which authors nothing"
	}
}
