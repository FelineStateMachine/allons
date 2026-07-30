package packaging

import "strings"

// A check reports three states, not two.
//
// "pass" and "fail" are obvious. The third — unavailable — is the one that earns
// its keep, and DESIGN.md §14.1's rule about keeping states distinct is the same
// argument: a check that *could not run* is not a check that failed. There is no
// iroh archive in this build (ROADMAP 0.1-b), there is no macOS SDK on Linux, and
// there is no database in a project nobody has run yet. Reporting any of those as
// FAIL trains a developer to ignore the report, which is the only way a
// diagnostic tool can actively make things worse.
//
// The invariant every constructor here exists to hold: **a failure names its
// cause and the command to type next.** A bare FAIL tells a developer they are
// stuck; the reason and the fix tell them what to do. `doctor`'s tests assert it
// over the whole checklist rather than trusting each call site.

// State is a check's outcome.
type State string

const (
	// Pass means the check ran and the answer is yes.
	Pass State = "pass"
	// Fail means the check ran and the answer is no. Cause and Action are both
	// required.
	Fail State = "fail"
	// Unavailable means the check could not run here. Cause says why; there is
	// nothing to fix, so Action is optional.
	Unavailable State = "unavailable"
)

// Check is one line of `allons doctor`.
type Check struct {
	// Name is the stable key an editor or CI job branches on.
	Name string `json:"name"`
	// State is the outcome.
	State State `json:"state"`
	// Detail is the evidence behind a pass: the SDK version, the digest count,
	// the negotiated path. It is what makes a passing checklist worth reading
	// instead of a row of ticks.
	Detail string `json:"detail,omitempty"`
	// Cause is one sentence naming what was found (DESIGN.md §14.6).
	Cause string `json:"cause,omitempty"`
	// Action is one sentence naming what to do about it.
	Action string `json:"action,omitempty"`
}

// pass records a check that ran and answered yes. detail is the evidence.
func pass(name, detail string) Check {
	return Check{Name: name, State: Pass, Detail: detail}
}

// fail records a check that ran and answered no. Both cause and action are
// required by the type's contract; an empty one is a bug in the caller, and
// substituting a placeholder here would hide it, so the assertion lives in the
// tests instead where it names the check that is missing its fix.
func fail(name, cause, action string) Check {
	return Check{Name: name, State: Fail, Cause: cause, Action: action}
}

// unavailable records a check that could not run, and why.
func unavailable(name, cause string) Check {
	return Check{Name: name, State: Unavailable, Cause: cause}
}

// Failed reports whether any check answered no. It is what decides `doctor`'s
// exit code: unavailable checks must not make it non-zero, or a Linux machine
// with a perfect toolchain fails for lacking an Xcode SDK.
func Failed(checks []Check) bool {
	for _, c := range checks {
		if c.State == Fail {
			return true
		}
	}
	return false
}

// Tally counts each state, for the summary line.
func Tally(checks []Check) (passed, failed, unavailable int) {
	for _, c := range checks {
		switch c.State {
		case Pass:
			passed++
		case Fail:
			failed++
		default:
			unavailable++
		}
	}
	return passed, failed, unavailable
}

// oneLine collapses subprocess output into something that fits in a cause.
// Linker and compiler diagnostics are dozens of lines of object-file paths; the
// first meaningful line is the one that says what was wrong.
func oneLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		return line
	}
	return ""
}
