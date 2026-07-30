package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/pairing"
	"github.com/FelineStateMachine/allons/local/transport"
)

// These tests are about what `allons pair` *says*, because saying it is the whole
// job: the command performs no pairing (see pair.go for why it cannot), and the
// value it adds is a reader learning, before they act, that an offer admits its
// holder to everything and cannot be taken back.
//
// The claim that a redeemed offer actually pairs two replicas is asserted in
// local/sync/pair_iroh_test.go, over the real transport.

// offerFor mints an offer for one workspace, at a fixed instant so an expiry
// assertion is not a clock race.
func offerFor(t *testing.T, ws oplog.WorkspaceID, minted time.Time, life time.Duration) string {
	t.Helper()
	o, err := pairing.Mint(ws, transport.Ticket("allons-test:"+strings.Repeat("ab", 40)),
		pairing.Options{Name: "Personal", Lifetime: life, Now: func() time.Time { return minted }})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return o.Encode()
}

func liveOffer(t *testing.T, ws oplog.WorkspaceID) string {
	t.Helper()
	return offerFor(t, ws, time.Now(), pairing.DefaultLifetime)
}

var pairWorkspace = oplog.WorkspaceID{0x11, 0x22, 0x33, 0x44, 0x55}

func TestPairReportsWhatAnOfferGrants(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "pair", liveOffer(t, pairWorkspace))

	if res.Code != exitOK {
		t.Fatalf("a live offer exited %d, want %d", res.Code, exitOK)
	}
	if !strings.Contains(res.Out, pairWorkspace.Short()) {
		t.Errorf("the report does not name the workspace:\n%s", res.Out)
	}
	// The three sentences this command exists to print. Asserted by their
	// substance rather than verbatim, so rewording is allowed and removing the
	// point is not.
	for _, want := range []string{"read and write", "no membership record", "revoke"} {
		if !strings.Contains(flatten(res.Out), want) {
			t.Errorf("the report does not say %q:\n%s", want, res.Out)
		}
	}
	// The warning goes to stderr, so a script capturing stdout keeps the report
	// and a human still sees it.
	if !strings.Contains(res.Err, "bearer token") || !strings.Contains(res.Err, "like a password") {
		t.Errorf("the bearer-token warning is missing from stderr:\n%s", res.Err)
	}
}

// An expired offer is exit 1: the command ran, and the answer is no (exit.go).
func TestPairFailsOnAnExpiredOffer(t *testing.T) {
	t.Parallel()
	stale := offerFor(t, pairWorkspace, time.Now().Add(-48*time.Hour), pairing.DefaultLifetime)

	res := cli(t, t.TempDir(), "pair", stale)
	if res.Code != exitFailed {
		t.Fatalf("an expired offer exited %d, want %d", res.Code, exitFailed)
	}
	if !strings.Contains(res.Out, "EXPIRED") || !strings.Contains(res.Out, "expired ") {
		t.Errorf("the report does not say the offer expired:\n%s", res.Out)
	}
	// It still reports the rest. "This died yesterday, and here is what it was
	// for" is the useful answer; refusing to decode would only look like a typo.
	if !strings.Contains(res.Out, pairWorkspace.Short()) {
		t.Errorf("an expired offer was not described at all:\n%s", res.Out)
	}
}

// A string that is not an offer is also exit 1 rather than 2: the invocation was
// well-formed, and the argument was the answer.
func TestPairFailsOnAMalformedOffer(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{
		"not an offer at all",
		"allons-invite:v1:aabbcc",
		liveOffer(t, pairWorkspace)[:40],
	} {
		res := cli(t, t.TempDir(), "pair", arg)
		if res.Code != exitFailed {
			t.Errorf("%q exited %d, want %d", arg, res.Code, exitFailed)
		}
		if !strings.Contains(res.Err, "pairing offer") {
			t.Errorf("%q was refused without naming what was expected:\n%s", arg, res.Err)
		}
	}
}

func TestPairWithoutAnOfferIsAUsageError(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "pair")
	if res.Code != exitUsage {
		t.Fatalf("no argument exited %d, want %d", res.Code, exitUsage)
	}
	// It has to say where an offer comes from, because "this command cannot mint
	// one" is exactly the thing a reader will otherwise assume is a bug.
	if !strings.Contains(res.Err, "cannot mint or redeem") {
		t.Errorf("the usage error does not say the command cannot mint:\n%s", res.Err)
	}
}

func TestPairJSONCarriesStableKeys(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "pair", "--json", liveOffer(t, pairWorkspace))
	if res.Code != exitOK {
		t.Fatalf("exited %d:\n%s", res.Code, res.Out)
	}
	obj := firstJSON(t, res.Out)

	if obj["event"] != "pair" {
		t.Errorf("event: got %v, want pair", obj["event"])
	}
	for _, key := range []string{"ok", "valid", "expired", "offer", "grants", "recorded", "revocable", "local"} {
		if _, ok := obj[key]; !ok {
			t.Errorf("the JSON object has no %q key: %v", key, obj)
		}
	}
	// The two caveats an editor integration must be able to surface without
	// reading prose. They are false at v0.1.0 and a build that flips either one
	// has implemented v0.2.0's membership.
	if obj["recorded"] != false {
		t.Errorf("recorded: got %v, want false", obj["recorded"])
	}
	if obj["revocable"] != false {
		t.Errorf("revocable: got %v, want false", obj["revocable"])
	}
	if obj["grants"] != "editor" {
		t.Errorf("grants: got %v, want editor", obj["grants"])
	}
	offer, ok := obj["offer"].(map[string]any)
	if !ok {
		t.Fatalf("offer is not an object: %v", obj["offer"])
	}
	if offer["workspace"] != pairWorkspace.String() {
		t.Errorf("offer.workspace: got %v, want %s", offer["workspace"], pairWorkspace)
	}
	for _, key := range []string{"id", "fingerprint", "expires", "expires_in", "name"} {
		if _, ok := offer[key]; !ok {
			t.Errorf("offer has no %q key: %v", key, offer)
		}
	}
	// A malformed offer must produce the same shape, or an editor has to branch
	// on whether the parse succeeded before it can find out.
	bad := firstJSON(t, cli(t, t.TempDir(), "pair", "--json", "nonsense").Out)
	if bad["valid"] != false || bad["event"] != "pair" {
		t.Errorf("a malformed offer produced %v", bad)
	}
}

// The §17.1 targeting flags are load-bearing here: they select which replica the
// report compares the offer against, and "is this the workspace I am already in"
// is the question a reader has immediately after "what does this grant".
func TestPairComparesAgainstTheTargetedReplica(t *testing.T) {
	t.Parallel()
	proj := pairProject(t, `{"app_id":"dev.example.notes","data_dir":".allons/dev","replicas":["alice"]}`)
	mine := oplog.WorkspaceID{0xaa, 0xbb, 0xcc, 0xdd}
	makeWorkspaceDir(t, filepath.Join(proj, ".allons", "dev", "alice"), mine, "Personal")

	same := cli(t, proj, "pair", liveOffer(t, mine))
	if same.Code != exitOK {
		t.Fatalf("exited %d:\n%s%s", same.Code, same.Out, same.Err)
	}
	if !strings.Contains(same.Out, "already holds") {
		t.Errorf("an offer for this replica's own workspace was not recognised:\n%s", same.Out)
	}

	other := cli(t, proj, "pair", liveOffer(t, pairWorkspace))
	if !strings.Contains(other.Out, "different workspace") {
		t.Errorf("an offer for another workspace was not distinguished:\n%s", other.Out)
	}
	// Naming both is what makes the line actionable (DESIGN.md §14.6).
	if !strings.Contains(other.Out, mine.Short()) || !strings.Contains(other.Out, pairWorkspace.Short()) {
		t.Errorf("the comparison names only one of the two workspaces:\n%s", other.Out)
	}
}

// Two replicas and no `--replica` is ambiguous, and §17.1 forbids guessing. The
// report must still be printed: which replica is being compared against is a
// detail of one row, and refusing the whole command over it would withhold the
// caveats, which are the part that matters.
func TestPairStillReportsWhenTargetingIsAmbiguous(t *testing.T) {
	t.Parallel()
	proj := pairProject(t,
		`{"app_id":"dev.example.notes","data_dir":".allons/dev","replicas":["alice","bob"]}`)

	res := cli(t, proj, "pair", liveOffer(t, pairWorkspace))
	if res.Code != exitOK {
		t.Fatalf("exited %d:\n%s%s", res.Code, res.Out, res.Err)
	}
	if !strings.Contains(res.Out, "unknown") {
		t.Errorf("the ambiguity was not reported on the local row:\n%s", res.Out)
	}
	if !strings.Contains(flatten(res.Out), "read and write") {
		t.Errorf("the caveats were withheld over an ambiguous target:\n%s", res.Out)
	}
}

// The default build has no networking, so the ticket inside the offer cannot be
// read (only the transport that minted one parses it — DESIGN.md §9.5). That has
// to read as a build fact, not as a bad offer.
func TestPairSaysWhyItCannotReadTheTicket(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "pair", liveOffer(t, pairWorkspace))
	if res.Code != exitOK {
		t.Fatalf("exited %d:\n%s", res.Code, res.Out)
	}
	line := flatten(res.Out)
	// With `-tags iroh` the endpoint is readable and this test's premise is the
	// other branch, so both outcomes are accepted and only silence is not.
	if !strings.Contains(line, "endpoint") {
		t.Fatalf("no endpoint row at all:\n%s", res.Out)
	}
	if strings.Contains(line, "unavailable") && !strings.Contains(line, "no networking") {
		t.Errorf("the endpoint row says unavailable without saying why:\n%s", res.Out)
	}
}

// `--dial` is the one part of this command that touches the network, and in a
// build without it the refusal must name the build rather than the device — a
// dial failure would blame a device that is answering perfectly.
func TestPairDialWithoutNetworkingNamesTheBuild(t *testing.T) {
	t.Parallel()
	// `--data-dir` alongside `--app` so the probe reads a temporary directory
	// rather than this machine's real application state.
	res := cli(t, t.TempDir(), "pair", "--dial", "--app", "dev.example.notes",
		"--data-dir", t.TempDir(), liveOffer(t, pairWorkspace))

	line := flatten(res.Out)
	if !strings.Contains(line, "reachable") {
		t.Fatalf("--dial produced no reachability row:\n%s", res.Out)
	}
	if strings.Contains(line, "reachable no") {
		if res.Code != exitFailed {
			t.Errorf("an unreachable offer exited %d, want %d", res.Code, exitFailed)
		}
		if !strings.Contains(line, "this build") && !strings.Contains(line, "cannot be read by this build") {
			t.Errorf("the refusal does not attribute the failure to this build:\n%s", res.Out)
		}
	}
}

// pairProject is a project root with a manifest and nothing else. A go.mod,
// because §17.1 resolves the project by module root and a directory without one
// is not a project — and no schema, because this command never generates and
// never opens a database.
func pairProject(t *testing.T, manifest string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"),
		[]byte("module example.test/pairing\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeManifestJSON(t, root, manifest)
	return root
}

// makeWorkspaceDir fabricates what `local` lays out for one workspace: a
// directory named by the workspace id, and an index carrying its display name
// (local/app_impl.go, local/index.go). No database, because the command reads
// neither — it cannot, having no reducers.
func makeWorkspaceDir(t *testing.T, replicaDir string, id oplog.WorkspaceID, name string) {
	t.Helper()
	dir := filepath.Join(replicaDir, "workspaces", hex.EncodeToString(id[:]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	index := `{"workspaces":[{"id":"` + hex.EncodeToString(id[:]) + `","name":"` + name + `"}]}`
	if err := os.WriteFile(filepath.Join(replicaDir, "workspaces", "index.json"),
		[]byte(index), 0o600); err != nil {
		t.Fatal(err)
	}
}
