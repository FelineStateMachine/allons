// Package diag is the status vocabulary the framework reports to users, to
// /_allons/status, and to the diagnostics bundle.
//
// It exists as its own package for one reason: DESIGN.md §14.1 requires five
// independent states to stay independent. "Locally committed" — your data is
// safe on this device — is a completely different promise from "fully
// synchronized according to known peer heads", and collapsing them into a
// single healthy flag is how local-first applications lose user trust. There
// is deliberately no Healthy bool anywhere in this package; the type system,
// not a convention, is what stops the UI from rendering one green dot.
//
// diag imports nothing but the standard library. The local package depends on
// it, never the reverse, and it is independent of local/events too.
package diag

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ── network ─────────────────────────────────────────────────────────────────

// NetworkState is how this process is currently connected, independent of
// whether any workspace is converging (DESIGN.md §14.1).
type NetworkState int

const (
	// Offline means no usable network path exists.
	Offline NetworkState = iota
	// Reachable means the network is up and the relay is reachable, but no
	// peer session has established a path yet.
	Reachable
	// RelayOnly means traffic is flowing through a relay because hole
	// punching did not succeed. It works, and it is worth surfacing: it is
	// slower and it depends on infrastructure the user may not own.
	RelayOnly
	// Direct means at least one peer is reached over a direct path.
	Direct
)

var networkNames = []string{"offline", "reachable", "relay_only", "direct"}

// String returns the canonical lowercase name.
func (s NetworkState) String() string { return stateName("NetworkState", networkNames, int(s)) }

// MarshalText encodes the canonical name, which is what appears in
// /_allons/status and in the diagnostics bundle's status.json.
func (s NetworkState) MarshalText() ([]byte, error) {
	return stateText("NetworkState", networkNames, int(s))
}

// UnmarshalText accepts the canonical name.
func (s *NetworkState) UnmarshalText(b []byte) error {
	v, err := stateValue("NetworkState", networkNames, string(b))
	*s = NetworkState(v)
	return err
}

// ParseNetworkState is the inverse of String.
func ParseNetworkState(s string) (NetworkState, error) {
	v, err := stateValue("NetworkState", networkNames, s)
	return NetworkState(v), err
}

// ── replication ─────────────────────────────────────────────────────────────

// ReplState is how far this replica's operations have got to the other
// members. It is always a claim about *known* peer heads, never about the
// world (DESIGN.md §14.1).
type ReplState int

const (
	// Isolated means no peer is currently exchanging operations.
	Isolated ReplState = iota
	// Partial means some peers are current and some are not; the counts
	// live in PartialCurrent and PartialTotal.
	Partial
	// Synced means that for every non-retired member m and every replica r,
	// peer_acks[m][r].acked_seq >= peer_heads[r].contiguous_seq.
	Synced
)

var replNames = []string{"isolated", "partial", "synced"}

// String returns the canonical lowercase name.
func (s ReplState) String() string { return stateName("ReplState", replNames, int(s)) }

// MarshalText encodes the canonical name.
func (s ReplState) MarshalText() ([]byte, error) { return stateText("ReplState", replNames, int(s)) }

// UnmarshalText accepts the canonical name.
func (s *ReplState) UnmarshalText(b []byte) error {
	v, err := stateValue("ReplState", replNames, string(b))
	*s = ReplState(v)
	return err
}

// ParseReplState is the inverse of String.
func ParseReplState(s string) (ReplState, error) {
	v, err := stateValue("ReplState", replNames, s)
	return ReplState(v), err
}

// ── storage ─────────────────────────────────────────────────────────────────

// StorageState is the health of the local database. It is separate from
// replication because a healthy mesh cannot rescue a corrupt local store, and
// a degraded store must not be reported as a sync problem.
type StorageState int

const (
	// Healthy means the store is accepting reads and writes normally.
	Healthy StorageState = iota
	// Degraded means the store is usable but something is wrong — the
	// reason belongs in Status.StorageReason, because "degraded" on its own
	// tells a support engineer nothing.
	Degraded
	// Recovering means the store is rebuilding and refusing writes;
	// local.ErrReadOnly is what callers see meanwhile.
	Recovering
)

var storageNames = []string{"healthy", "degraded", "recovering"}

// String returns the canonical lowercase name.
func (s StorageState) String() string { return stateName("StorageState", storageNames, int(s)) }

// MarshalText encodes the canonical name.
func (s StorageState) MarshalText() ([]byte, error) {
	return stateText("StorageState", storageNames, int(s))
}

// UnmarshalText accepts the canonical name.
func (s *StorageState) UnmarshalText(b []byte) error {
	v, err := stateValue("StorageState", storageNames, string(b))
	*s = StorageState(v)
	return err
}

// ParseStorageState is the inverse of String.
func ParseStorageState(s string) (StorageState, error) {
	v, err := stateValue("StorageState", storageNames, s)
	return StorageState(v), err
}

// ── workspace ───────────────────────────────────────────────────────────────

// WorkspaceState is the governance and compatibility position of one
// workspace (DESIGN.md §14.1, §9.6).
type WorkspaceState int

const (
	// Active is the ordinary state: operations flow in both directions.
	Active WorkspaceState = iota
	// UpgradeRequired means peers are producing operations this build
	// cannot reduce, so they are being stored rather than applied
	// (DESIGN.md §10).
	UpgradeRequired
	// Quarantined means stored-but-unapplied operations exist. Distinct
	// from UpgradeRequired: the backlog can outlive the upgrade that caused
	// it, and the user needs to know the data is present but not visible.
	Quarantined
	// EpochFork means two incompatible compaction epochs were observed and
	// catch-up below the floor is impossible without a snapshot.
	EpochFork
	// GovernanceFrozen means an ownership fork was detected. Data
	// operations flow normally; auth.* operations are refused until a human
	// acknowledges, so two halves of an org cannot compound the fork
	// (DESIGN.md §9.6).
	GovernanceFrozen
)

var workspaceNames = []string{"active", "upgrade_required", "quarantined", "epoch_fork", "governance_frozen"}

// String returns the canonical lowercase name.
func (s WorkspaceState) String() string { return stateName("WorkspaceState", workspaceNames, int(s)) }

// MarshalText encodes the canonical name.
func (s WorkspaceState) MarshalText() ([]byte, error) {
	return stateText("WorkspaceState", workspaceNames, int(s))
}

// UnmarshalText accepts the canonical name.
func (s *WorkspaceState) UnmarshalText(b []byte) error {
	v, err := stateValue("WorkspaceState", workspaceNames, string(b))
	*s = WorkspaceState(v)
	return err
}

// ParseWorkspaceState is the inverse of String.
func ParseWorkspaceState(s string) (WorkspaceState, error) {
	v, err := stateValue("WorkspaceState", workspaceNames, s)
	return WorkspaceState(v), err
}

// ── peer session ────────────────────────────────────────────────────────────

// PeerState is a peer session's position in the state machine of DESIGN.md
// §8.3. It is reported rather than summarised because "not syncing" is not an
// answer anyone can act on.
type PeerState int

const (
	// PeerIdle means no session, and nothing scheduled.
	PeerIdle PeerState = iota
	// PeerDialing means a connection attempt is in flight.
	PeerDialing
	// PeerHandshaking means HELLO has been sent and the proof, membership
	// certificate, and version compatibility are being checked.
	PeerHandshaking
	// PeerCatchingUp means heads have not converged and WANT/OPS are
	// flowing.
	PeerCatchingUp
	// PeerLive means heads converged; new operations stream as they commit.
	PeerLive
	// PeerBackoff means a retry is scheduled. PeerStatus.RetryIn and Reason
	// say when and why — "backoff" alone is the least useful thing the UI
	// could say (DESIGN.md §14.5).
	PeerBackoff
	// PeerIncompatible means the versions cannot interoperate. No
	// operations flow and the condition is surfaced rather than retried
	// quietly (DESIGN.md §10).
	PeerIncompatible
	// PeerDraining means Bye has been sent and outstanding ACKs are being
	// flushed (DESIGN.md §16.4).
	PeerDraining
	// PeerEjected means the peer was revoked or exhausted its strike budget
	// and will not be dialled again without user action (DESIGN.md §8.4).
	PeerEjected
)

var peerNames = []string{
	"idle", "dialing", "handshaking", "catching_up", "live",
	"backoff", "incompatible", "draining", "ejected",
}

// String returns the canonical lowercase name.
func (s PeerState) String() string { return stateName("PeerState", peerNames, int(s)) }

// MarshalText encodes the canonical name.
func (s PeerState) MarshalText() ([]byte, error) { return stateText("PeerState", peerNames, int(s)) }

// UnmarshalText accepts the canonical name.
func (s *PeerState) UnmarshalText(b []byte) error {
	v, err := stateValue("PeerState", peerNames, string(b))
	*s = PeerState(v)
	return err
}

// ParsePeerState is the inverse of String.
func ParsePeerState(s string) (PeerState, error) {
	v, err := stateValue("PeerState", peerNames, s)
	return PeerState(v), err
}

// ── path ────────────────────────────────────────────────────────────────────

// PathKind is how a peer is currently reached. Relay and direct differ enough
// in latency and in who owns the infrastructure that the distinction belongs
// in the status, not in a log line.
type PathKind int

const (
	// PathNone means there is no established path.
	PathNone PathKind = iota
	// PathRelay means traffic is going through a relay.
	PathRelay
	// PathDirect means a direct path was established.
	PathDirect
)

var pathNames = []string{"none", "relay", "direct"}

// String returns the canonical lowercase name.
func (p PathKind) String() string { return stateName("PathKind", pathNames, int(p)) }

// MarshalText encodes the canonical name.
func (p PathKind) MarshalText() ([]byte, error) { return stateText("PathKind", pathNames, int(p)) }

// UnmarshalText accepts the canonical name.
func (p *PathKind) UnmarshalText(b []byte) error {
	v, err := stateValue("PathKind", pathNames, string(b))
	*p = PathKind(v)
	return err
}

// ParsePathKind is the inverse of String.
func ParsePathKind(s string) (PathKind, error) {
	v, err := stateValue("PathKind", pathNames, s)
	return PathKind(v), err
}

// ── the aggregate ───────────────────────────────────────────────────────────

// LocalState is the only promise this device can make on its own: that the
// data is committed here. Its independence from ReplState is the whole point
// of DESIGN.md §14.1.
type LocalState struct {
	// Committed reports that every accepted mutation is durable in the
	// local store.
	Committed bool `json:"committed"`
	// PendingOps counts operations committed locally that no peer has
	// acknowledged yet. Zero here plus Synced is the strong claim; anything
	// else must not be rendered as one.
	PendingOps int `json:"pending_ops"`
}

// PeerStatus is one peer session, with enough detail to explain itself. The
// inspector renders this as "backoff 12s after handshake rejected:
// schema_hash_mismatch" rather than "backoff" (DESIGN.md §14.5).
type PeerStatus struct {
	// Replica is the peer's replica id, short hex by default (see ShortID).
	Replica string `json:"replica"`
	// Name is the human label for the device, e.g. "Dana's iPad". May be
	// empty, in which case Replica is what the UI shows.
	Name string `json:"name,omitempty"`
	// State is the session's position in the DESIGN.md §8.3 machine.
	State PeerState `json:"state"`
	// Detail is the transition that produced State, e.g. "handshake
	// rejected". Plain language, no identifiers.
	Detail string `json:"detail,omitempty"`
	// Reason is the machine-readable cause, and the same value that appears
	// in the log record's reason_code attribute (DESIGN.md §14.2).
	Reason ReasonCode `json:"reason_code,omitempty"`
	// Path is relay versus direct.
	Path PathKind `json:"path"`
	// RTT is the last measured round trip, zero when unknown.
	RTT time.Duration `json:"rtt_ns,omitempty"`
	// LastAck is when this peer last acknowledged durable heads. ACK means
	// fsynced, not received (DESIGN.md §8.2), so this is a real durability
	// timestamp and the UI may say so. omitzero, not omitempty: a peer that
	// has never acked must be absent from the JSON rather than carry a year
	// 1 timestamp that reads like a measurement.
	LastAck time.Time `json:"last_ack,omitzero"`
	// AckedSeq is the contiguous sequence this peer has acknowledged from
	// us.
	AckedSeq uint64 `json:"acked_seq,omitempty"`
	// Behind is how many of our operations this peer has yet to acknowledge.
	Behind uint64 `json:"behind,omitempty"`
	// Strikes is the peer's current strike count (DESIGN.md §8.4).
	Strikes int `json:"strikes,omitempty"`
	// RetryIn is the remaining backoff. Meaningful only in PeerBackoff.
	RetryIn time.Duration `json:"retry_in_ns,omitempty"`
}

// Why renders the state and its cause as one line. A state without its cause
// sends the user to the logs, which is exactly what diagnostics are supposed
// to prevent (DESIGN.md §14.5).
func (p PeerStatus) Why() string {
	s := p.State.String()
	if p.RetryIn > 0 {
		s += " " + p.RetryIn.String()
	}
	switch {
	case p.Detail != "" && p.Reason != "":
		s += " after " + p.Detail + ": " + string(p.Reason)
	case p.Detail != "":
		s += " after " + p.Detail
	case p.Reason != "":
		s += ": " + string(p.Reason)
	}
	return s
}

// Label is the peer's human name, falling back to its identifier.
func (p PeerStatus) Label() string {
	if p.Name != "" {
		return p.Name
	}
	return p.Replica
}

// LastSyncedPhrase renders the third clause of the DESIGN.md §14.1 status
// line, e.g. "Dana's iPad last synced 4 days ago". It takes the clock as an
// argument rather than calling time.Now so the output is testable and so a
// diagnostics bundle can be rendered relative to when it was captured.
func (p PeerStatus) LastSyncedPhrase(now time.Time) string {
	if p.LastAck.IsZero() {
		return p.Label() + " has never synced"
	}
	return p.Label() + " last synced " + ago(now.Sub(p.LastAck))
}

// Status is the whole picture for one process: five states that the UI must
// render as five things (DESIGN.md §14.1).
//
// There is no aggregate health field, and adding one would defeat the purpose
// of the struct. Summary is the closest thing, and it says all five.
type Status struct {
	// Network is process-wide connectivity.
	Network NetworkState `json:"network"`
	// Peers is every known peer session.
	Peers []PeerStatus `json:"peers,omitempty"`
	// Local is what this device can promise on its own.
	Local LocalState `json:"local"`
	// Replication is what is known about the other members.
	Replication ReplState `json:"replication"`
	// Storage is the local database's health.
	Storage StorageState `json:"storage"`
	// Workspace is the governance and compatibility position.
	Workspace WorkspaceState `json:"workspace"`

	// StorageReason explains a Degraded or Recovering store in plain
	// language. Degraded without a reason is not a diagnosis.
	StorageReason string `json:"storage_reason,omitempty"`
	// PartialCurrent and PartialTotal are the "2 of 3" in the status line:
	// devices whose acknowledged heads cover ours, out of devices counted,
	// this one included.
	PartialCurrent int `json:"partial_current"`
	PartialTotal   int `json:"partial_total"`
}

// Summary is the plain-language status line from DESIGN.md §14.1, without
// emoji — the UI adds those, so the same string works in the CLI, in a log,
// and in a diagnostics bundle.
//
//	Saved on this device · 2 of 3 devices up to date
func (s Status) Summary() string {
	return summarise(summaryInput{
		network:       s.Network,
		local:         s.Local,
		repl:          s.Replication,
		current:       s.PartialCurrent,
		total:         s.PartialTotal,
		storage:       s.Storage,
		storageReason: s.StorageReason,
		workspace:     s.Workspace,
	})
}

// WorkspaceStatus is one workspace's slice of Status: everything that is a
// property of the workspace rather than of the process. Network reachability is
// process-wide and deliberately absent — repeating it per workspace would
// invite two answers to one question.
//
// Storage, by contrast, is per workspace and not per process, because the
// filesystem layout gives each workspace its own SQLite file (DESIGN.md §1).
// One corrupt database must not report the others as degraded, and one healthy
// one must not mask a corrupt neighbour.
type WorkspaceStatus struct {
	// ID is the workspace identifier in hex.
	ID string `json:"id"`
	// Name is the human label.
	Name string `json:"name,omitempty"`
	// State is the governance and compatibility position.
	State WorkspaceState `json:"state"`
	// StateReason explains a non-Active state in plain language.
	StateReason string `json:"state_reason,omitempty"`
	// Storage is this workspace's database health.
	Storage StorageState `json:"storage"`
	// StorageReason explains a Degraded or Recovering store in plain
	// language. Degraded without a reason is not a diagnosis.
	StorageReason string `json:"storage_reason,omitempty"`
	// Local is what this device promises for this workspace.
	Local LocalState `json:"local"`
	// Replication is what is known about this workspace's members.
	Replication ReplState `json:"replication"`
	// PartialCurrent and PartialTotal are the "2 of 3" for this workspace.
	PartialCurrent int `json:"partial_current"`
	PartialTotal   int `json:"partial_total"`
	// Peers is the sessions carrying this workspace.
	Peers []PeerStatus `json:"peers,omitempty"`
	// Epoch is the current compaction epoch (DESIGN.md §12).
	Epoch uint64 `json:"epoch,omitempty"`
	// SchemaVersion is the applied schema version.
	SchemaVersion int `json:"schema_version,omitempty"`
	// QuarantinedOps counts stored-but-unapplied operations. Non-zero with
	// State Active would be a contradiction worth catching in review.
	QuarantinedOps int `json:"quarantined_ops,omitempty"`
	// Conflicts counts unresolved conflict records (DESIGN.md §7).
	Conflicts int `json:"conflicts,omitempty"`
}

// Summary is the plain-language line for this workspace, in the same shape as
// Status.Summary. Network is reported as Reachable because a workspace has no
// opinion about connectivity; the process-level Status is where that lives.
func (w WorkspaceStatus) Summary() string {
	return summarise(summaryInput{
		network:       Reachable,
		local:         w.Local,
		repl:          w.Replication,
		current:       w.PartialCurrent,
		total:         w.PartialTotal,
		storage:       w.Storage,
		storageReason: w.StorageReason,
		workspace:     w.State,
		workspaceNote: w.StateReason,
	})
}

// ── summary rendering ───────────────────────────────────────────────────────

type summaryInput struct {
	network       NetworkState
	local         LocalState
	repl          ReplState
	current       int
	total         int
	storage       StorageState
	storageReason string
	workspace     WorkspaceState
	workspaceNote string
}

func summarise(in summaryInput) string {
	clauses := []string{localClause(in.local)}

	if c := networkClause(in.network); c != "" {
		clauses = append(clauses, c)
	}
	clauses = append(clauses, replClause(in.repl, in.current, in.total))
	if c := storageClause(in.storage, in.storageReason); c != "" {
		clauses = append(clauses, c)
	}
	if c := workspaceClause(in.workspace, in.workspaceNote); c != "" {
		clauses = append(clauses, c)
	}
	return strings.Join(clauses, " · ")
}

func localClause(l LocalState) string {
	if !l.Committed {
		if l.PendingOps > 0 {
			return "Not yet saved on this device, " + count(l.PendingOps, "change") + " in flight"
		}
		return "Not yet saved on this device"
	}
	if l.PendingOps > 0 {
		return "Saved on this device, " + count(l.PendingOps, "change") + " waiting to send"
	}
	return "Saved on this device"
}

// networkClause is empty for the two states that carry no warning; a status
// line that restates the ordinary case teaches the user to stop reading it.
func networkClause(n NetworkState) string {
	switch n {
	case Offline:
		return "Offline"
	case RelayOnly:
		return "Connected through a relay"
	default:
		return ""
	}
}

func replClause(r ReplState, current, total int) string {
	switch r {
	case Isolated:
		return "No other devices reachable"
	case Synced:
		if total > 0 {
			return "All " + strconv.Itoa(total) + " devices up to date"
		}
		return "All known devices up to date"
	case Partial:
		if total > 0 {
			return strconv.Itoa(current) + " of " + strconv.Itoa(total) + " devices up to date"
		}
		return "Some devices are behind"
	default:
		return "Sync state unknown"
	}
}

func storageClause(s StorageState, reason string) string {
	switch s {
	case Degraded:
		if reason != "" {
			return "Storage degraded: " + reason
		}
		return "Storage degraded"
	case Recovering:
		return "Storage recovering, writes are paused"
	default:
		return ""
	}
}

func workspaceClause(w WorkspaceState, note string) string {
	var s string
	switch w {
	case UpgradeRequired:
		s = "Update required to read recent changes"
	case Quarantined:
		s = "Some changes are stored but not yet readable"
	case EpochFork:
		s = "This workspace has forked and needs attention"
	case GovernanceFrozen:
		s = "Membership changes are frozen pending review"
	default:
		return ""
	}
	if note != "" {
		s += ": " + note
	}
	return s
}

// count renders "1 change" / "3 changes" without an s-slapping helper at every
// call site.
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

// ago is coarse on purpose: "4 days ago" is what a user can act on, and a
// precise duration in a status line is noise.
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return count(int(d/time.Minute), "minute") + " ago"
	case d < 24*time.Hour:
		return count(int(d/time.Hour), "hour") + " ago"
	default:
		return count(int(d/(24*time.Hour)), "day") + " ago"
	}
}

// ── enum plumbing ───────────────────────────────────────────────────────────

// stateName follows the stringer convention for out-of-range values, so a bad
// value is visible in a %v rather than silently reading as a real state.
func stateName(typ string, names []string, v int) string {
	if v < 0 || v >= len(names) {
		return typ + "(" + strconv.Itoa(v) + ")"
	}
	return names[v]
}

// stateText refuses to encode an out-of-range value. Writing a token that
// cannot be parsed back into /_allons/status or a diagnostics bundle would
// make the support tooling lie, which is worse than a marshalling error.
func stateText(typ string, names []string, v int) ([]byte, error) {
	if v < 0 || v >= len(names) {
		return nil, fmt.Errorf("diag: %s: invalid value %d", typ, v)
	}
	return []byte(names[v]), nil
}

func stateValue(typ string, names []string, s string) (int, error) {
	for i, n := range names {
		if n == s {
			return i, nil
		}
	}
	return 0, fmt.Errorf("diag: %s: unknown value %q", typ, s)
}
