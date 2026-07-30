//go:build dev || allons_dev

package main

import (
	"strings"
	"testing"
	"time"
)

// The dev-build half of the two inspector verbs (DESIGN.md §14.5).
//
// The application in the harness is built with the same tags as this file, so
// here it mounts the inspector and in inspect_release_test.go it does not. That
// is the whole point of running the suite both ways: one harness, and the two
// behaviours a developer actually meets.
//
// Nothing below asserts on prose for its own sake. What is asserted is that each
// rung of the chain *reports its stage* — that a committed operation is named,
// that a request which emitted none says so, that an echo verdict is explained —
// because a test pinned to wording fails on every improvement to it and passes on
// a wrong number, which is exactly backwards for a diagnostics surface.

// waitForChain polls the real command until the chain for id carries the
// operation and the change event it should.
//
// The recorder appends after the response is written and the change event arrives
// on the bus's own goroutine, so a chain is eventually complete rather than
// immediately complete. Polling the CLI rather than the inspector directly keeps
// the thing under test in the loop.
func waitForChain(t *testing.T, dir, id string, wantOps, wantNotices int) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		res := cli(t, dir, "explain", id, "--json")
		if res.Code == exitOK {
			obj := firstJSON(t, res.Out)
			chains, _ := obj["chains"].([]any)
			if len(chains) > 0 {
				chain, _ := chains[0].(map[string]any)
				ops, _ := chain["ops"].([]any)
				notices, _ := chain["notices"].([]any)
				if len(ops) >= wantOps && len(notices) >= wantNotices {
					return chain
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the chain for %s never carried %d operations and %d change events:\n%s%s",
				id, wantOps, wantNotices, res.Out, res.Err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The chain §14.5 draws, from the terminal: the request, the operation it
// emitted, the change event that was delivered, and the response's verdict on its
// own event.
func TestExplainPrintsTheChainForARequest(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	id := f.post(t, "/inc")
	waitForChain(t, f.Dir, id, 1, 1)

	res := cli(t, f.Dir, "explain", id)
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	for _, want := range []string{
		"POST /inc", "200", id, // the request line
		"workspace", "authorized", // the two rungs above the log
		"committed", "kind=test.inc", "applied", // what reached the log
		"notified", "local:test-changed", // what the bus delivered
		"effects", // the outbox, even when empty
		"echo", "suppress",
	} {
		if !strings.Contains(res.Out, want) {
			t.Errorf("the chain does not report %q:\n%s", want, res.Out)
		}
	}
	// The echo verdict alone is not the answer: a missing refresh is almost
	// always a suppress that should have been a dispatch (§11.3).
	if !strings.Contains(res.Out, "§11.3") {
		t.Errorf("the echo rung does not explain what suppress means:\n%s", res.Out)
	}
}

// Either identifier resolves, because a developer has whichever one the report
// gave them: a request id from a browser, an op id from a log line or a peer.
func TestExplainAcceptsARequestIdOrAnOperationId(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	id := f.post(t, "/inc")
	chain := waitForChain(t, f.Dir, id, 1, 1)

	ops, _ := chain["ops"].([]any)
	op, _ := ops[0].(map[string]any)
	full, _ := op["op_id"].(string)
	short, _ := op["short"].(string)
	if full == "" || short == "" {
		t.Fatalf("the chain carries no operation id: %v", op)
	}

	for _, ident := range []string{full, short} {
		res := cli(t, f.Dir, "explain", ident)
		if res.Code != exitOK {
			t.Fatalf("explain %s exited %d\n%s%s", ident, res.Code, res.Out, res.Err)
		}
		if !strings.Contains(res.Out, id) {
			t.Errorf("explaining by operation id did not reach the same request:\n%s", res.Out)
		}
	}
}

// A partial chain is exactly what you have when something broke, so it must
// print rather than being refused — and the rung with nothing behind it has to
// say what is missing. A 200 with no operation is the failure this is most often
// reached for, and a silently shorter chain would hide it.
func TestExplainWorksOnAPartialChain(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	id := f.post(t, "/noop")

	// No operation and no change event, so there is nothing to wait for beyond
	// the request itself.
	deadline := time.Now().Add(5 * time.Second)
	var res result
	for {
		res = cli(t, f.Dir, "explain", id)
		if res.Code == exitOK && strings.Contains(res.Out, id) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the request was never recorded:\n%s%s", res.Out, res.Err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	for _, want := range []string{
		"POST /noop",
		"no operation is attributed to this request",
		"no change event",
		"none queued",
		// The inspector's own note about what it cannot claim, relayed rather
		// than restated.
		"the commit either rolled back or never ran",
	} {
		if !strings.Contains(res.Out, want) {
			t.Errorf("the partial chain does not report %q:\n%s", want, res.Out)
		}
	}
}

// An identifier with no chain is an answer, not a crash: chains are in memory and
// bounded (inspector.DefaultRing), so this is the ordinary outcome after a restart
// or a busy session, and the refusal must say that the operation is still in the
// log.
func TestExplainReportsAnIdentifierItHasNoChainFor(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)

	res := cli(t, f.Dir, "explain", "req_0000000000000000")
	if res.Code != exitFailed {
		t.Fatalf("exit %d, want %d\n%s%s", res.Code, exitFailed, res.Out, res.Err)
	}
	for _, want := range []string{"no recorded request or operation matches", "still in the log"} {
		if !strings.Contains(res.Err, want) {
			t.Errorf("the refusal does not relay the inspector's own sentence (%q):\n%s", want, res.Err)
		}
	}
}

// `allons inspect` keeps the five states of §14.1 as five things. There is
// deliberately no aggregate verdict: "saved on this device" and "every known peer
// has it" are different promises, and one word for both is how a local-first
// application loses user trust.
func TestInspectKeepsTheFiveStatesDistinct(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	f.post(t, "/inc")

	res := cli(t, f.Dir, "inspect")
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	for _, want := range []string{
		"network", "local", "replication", "storage", "workspace", // the five
		"pending to send",                           // the local claim, which is the one that is real offline
		"heads", "peers", "quarantine", "conflicts", // §17's own list
		"endpoint", // named as not reported rather than silently absent
	} {
		if !strings.Contains(res.Out, want) {
			t.Errorf("the summary omits %q:\n%s", want, res.Out)
		}
	}
	// The plain-language line is printed as well as the five, because it is the
	// same string the UI renders and a developer comparing them should see one.
	if !strings.Contains(res.Out, "Saved on this device") {
		t.Errorf("the summary omits the plain-language status line:\n%s", res.Out)
	}
}

// `inspect ops` lists the log the panels see, marks whose operations they are,
// and honours --from. --replica keeps its §17.1 meaning — which replica to
// address — so the author is a column rather than a filter.
func TestInspectOpsListsTheLog(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	id := f.post(t, "/inc")
	waitForChain(t, f.Dir, id, 1, 1)
	second := f.post(t, "/inc")
	waitForChain(t, f.Dir, second, 1, 1)

	res := cli(t, f.Dir, "inspect", "ops")
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	if strings.Count(res.Out, "test.inc") != 2 {
		t.Errorf("expected both operations:\n%s", res.Out)
	}
	if !strings.Contains(res.Out, "ours") {
		t.Errorf("the listing does not distinguish our operations from a peer's:\n%s", res.Out)
	}

	from := cli(t, f.Dir, "inspect", "ops", "--from", "2")
	if from.Code != exitOK {
		t.Fatalf("--from exited %d\n%s%s", from.Code, from.Out, from.Err)
	}
	if strings.Count(from.Out, "test.inc") != 1 {
		t.Errorf("--from 2 did not narrow the window:\n%s", from.Out)
	}
}

// An empty quarantine says it is empty rather than printing nothing: a blank
// panel and a failed query must never render the same.
func TestInspectQuarantineOnAHealthyReplica(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	f.post(t, "/inc")

	res := cli(t, f.Dir, "inspect", "quarantine")
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	if !strings.Contains(res.Out, "quarantine") || !strings.Contains(res.Out, "0 operations") {
		t.Errorf("an empty quarantine does not say so:\n%s", res.Out)
	}
}

// Both verbs carry stable `--json` keys on the success path, and relay the
// inspector's own object rather than re-shaping it — two shapes for one answer
// would leave the CLI's untested against a real workspace.
func TestInspectorVerbsJSONKeysOnASuccess(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	id := f.post(t, "/inc")
	waitForChain(t, f.Dir, id, 1, 1)

	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"inspect", []string{"inspect", "--json"}, []string{"event", "url", "snapshot", "exit"}},
		{"inspect ops", []string{"inspect", "ops", "--json"},
			[]string{"event", "url", "ops", "total", "truncated", "exit"}},
		{"inspect quarantine", []string{"inspect", "quarantine", "--json"},
			[]string{"event", "url", "groups", "total", "exit"}},
		{"explain", []string{"explain", id, "--json"}, []string{"event", "id", "url", "chains", "exit"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := cli(t, f.Dir, tc.args...)
			if res.Code != exitOK {
				t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
			}
			obj := firstJSON(t, res.Out)
			for _, key := range tc.want {
				if _, ok := obj[key]; !ok {
					t.Errorf("missing key %q in %v", key, obj)
				}
			}
		})
	}
}

// §14.6's progressive disclosure: identifiers are truncated by default and whole
// under --verbose, so the everyday output stays readable and a bug report can
// still carry the full operation id.
func TestVerboseShowsWholeIdentifiers(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	id := f.post(t, "/inc")
	chain := waitForChain(t, f.Dir, id, 1, 1)

	ops, _ := chain["ops"].([]any)
	op, _ := ops[0].(map[string]any)
	full, _ := op["op_id"].(string)
	if len(full) != 64 {
		t.Fatalf("expected a 32-byte operation id, got %q", full)
	}

	if plain := cli(t, f.Dir, "explain", id); strings.Contains(plain.Out, full) {
		t.Errorf("the default output carries the whole identifier:\n%s", plain.Out)
	}
	if verbose := cli(t, f.Dir, "explain", id, "--verbose"); !strings.Contains(verbose.Out, full) {
		t.Errorf("--verbose does not disclose the whole identifier:\n%s", verbose.Out)
	}
}

// `--url` reaches a replica with no project, no manifest, and no data directory
// on this machine, which is what makes the terminal form usable over SSH and in
// CI (DESIGN.md §14.5).
func TestInspectByURLNeedsNothingOnDisk(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)

	res := cli(t, t.TempDir(), "inspect", "--url", f.URL)
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	if !strings.Contains(res.Out, "dev.example.inspected") {
		t.Errorf("the summary does not identify the application:\n%s", res.Out)
	}
}

// `inspect --open` probes before it launches anything: opening a browser tab at a
// dead address turns "the replica is not running" into a connection error
// rendered by the browser, which is the one outcome these verbs exist to avoid.
//
// With no opener on PATH the address is still printed and the exit code is still
// success — the URL is the part the developer needs — and the failure to launch is
// advice on stderr.
func TestInspectOpenPrintsTheAddressWithNoOpener(t *testing.T) {
	// Not parallel: it edits PATH, which is process-wide.
	t.Setenv("PATH", t.TempDir())
	f := startReplica(t, commitRoutes)

	res := cli(t, f.Dir, "inspect", "--open")
	if res.Code != exitOK {
		t.Fatalf("exit %d\n%s%s", res.Code, res.Out, res.Err)
	}
	if !strings.Contains(res.Out, f.URL+inspectorRoute) {
		t.Errorf("the inspector address was not printed:\n%s", res.Out)
	}
	if !strings.Contains(res.Err, "browser") {
		t.Errorf("a failure to launch a browser was not reported as advice:\n%s", res.Err)
	}

	// The positional argument is a replica name with --open (§14.5 spells it
	// `allons inspect --open [replica]`), and one that does not exist is an error
	// carrying the list rather than a guess.
	if bad := cli(t, f.Dir, "inspect", "--open", "carol"); bad.Code == exitOK {
		t.Errorf("--open accepted a replica this project does not have:\n%s%s", bad.Out, bad.Err)
	}
}
