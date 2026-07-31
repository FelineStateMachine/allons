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
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
)

// `allons join` is asserted through what it changes, not through what it prints:
// after a successful run the replica's `members` table has a row for its own
// key, and after a refused one nothing was authored. The prose is checked only
// where it is the point — the milestone the refusal names, and the sentence that
// says the device is not replicating.

// joinableReplica builds a data directory that holds a workspace founded by
// *another* device, which is the one state `allons join` can complete from, and
// returns it with an invitation to that workspace.
//
// It is the copy-the-directory harness, and naming that is the point: obtaining
// the workspace is exactly what DESIGN.md §18 phase 4's snapshot-first join would
// do and what nothing in this build does. See local/join.go.
func joinableReplica(t *testing.T) (dir, url string) {
	t.Helper()
	ctx := context.Background()

	src := t.TempDir()
	issuer, err := local.Open(ctx, local.Config{
		AppID:   "dev.example.test",
		DataDir: src,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sync:    local.SyncConfig{Autostart: local.AutostartOff},
	})
	if err != nil {
		t.Fatalf("create the issuing replica: %v", err)
	}
	ws, ok := issuer.Active()
	if !ok {
		t.Fatal("AutoWorkspace is the default bootstrap")
	}
	id := ws.ID()
	inv, err := ws.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}
	if err := issuer.Close(ctx); err != nil {
		t.Fatalf("close the issuing replica: %v", err)
	}

	dir = t.TempDir()
	copyTree(t, src, dir)
	// Deleting the keys is what makes the copy a second *device* rather than a
	// second window onto the first: reopening regenerates all three, so the two
	// agree about the workspace and disagree about every identity in it.
	for _, key := range []string{
		filepath.Join(dir, "keys", "user.key"),
		filepath.Join(dir, "keys", "endpoint.key"),
		filepath.Join(dir, "workspaces", id.String(), "keys", "replica.key"),
	} {
		if err := os.Remove(key); err != nil {
			t.Fatalf("remove %s so the copy gets its own: %v", key, err)
		}
	}

	// A new key on a copied database inherits the other device's sequence
	// counter, which would leave a permanent hole at sequence 1 that
	// anti-entropy re-requests forever (local/emit.go).
	joiner, err := local.Open(ctx, local.Config{
		AppID:     "dev.example.test",
		DataDir:   dir,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Bootstrap: local.CustomBootstrap("/"),
		Sync:      local.SyncConfig{Autostart: local.AutostartOff},
	})
	if err != nil {
		t.Fatalf("open the copy: %v", err)
	}
	copied, err := joiner.OpenWorkspace(ctx, id)
	if err != nil {
		t.Fatalf("open the copied workspace: %v", err)
	}
	if err := copied.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Exec(`DELETE FROM replica_seq WHERE workspace_id = ?`, id)
		return err
	}); err != nil {
		t.Fatalf("reset the copied sequence counter: %v", err)
	}
	if err := joiner.Close(ctx); err != nil {
		t.Fatalf("close the copy: %v", err)
	}
	return dir, inv.URL()
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.Walk(from, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", from, to, err)
	}
}

// openReplica reopens a data directory the way the command does, for assertions
// about what it left behind.
func openReplica(t *testing.T, dir string) *local.App {
	t.Helper()
	app, err := local.Open(context.Background(), local.Config{
		AppID:     "dev.example.test",
		DataDir:   dir,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Bootstrap: local.CustomBootstrap("/"),
		Sync:      local.SyncConfig{Autostart: local.AutostartOff},
	})
	if err != nil {
		t.Fatalf("reopen the replica: %v", err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return app
}

// countKind is how many operations of a kind the workspace's log holds.
func countKind(t *testing.T, ws *local.Workspace, kind string) int {
	t.Helper()
	var n int
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM ops WHERE workspace_id = ? AND kind = ?`,
		ws.ID(), kind).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", kind, err)
	}
	return n
}

// The headline: a stopped replica that holds the workspace becomes a member.
func TestJoinMakesAStoppedReplicaAMember(t *testing.T) {
	t.Parallel()
	dir, url := joinableReplica(t)

	res := cli(t, t.TempDir(), "join", url, "--app", "dev.example.test", "--data-dir", dir)
	if res.Code != exitOK {
		t.Fatalf("allons join exited %d\nstdout:\n%s\nstderr:\n%s", res.Code, res.Out, res.Err)
	}
	if !strings.Contains(res.Out, "joined") || !strings.Contains(res.Out, "editor") {
		t.Errorf("the status line does not say what happened:\n%s", res.Out)
	}

	// The claim, checked against the log rather than against the sentence.
	app := openReplica(t, dir)
	inv, err := auth.ParseInvite(url)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := app.OpenWorkspace(context.Background(), local.WorkspaceID(inv.Workspace))
	if err != nil {
		t.Fatalf("the joined workspace does not open: %v", err)
	}
	if n := countKind(t, ws, local.KindAuthEnroll); n != 1 {
		t.Fatalf("%d auth.enroll operations in the log, want 1", n)
	}
	members, err := ws.Members(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, m := range members {
		if m.Role == auth.RoleEditor {
			found = true
		}
	}
	if !found {
		t.Fatalf("no member holds the editor the invitation confers: %+v", members)
	}

	// And the thing an operator must not have to infer.
	if !strings.Contains(flatten(res.Out), "replicating") {
		t.Errorf("the report does not say whether the device is replicating:\n%s", res.Out)
	}
	if !strings.Contains(flatten(res.Err), "no peer knows it yet") {
		t.Errorf("stderr does not say the enrollment has reached nobody:\n%s", res.Err)
	}
}

// Joining twice is not destructive and does not spend the invitation again.
func TestJoinTwiceIsNotDestructive(t *testing.T) {
	t.Parallel()
	dir, url := joinableReplica(t)
	args := []string{"join", url, "--app", "dev.example.test", "--data-dir", dir}

	if res := cli(t, t.TempDir(), args...); res.Code != exitOK {
		t.Fatalf("the first join exited %d\n%s", res.Code, res.Err)
	}
	second := cli(t, t.TempDir(), args...)
	if second.Code != exitOK {
		t.Fatalf("the second join exited %d, want 0 — joining twice is not an error\n%s",
			second.Code, second.Err)
	}
	if !strings.Contains(second.Out, "already a member") {
		t.Errorf("the second join does not say it changed nothing:\n%s", second.Out)
	}

	app := openReplica(t, dir)
	inv, err := auth.ParseInvite(url)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := app.OpenWorkspace(context.Background(), local.WorkspaceID(inv.Workspace))
	if err != nil {
		t.Fatal(err)
	}
	if n := countKind(t, ws, local.KindAuthEnroll); n != 1 {
		t.Fatalf("%d auth.enroll operations after joining twice, want 1", n)
	}
}

// The refusal that this milestone is mostly about, and the milestone it names.
func TestJoinRefusesAWorkspaceTheReplicaDoesNotHold(t *testing.T) {
	t.Parallel()
	_, url := joinableReplica(t)
	// A replica with a workspace of its own, and not the invitation's.
	other := replicaDir(t)

	res := cli(t, t.TempDir(), "join", url, "--app", "dev.example.test", "--data-dir", other)
	if res.Code != exitFailed {
		t.Fatalf("joining a workspace this replica does not hold exited %d, want %d\n%s",
			res.Code, exitFailed, res.Err)
	}
	flat := flatten(res.Err)
	if !strings.Contains(flat, "§18 phase 4") || !strings.Contains(flat, "snapshot-first join") {
		t.Errorf("the refusal does not name the milestone that would fix it:\n%s", res.Err)
	}
	if !strings.Contains(flat, "does not hold workspace") {
		t.Errorf("the refusal does not name what is missing:\n%s", res.Err)
	}

	// Nothing was created for the workspace it refused to join.
	inv, err := auth.ParseInvite(url)
	if err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(other, "workspaces", local.WorkspaceID(inv.Workspace).String())
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Fatalf("the refused join left %s on disk (stat err %v)", created, err)
	}
}

// A paste that is not an invitation is a usage error, before any replica is
// opened.
func TestJoinRefusesAMalformedInvitation(t *testing.T) {
	t.Parallel()
	dir, _ := joinableReplica(t)

	res := cli(t, t.TempDir(), "join", "allons-invite:v1:notbase32!!", "--app", "dev.example.test",
		"--data-dir", dir)
	if res.Code != exitUsage {
		t.Fatalf("a malformed invitation exited %d, want %d\n%s", res.Code, exitUsage, res.Err)
	}
	if !strings.Contains(res.Err, "not a redeemable invitation") {
		t.Errorf("the refusal does not say what is wrong:\n%s", res.Err)
	}
}

// The public half of an invitation is the form to show a third party. It parses,
// so this reaches the framework, and the framework refuses it by name.
func TestJoinRefusesTheInvitationsPublicHalf(t *testing.T) {
	t.Parallel()
	dir, url := joinableReplica(t)
	public := strings.Split(url, "#")[0]

	res := cli(t, t.TempDir(), "join", public, "--app", "dev.example.test", "--data-dir", dir)
	if res.Code != exitFailed {
		t.Fatalf("the public half exited %d, want %d\n%s", res.Code, exitFailed, res.Err)
	}
	if !strings.Contains(res.Err, "'#'") {
		t.Errorf("the refusal does not name the missing part of the URL:\n%s", res.Err)
	}

	app := openReplica(t, dir)
	for _, ref := range app.Workspaces() {
		ws, err := app.OpenWorkspace(context.Background(), ref.ID)
		if err != nil {
			t.Fatal(err)
		}
		if n := countKind(t, ws, local.KindAuthEnroll); n != 0 {
			t.Fatalf("%d enrollments were authored for an invitation that cannot redeem", n)
		}
	}
}

// A running replica owns the database this would author an operation into.
func TestJoinRefusesWhileTheReplicaIsRunning(t *testing.T) {
	t.Parallel()
	dir, url := joinableReplica(t)
	if err := os.WriteFile(filepath.Join(dir, endpointFile),
		[]byte("http://127.0.0.1:34117\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := cli(t, t.TempDir(), "join", url, "--app", "dev.example.test", "--data-dir", dir)
	if res.Code != exitFailed {
		t.Fatalf("joining beside a running replica exited %d, want %d", res.Code, exitFailed)
	}
	if !strings.Contains(res.Err, "is running") || !strings.Contains(res.Err, "Stop it") {
		t.Errorf("the refusal does not say what to do:\n%s", res.Err)
	}
}

// --workspace is refused rather than ignored: the invitation names the
// workspace, and an operator who passed the flag would believe it had an effect.
func TestJoinRefusesAWorkspaceOverride(t *testing.T) {
	t.Parallel()
	dir, url := joinableReplica(t)

	res := cli(t, t.TempDir(), "join", url, "--app", "dev.example.test",
		"--data-dir", dir, "--workspace", "Personal")
	if res.Code != exitUsage {
		t.Fatalf("--workspace exited %d, want %d\n%s", res.Code, exitUsage, res.Err)
	}
	if !strings.Contains(res.Err, "cannot select one") {
		t.Errorf("the refusal does not say why:\n%s", res.Err)
	}
}

// --json is what an editor integration reads, so the keys are asserted rather
// than the layout.
func TestJoinJSONSaysItIsNotReplicating(t *testing.T) {
	t.Parallel()
	dir, url := joinableReplica(t)

	res := cli(t, t.TempDir(), "join", url, "--app", "dev.example.test",
		"--data-dir", dir, "--json")
	if res.Code != exitOK {
		t.Fatalf("allons join --json exited %d\n%s", res.Code, res.Err)
	}
	var got map[string]any
	for _, line := range strings.Split(strings.TrimSpace(res.Out), "\n") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("stdout line is not JSON: %v\n%s", err, line)
		}
		if obj["event"] == "joined" {
			got = obj
		}
	}
	if got == nil {
		t.Fatalf("no joined event on stdout:\n%s", res.Out)
	}
	if got["role"] != "editor" {
		t.Errorf("role = %v, want editor", got["role"])
	}
	if got["replicating"] != false {
		t.Error("the JSON does not say the device is not replicating, which is the fact " +
			"an integration would otherwise have to infer")
	}
	if got["already_member"] != false {
		t.Errorf("already_member = %v on a first join", got["already_member"])
	}
}

// The report says why the device is not replicating, and the reason differs by
// build: a default build's invitation carries no address, an `-tags iroh` one
// does and joining still declines to dial it.
//
// Asserted in one test rather than two files because the *outcome* is the same
// under both tags — no peer — and only the sentence differs.
func TestJoinExplainsWhyItIsNotReplicating(t *testing.T) {
	t.Parallel()
	dir, url := joinableReplica(t)
	inv, err := auth.ParseInvite(url)
	if err != nil {
		t.Fatal(err)
	}

	res := cli(t, t.TempDir(), "join", url, "--app", "dev.example.test", "--data-dir", dir)
	if res.Code != exitOK {
		t.Fatalf("allons join exited %d\n%s", res.Code, res.Err)
	}
	flat := flatten(res.Out)
	if inv.Ticket == "" {
		if !strings.Contains(flat, "carries no address") {
			t.Errorf("a build with no native transport should say the invitation has no "+
				"address:\n%s", res.Out)
		}
		return
	}
	if !strings.Contains(flat, "deliberately does not dial it") {
		t.Errorf("an invitation carrying an address should say the dial was declined and "+
			"why:\n%s", res.Out)
	}
}

// The verb is in the command list, so `allons help` names it.
func TestJoinIsListed(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "help")
	if res.Code != exitOK {
		t.Fatalf("allons help exited %d", res.Code)
	}
	if !strings.Contains(res.Out, "join") {
		t.Errorf("the command list does not name join:\n%s", res.Out)
	}
}
