//go:build !dev && !allons_dev

package main

import (
	"strings"
	"testing"
)

// The release-build half of the same contract (DESIGN.md §14.5).
//
// The inspector is compiled out of a release binary entirely, and the route
// answers with one sentence naming the fix rather than a bare 404
// (local/inspector_release.go). The application in the harness is a release build
// in this run of the suite, so this is the real refusal and not a stand-in for it.
//
// What both verbs must do with it is relay it. This build cannot know what a later
// framework will refuse with, so re-describing the refusal would mean dropping the
// one sentence that was accurate — and crashing on an unexpected reply would be
// the worst of the three, because a developer reaches for these verbs when
// something is already wrong.

func TestInspectorVerbsRelayAReleaseBuildsRefusal(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)
	// The application itself works in a release build — only the inspector is
	// absent — so there is a real request to ask about.
	id := f.post(t, "/inc")

	for _, args := range [][]string{{"inspect"}, {"inspect", "ops"}, {"explain", id}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			res := cli(t, f.Dir, args...)
			// Exit 1: the invocation was right and the answer is no.
			if res.Code != exitFailed {
				t.Fatalf("exit %d, want %d\n%s%s", res.Code, exitFailed, res.Out, res.Err)
			}
			if !strings.Contains(res.Err, "not in this build") {
				t.Errorf("the refusal does not say the inspector is absent:\n%s", res.Err)
			}
			// §14.6: one sentence of cause, one of action. The action here is the
			// build tag, and it is the whole value of relaying rather than
			// restating.
			if !strings.Contains(res.Err, "-tags dev") {
				t.Errorf("the refusal does not name the fix:\n%s", res.Err)
			}
			// A listening replica must never be reported as an absent one.
			if strings.Contains(res.Err, "is not running") {
				t.Errorf("a running release build was reported as stopped:\n%s", res.Err)
			}
		})
	}
}

// An editor asks for JSON on this path too, and the build tag has to arrive as
// the action field rather than glued into the message.
func TestReleaseBuildRefusalHonoursJSON(t *testing.T) {
	t.Parallel()
	f := startReplica(t, commitRoutes)

	res := cli(t, f.Dir, "inspect", "--json")
	obj := firstJSON(t, res.Out)
	if obj["event"] != "unreachable" {
		t.Errorf("event = %v", obj["event"])
	}
	cause, _ := obj["cause"].(string)
	action, _ := obj["action"].(string)
	if !strings.Contains(cause, "not in this build") {
		t.Errorf("cause = %q", cause)
	}
	if !strings.Contains(action, "-tags dev") {
		t.Errorf("action = %q", action)
	}
	if res.Code != exitFailed {
		t.Errorf("exit %d, want %d", res.Code, exitFailed)
	}
}
