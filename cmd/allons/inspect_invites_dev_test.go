//go:build dev || allons_dev

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
)

// `allons inspect invites`, against a running replica that has actually minted
// one.
//
// This verb was a stub whose message — "roles and invitations at v0.2.0" — became
// false the moment §9 landed. A refusal that names a milestone which has already
// shipped is worse than an unimplemented command: it tells the reader the CLI is
// broken rather than that the feature is not here, and they go looking for a typo
// they did not make.
//
// What is asserted is that the command reports the *offer* and its *limits*, not
// that it renders particular words. The caveats are the exception, and they are
// asserted by substance rather than by wording: somebody reading this list is
// about to paste a bearer credential into a chat window, and the three things
// that could bite them there — the invitation does not replicate, it does not
// hand over the workspace, and its cap is advisory — have to be on the screen.

func TestInspectInvitesListsTheOfferAndItsCaveats(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	ctx := context.Background()

	ws, ok := f.app.Active()
	if !ok {
		t.Fatal("the replica has no active workspace")
	}
	inv, err := ws.Invite(ctx, auth.InviteOptions{
		Role: auth.RoleEditor, Expires: time.Hour, MaxUses: 1, Label: "spare laptop",
	})
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}

	res := cli(t, f.Dir, "inspect", "invites")
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	out := res.Out
	for _, want := range []string{
		inv.ID.String()[:8], // §14.2's short identifier
		"editor",            // what it confers
		"spare laptop",      // the local label
		"advisory",          // the cap, and that it is not enforced
		"members",           // who is already in
		"owner",             // the founder
	} {
		if !strings.Contains(out, want) {
			t.Errorf("`inspect invites` does not report %q:\n%s", want, out)
		}
	}

	// The three caveats go to stderr as notes, beside the list rather than in a
	// document the reader is not looking at.
	notes := strings.ToLower(res.Err)
	for _, want := range []string{"does not replicate", "joinworkspace", "advisory"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the caveat %q is not printed:\n%s", want, res.Err)
		}
	}

	// The secret half of the invitation exists once, in the value Invite
	// returned. A diagnostics command that printed it would make a pasted
	// terminal transcript a credential.
	secret := inv.URL()
	if i := strings.IndexByte(secret, '#'); i >= 0 {
		secret = secret[i+1:]
	}
	if len(secret) < 16 {
		t.Fatalf("the invitation URL carries no secret fragment to check for: %q", inv.URL())
	}
	if strings.Contains(res.Out, secret) || strings.Contains(res.Err, secret) {
		t.Error("`inspect invites` printed the invitation's secret half")
	}
}

// The --json form carries the panels whole, because a machine has no reason to
// be handed a re-shaped copy of what the inspector already serves.
func TestInspectInvitesJSONCarriesThePanels(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	ws, _ := f.app.Active()
	if _, err := ws.Invite(context.Background(), auth.InviteOptions{
		Role: auth.RoleReader, Expires: time.Hour,
	}); err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}

	res := cli(t, f.Dir, "inspect", "invites", "--json")
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	obj := firstJSON(t, res.Out)
	invites, ok := obj["invites"].(map[string]any)
	if !ok {
		t.Fatalf("no invites panel in the JSON: %v", obj)
	}
	if n, _ := invites["total"].(float64); n != 1 {
		t.Errorf("total = %v, want the one invitation that was minted", invites["total"])
	}
	// The field a UI would key on before rendering §9.5's "any peer can verify".
	if replicates, present := invites["replicates"].(bool); !present || replicates {
		t.Errorf("replicates = %v, and `invites` does not replicate at v0.2.0", invites["replicates"])
	}
	if _, ok := obj["members"]; !ok {
		t.Error("the JSON carries invitations without the membership they produce")
	}
}

// A replica with nothing to show still answers, and says which of the two zeroes
// this is: "this device holds none" rather than "there are none".
func TestInspectInvitesOnAReplicaWithNoInvitation(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)

	res := cli(t, f.Dir, "inspect", "invites")
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	if !strings.Contains(res.Out, "this device") {
		t.Errorf("an empty list does not say whose emptiness it is:\n%s", res.Out)
	}
	if !strings.Contains(res.Out, "owner") {
		t.Errorf("the members list is missing, so an empty invitations list reads as an "+
			"empty workspace:\n%s", res.Out)
	}
}
