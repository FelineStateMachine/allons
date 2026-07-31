package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
)

// `allons join <invitation>` redeems an invitation into a replica on this
// machine (DESIGN.md §3.1, §9.5). It is the command-line half of
// [local.App.JoinWorkspace], and the other end of `allons invite`.
//
// # Why this one may apply an operation when `allons pair` may not
//
// cmd/allons/pair.go's rule is that this binary has never seen the
// application's generated `local.Schema`, so it has no application reducers and
// cannot apply an application operation. cmd/allons/invite.go relied on that to
// say redeeming did not belong here either. It was half right, and the half it
// missed is what makes this command possible: an enrollment is *framework*
// vocabulary, and the framework's own seven reducers are registered in every
// build regardless of what an application declared (local/schema.go,
// reducerRegistry). `auth.enroll` therefore reduces here exactly as it does in
// the application, and it is stamped with this binary's schema version 0 without
// consequence, because every framework reducer declares frameworkSchemaAny as
// the version it can read (local/auth_reduce.go).
//
// What this command still cannot do is *obtain* a workspace, and neither can the
// application — see [local.ErrNoSnapshotJoin] and local/join.go. The refusal is
// this command's most likely output, which is why it is rendered as carefully as
// the success.
//
// # It refuses to redeem while the replica is running
//
// The same rule and the same check as `allons invite`, for the stronger of that
// command's two reasons: a running replica owns the database this would author
// an operation into. See requireStopped.

func cmdJoin(e *env, args []string) int {
	c := newFlags(e, "join")
	c.targeting()
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	if c.NArg() != 1 {
		return u.failWith(&usageError{
			Cause: fmt.Sprintf("allons join takes exactly one argument, the invitation, "+
				"and %d were given", c.NArg()),
			Action: "Paste the whole line `allons invite` printed, including everything after " +
				"the '#'.\n" +
				"Quote it: a shell reads '#' as the start of a comment and would hand over " +
				"the public half alone.",
		}, exitUsage)
	}
	// The workspace is not a choice here. Ignoring the flag would be worse than
	// refusing it: an operator who passed it would believe it had an effect.
	if c.target.workspace != "" {
		return u.failWith(&usageError{
			Cause:  "the invitation names the workspace it is for, so --workspace cannot select one",
			Action: "Drop --workspace. Use --replica or --data-dir to choose which replica redeems it.",
		}, exitUsage)
	}

	inv, err := auth.ParseInvite(c.Arg(0))
	if err != nil {
		return u.failWith(&usageError{
			Cause: "that is not a redeemable invitation: " + err.Error(),
			Action: "Paste the whole line `allons invite` printed. If it was sent through a chat " +
				"client, check that nothing after the '#' was dropped — that fragment is the " +
				"secret half, and without it the invitation cannot be redeemed.",
		}, exitUsage)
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

	rep, err := redeemInvite(tgt, inv)
	if err != nil {
		return reportJoinFailure(u, inv, err)
	}
	return reportJoin(u, rep)
}

// ── redeeming ───────────────────────────────────────────────────────────────

// joinReport is everything the command found out, gathered before anything is
// printed so the human and `--json` renderings are two views of one answer
// rather than two code paths (DESIGN.md §17.2).
type joinReport struct {
	Invite auth.Invite
	// Workspace is the workspace joined, as the replica now lists it.
	Workspace local.WorkspaceRef
	// Role is what this replica holds after redeeming.
	Role auth.Role
	// AlreadyMember records that the invitation was not spent, because this
	// replica already held a capability. Joining twice is not an error and it is
	// not a second redemption either (DESIGN.md §9.5's advisory cap).
	AlreadyMember bool
	// Replica is the key that is now a member, which is the value an admin
	// checks against `allons inspect members` on the other device.
	Replica string
}

// redeemInvite opens the replica, joins, and closes. It is separate from
// printing so the tests can assert on the outcome rather than on the layout.
func redeemInvite(tgt *target, inv auth.Invite) (joinReport, error) {
	ctx := context.Background()

	app, err := local.Open(ctx, local.Config{
		AppID:   tgt.AppID,
		DataDir: tgt.DataDir,
		// CustomBootstrap creates nothing, for the reason `allons invite` gives:
		// AutoWorkspace would create a workspace named "Personal" in a data
		// directory that has none, so a mistyped --data-dir would leave one
		// behind instead of saying it found nothing to join.
		Bootstrap: local.CustomBootstrap("/"),
		// Nothing here replicates. JoinWorkspace dials nothing by design
		// (local/join.go), so an endpoint would be bound for no reason.
		Sync: local.SyncConfig{Autostart: local.AutostartOff},
		// The framework logs one line per migration and per workspace open, and
		// this command's contract is one status line (DESIGN.md §17.2).
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return joinReport{}, err
	}
	defer func() { _ = app.Close(context.WithoutCancel(ctx)) }()

	// Read before, so that "you were already a member" is a fact this command
	// observed rather than one inferred from JoinWorkspace's silence. A
	// workspace this replica does not hold is not an error here — that is the
	// answer JoinWorkspace is about to render.
	_, before, err := heldRole(ctx, app, local.WorkspaceID(inv.Workspace), replicaKeyOf(app))
	if err != nil {
		return joinReport{}, err
	}

	ws, err := app.JoinWorkspace(ctx, inv)
	if err != nil {
		return joinReport{}, err
	}
	me, err := replicaKeyOf(app)(ws.ID())
	if err != nil {
		return joinReport{}, err
	}
	role, held, err := heldRole(ctx, app, ws.ID(), replicaKeyOf(app))
	if err != nil {
		return joinReport{}, err
	}
	if !held {
		// JoinWorkspace returning no error means this replica is a member, so
		// this is unreachable — and if it ever is reached, saying so beats
		// printing "joined" for a replica that holds nothing.
		return joinReport{}, fmt.Errorf(
			"allons: joined workspace %s and this replica holds no capability in it",
			ws.ID().Short())
	}

	rep := joinReport{
		Invite:        inv,
		Role:          role,
		AlreadyMember: before,
		Replica:       me.String(),
		Workspace:     local.WorkspaceRef{ID: ws.ID()},
	}
	for _, ref := range app.Workspaces() {
		if ref.ID == ws.ID() {
			rep.Workspace = ref
		}
	}
	return rep, nil
}

// heldRole is the role this replica holds in a workspace, and whether it holds
// one at all. The bool is not derivable from the role: reader is zero.
func heldRole(ctx context.Context, app *local.App, id local.WorkspaceID,
	keyOf func(local.WorkspaceID) (local.ReplicaID, error)) (auth.Role, bool, error) {

	ws, err := app.OpenWorkspace(ctx, id)
	if errors.Is(err, local.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	me, err := keyOf(id)
	if err != nil {
		return 0, false, err
	}
	members, err := ws.Members(ctx)
	if err != nil {
		return 0, false, err
	}
	for _, m := range members {
		if local.ReplicaID(m.ReplicaID) == me {
			return m.Role, true, nil
		}
	}
	return 0, false, nil
}

// replicaKeyOf reads this device's operation-signing key for one workspace, from
// the key file that defines it.
//
// # Why not the database
//
// `local_identity.replica_id` looks like the answer and is not. The row is
// written once, at first open, with `ON CONFLICT DO NOTHING`
// (local/workspace_impl.go), so a workspace directory that was *copied* from
// another device keeps that device's key in the column while the replica key
// beside it is regenerated. Nothing in the framework reads the column, so the
// staleness is inert there — and a copied directory is exactly the state this
// command operates on, so reading it here would report the wrong device and
// decide "already a member" against somebody else's row.
//
// # Why not an accessor
//
// `local.Workspace` exposes none, and adding one belongs to whoever owns
// local/workspace.go. The file format is documented (local/keys.go): a 32-byte
// ed25519 seed, from which the public half is deterministic.
func replicaKeyOf(app *local.App) func(local.WorkspaceID) (local.ReplicaID, error) {
	return func(id local.WorkspaceID) (local.ReplicaID, error) {
		var out local.ReplicaID
		path := filepath.Join(app.DataDir(), "workspaces", id.String(), "keys", "replica.key")
		seed, err := os.ReadFile(path)
		if err != nil {
			return out, fmt.Errorf("allons: read this replica's key for workspace %s: %w",
				id.Short(), err)
		}
		if len(seed) != ed25519.SeedSize {
			return out, fmt.Errorf("allons: %s is %d bytes and a replica key is %d",
				path, len(seed), ed25519.SeedSize)
		}
		copy(out[:], ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
		return out, nil
	}
}

// ── the report ──────────────────────────────────────────────────────────────

func reportJoin(u *ui, rep joinReport) int {
	if u.asJSON {
		u.emit("joined", map[string]any{
			"invite":         rep.Invite.ID.String(),
			"workspace":      rep.Workspace.ID.String(),
			"role":           rep.Role.String(),
			"replica":        rep.Replica,
			"already_member": rep.AlreadyMember,
			// The fact an operator must not have to infer, and the one this
			// command is most likely to be blamed for.
			"replicating": false,
		})
		return exitOK
	}

	verb := "joined"
	if rep.AlreadyMember {
		verb = "already a member"
	}
	u.note("joined", nil,
		verb,
		rep.Role.String(),
		"workspace "+rep.Workspace.ID.Short())

	rows := []kv{
		{"invite", rep.Invite.ID.String()},
		{"replica", rep.Replica},
	}
	if rep.Workspace.Name != "" {
		rows = append([]kv{{"workspace", fmt.Sprintf("%s · %q",
			rep.Workspace.ID.Short(), rep.Workspace.Name)}}, rows...)
	}
	if rep.AlreadyMember {
		rows = append(rows, kv{"redeemed", "no — this replica already held a capability, and a " +
			"second redemption would spend another of the invitation's advisory uses " +
			"(DESIGN.md §9.5)"})
	}
	rows = append(rows, kv{"replicating", notReplicatingLine(rep.Invite)})
	fmt.Fprint(u.out, renderKV(rows))

	// stderr, so a script capturing stdout gets the result and a human still
	// gets the part that decides whether this was useful.
	u.advise(advice{
		Cause: "this replica is a member in its own log, and no peer knows it yet",
		Action: "The enrollment is an operation, so it reaches the other devices the way every " +
			"operation does — and nothing in this build delivers it to a device that has not " +
			"already admitted this one.\n" +
			"Until DESIGN.md §18 phase 4's snapshot-first join lands, hand the enrollment over " +
			"the way the other device's admin would: `allons inspect ops` on this replica, and " +
			"a grant from theirs.",
	})
	return exitOK
}

// reportJoinFailure renders the refusal, and treats the one that names a
// milestone differently from the ones that name the invitation.
//
// Both exit 1 — "the command ran; the answer is no" (exit.go) — because neither
// is a malformed invocation. What differs is the action, and DESIGN.md §14.1's
// rule that "cannot" and "refused" must never render the same is what makes it
// worth two branches.
func reportJoinFailure(u *ui, inv auth.Invite, err error) int {
	if errors.Is(err, local.ErrNoSnapshotJoin) {
		return u.failWith(&usageError{
			Cause: fmt.Sprintf("this replica does not hold workspace %s, and nothing in this "+
				"build can fetch it", inv.Workspace.Short()),
			Action: "An invitation confers the right to join a workspace; it does not carry the " +
				"workspace. Obtaining one needs DESIGN.md §18 phase 4's snapshot-first join, " +
				"which is not in this build.\n" +
				"Point --replica or --data-dir at a replica that already holds it, and this " +
				"command will redeem the invitation into it.",
		}, exitFailed)
	}
	return u.failWith(err, exitFailed)
}

// notReplicatingLine says, every time, what did not happen — because a command
// that printed "joined" and left a device that never syncs would be the most
// expensive silence this CLI could keep.
func notReplicatingLine(inv auth.Invite) string {
	if inv.Ticket == "" {
		return "no — the invitation carries no address (it was minted by a build with no " +
			"native transport), and joining adds no peer"
	}
	return "no — the invitation carries an address and joining deliberately does not dial it: " +
		"an enrolled device presents an invitation where its peer expects a certificate, which " +
		"earns it a durable block (see local/join.go)"
}
