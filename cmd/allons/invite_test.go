package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
)

// `allons invite` is asserted through what it produces, not through what it
// prints: the URL on the last line of stdout is parsed back with auth.ParseInvite
// and checked, because a command that mints a capability has to be judged on the
// capability. The prose around it is checked only where it is the point — the
// bearer warning, and the sentence a running replica gets.

// replicaDir builds a data directory holding one founded workspace, the way a
// dev replica's directory looks after the application has run once.
//
// It opens a real local.App with an empty schema, which is what the command does
// too: an invitation is not an operation, so minting one needs no reducer (see
// invite.go).
func replicaDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	app, err := local.Open(context.Background(), local.Config{
		AppID:   "dev.example.test",
		DataDir: dir,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sync:    local.SyncConfig{Autostart: local.AutostartOff},
	})
	if err != nil {
		t.Fatalf("create a replica to mint from: %v", err)
	}
	if _, ok := app.Active(); !ok {
		t.Fatal("AutoWorkspace is the default bootstrap")
	}
	if err := app.Close(context.Background()); err != nil {
		t.Fatalf("close the replica: %v", err)
	}
	return dir
}

// inviteURL is the last line of stdout, which is where the command puts the
// invitation so that `tail -1` is a supported way to get it.
func inviteURL(t *testing.T, out string) string {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, auth.Scheme+":"+auth.Version+":") {
		t.Fatalf("the last line of stdout is not an invitation:\n%s", out)
	}
	return last
}

func TestInviteMintsSomethingThatParsesBack(t *testing.T) {
	t.Parallel()
	dir := replicaDir(t)

	res := cli(t, t.TempDir(), "invite", "--app", "dev.example.test", "--data-dir", dir,
		"--role", "editor", "--expires", "1h", "--max-uses", "2", "--label", "Dana's laptop")
	if res.Code != exitOK {
		t.Fatalf("allons invite exited %d\nstdout:\n%s\nstderr:\n%s", res.Code, res.Out, res.Err)
	}

	inv, err := auth.ParseInvite(inviteURL(t, res.Out))
	if err != nil {
		t.Fatalf("the URL it printed is not a valid invitation: %v", err)
	}
	if inv.Role != auth.RoleEditor {
		t.Errorf("the invitation confers %s, want editor", inv.Role)
	}
	if inv.MaxUses != 2 {
		t.Errorf("max_uses = %d, want 2", inv.MaxUses)
	}
	if len(inv.Priv) == 0 {
		t.Error("the URL carries no secret half, so nothing can redeem it")
	}
	if err := inv.Verify(); err != nil {
		t.Errorf("the invitation does not verify against its own issuer certificate: %v", err)
	}

	// The two things a reader must not have to infer, and the label, which is
	// local and must not appear in the token.
	if !strings.Contains(flatten(res.Err), "bearer capability") ||
		!strings.Contains(flatten(res.Err), "like a password") {
		t.Errorf("the bearer warning is missing from stderr:\n%s", res.Err)
	}
	if strings.Contains(strings.ToLower(inviteURL(t, res.Out)), "dana") {
		t.Error("the label travelled in the invitation; it is a note to oneself and is never signed")
	}

	// It was stored, so this replica can admit the enrollment that redeems it.
	// Reopened rather than inspected on disk, because "stored" means the row the
	// authorization path reads.
	app, err := local.Open(context.Background(), local.Config{
		AppID: "dev.example.test", DataDir: dir,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Bootstrap: local.CustomBootstrap("/"),
		Sync:      local.SyncConfig{Autostart: local.AutostartOff},
	})
	if err != nil {
		t.Fatalf("reopen the replica: %v", err)
	}
	defer func() { _ = app.Close(context.Background()) }()
	ws, ok := app.Active()
	if !ok {
		t.Fatal("the replica lost its workspace")
	}
	refs, err := ws.Invites(context.Background())
	if err != nil {
		t.Fatalf("list invitations: %v", err)
	}
	if len(refs) != 1 || refs[0].ID != inv.ID {
		t.Fatalf("the replica holds %d invitations, want the one just minted", len(refs))
	}
	if refs[0].Label != "Dana's laptop" {
		t.Errorf("label = %q, want the local note the command was given", refs[0].Label)
	}
}

// --json is what an editor integration reads, so the keys are asserted rather
// than the layout.
func TestInviteJSONCarriesTheURLAndTheCaveats(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "invite", "--app", "dev.example.test",
		"--data-dir", replicaDir(t), "--json")
	if res.Code != exitOK {
		t.Fatalf("allons invite --json exited %d\n%s", res.Code, res.Err)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Out)), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, res.Out)
	}
	if got["event"] != "invite" {
		t.Errorf("event = %v, want invite", got["event"])
	}
	if got["role"] != "reader" {
		t.Errorf("role = %v, want reader — DESIGN.md §9.5's default is the least it can confer", got["role"])
	}
	if got["bearer"] != true {
		t.Error("the JSON does not say the invitation is a bearer capability")
	}
	url, _ := got["url"].(string)
	if _, err := auth.ParseInvite(url); err != nil {
		t.Fatalf("the url field is not an invitation: %v", err)
	}
}

// A running replica owns its database and holds the endpoint the invitation
// would advertise. Exit 1: the command ran and the answer is no (exit.go).
func TestInviteRefusesWhileTheReplicaIsRunning(t *testing.T) {
	t.Parallel()
	dir := replicaDir(t)
	if err := os.WriteFile(filepath.Join(dir, endpointFile), []byte("http://127.0.0.1:34117\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := cli(t, t.TempDir(), "invite", "--app", "dev.example.test", "--data-dir", dir)
	if res.Code != exitFailed {
		t.Fatalf("minting beside a running replica exited %d, want %d", res.Code, exitFailed)
	}
	if !strings.Contains(res.Err, "is running") || !strings.Contains(res.Err, "Stop it") {
		t.Errorf("the refusal does not say what to do:\n%s", res.Err)
	}
	if strings.Contains(res.Out, auth.Scheme) {
		t.Error("it printed an invitation anyway")
	}
}

// A malformed invocation is exit 2 and mints nothing, which matters more here
// than elsewhere: a bearer capability handed out by a typo cannot be recalled.
func TestInviteRefusesAnUnknownRole(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "invite", "--app", "dev.example.test",
		"--data-dir", replicaDir(t), "--role", "raeder")
	if res.Code != exitUsage {
		t.Fatalf("an unknown role exited %d, want %d", res.Code, exitUsage)
	}
	if !strings.Contains(res.Err, "not a role") || !strings.Contains(res.Err, "reader") {
		t.Errorf("the refusal does not list the roles:\n%s", res.Err)
	}
	if strings.Contains(res.Out, auth.Scheme) {
		t.Error("it minted an invitation for a role it could not parse")
	}
}

// An empty data directory holds no workspace, and saying so beats creating one:
// a mistyped --data-dir must not leave a workspace behind.
func TestInviteSaysWhenThereIsNoWorkspace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	res := cli(t, t.TempDir(), "invite", "--app", "dev.example.test", "--data-dir", dir)
	if res.Code != exitUsage {
		t.Fatalf("an empty data directory exited %d, want %d", res.Code, exitUsage)
	}
	if !strings.Contains(res.Err, "holds no workspace") {
		t.Errorf("the refusal does not name the problem:\n%s", res.Err)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "workspaces")); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				t.Fatalf("it created workspace %s in a directory that had none", e.Name())
			}
		}
	}
}

// The verb is in the command list, so `allons help` names it rather than a
// developer discovering it from the source.
func TestInviteIsListed(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "help")
	if res.Code != exitOK {
		t.Fatalf("allons help exited %d", res.Code)
	}
	if !strings.Contains(res.Out, "invite") {
		t.Errorf("the command list does not name invite:\n%s", res.Out)
	}
}
