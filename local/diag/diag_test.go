package diag

import (
	"encoding/json"
	"testing"
	"time"
)

// enumCase describes one state type generically enough that the round-trip
// test does not have to be written five times.
type enumCase struct {
	typ    string
	names  []string
	value  func(int) any            // int → the typed value
	parse  func(string) (any, bool) // name → the typed value
	assign func() any               // fresh pointer for UnmarshalText
}

func enums() []enumCase {
	return []enumCase{
		{
			typ: "NetworkState", names: networkNames,
			value:  func(i int) any { return NetworkState(i) },
			parse:  func(s string) (any, bool) { v, err := ParseNetworkState(s); return v, err == nil },
			assign: func() any { return new(NetworkState) },
		},
		{
			typ: "ReplState", names: replNames,
			value:  func(i int) any { return ReplState(i) },
			parse:  func(s string) (any, bool) { v, err := ParseReplState(s); return v, err == nil },
			assign: func() any { return new(ReplState) },
		},
		{
			typ: "StorageState", names: storageNames,
			value:  func(i int) any { return StorageState(i) },
			parse:  func(s string) (any, bool) { v, err := ParseStorageState(s); return v, err == nil },
			assign: func() any { return new(StorageState) },
		},
		{
			typ: "WorkspaceState", names: workspaceNames,
			value:  func(i int) any { return WorkspaceState(i) },
			parse:  func(s string) (any, bool) { v, err := ParseWorkspaceState(s); return v, err == nil },
			assign: func() any { return new(WorkspaceState) },
		},
		{
			typ: "PeerState", names: peerNames,
			value:  func(i int) any { return PeerState(i) },
			parse:  func(s string) (any, bool) { v, err := ParsePeerState(s); return v, err == nil },
			assign: func() any { return new(PeerState) },
		},
		{
			typ: "PathKind", names: pathNames,
			value:  func(i int) any { return PathKind(i) },
			parse:  func(s string) (any, bool) { v, err := ParsePathKind(s); return v, err == nil },
			assign: func() any { return new(PathKind) },
		},
	}
}

func TestStateJSONRoundTrip(t *testing.T) {
	t.Parallel()

	for _, e := range enums() {
		t.Run(e.typ, func(t *testing.T) {
			t.Parallel()
			for i, name := range e.names {
				v := e.value(i)

				if got := v.(interface{ String() string }).String(); got != name {
					t.Fatalf("%s(%d).String() = %q, want %q", e.typ, i, got, name)
				}

				b, err := json.Marshal(v)
				if err != nil {
					t.Fatalf("marshal %s(%d): %v", e.typ, i, err)
				}
				if string(b) != `"`+name+`"` {
					t.Fatalf("%s(%d) json = %s, want %q", e.typ, i, b, name)
				}

				back := e.assign()
				if err := json.Unmarshal(b, back); err != nil {
					t.Fatalf("unmarshal %s: %v", b, err)
				}
				got := derefAny(back)
				if got != v {
					t.Fatalf("%s round trip: %v != %v", e.typ, got, v)
				}

				parsed, ok := e.parse(name)
				if !ok || parsed != v {
					t.Fatalf("Parse%s(%q) = %v, %v", e.typ, name, parsed, ok)
				}
			}
		})
	}
}

func TestStateRejectsUnknownAndOutOfRange(t *testing.T) {
	t.Parallel()

	for _, e := range enums() {
		t.Run(e.typ, func(t *testing.T) {
			t.Parallel()

			// An out-of-range value must not silently encode as a real
			// state; status.json has to be trustworthy.
			out := e.value(len(e.names))
			if _, err := json.Marshal(out); err == nil {
				t.Fatalf("%s: marshalling an out-of-range value succeeded", e.typ)
			}
			if got := out.(interface{ String() string }).String(); got == "" {
				t.Fatalf("%s: out-of-range String() is empty", e.typ)
			}

			if err := json.Unmarshal([]byte(`"nonsense"`), e.assign()); err == nil {
				t.Fatalf("%s: unmarshalling an unknown name succeeded", e.typ)
			}
			if _, ok := e.parse("nonsense"); ok {
				t.Fatalf("%s: parsing an unknown name succeeded", e.typ)
			}
		})
	}
}

func derefAny(p any) any {
	switch v := p.(type) {
	case *NetworkState:
		return *v
	case *ReplState:
		return *v
	case *StorageState:
		return *v
	case *WorkspaceState:
		return *v
	case *PeerState:
		return *v
	case *PathKind:
		return *v
	default:
		panic("unhandled pointer type")
	}
}

func TestZeroValuesAreTheBenignStates(t *testing.T) {
	t.Parallel()

	// The zero Status must not claim anything it has not earned: not
	// committed, not synced, no network. Healthy storage and an Active
	// workspace are the only defensible defaults, since both are assertions
	// about the absence of a problem the framework would have detected.
	var s Status
	if s.Network != Offline || s.Replication != Isolated || s.Local.Committed {
		t.Fatalf("zero Status makes an unearned claim: %+v", s)
	}
	if s.Storage != Healthy || s.Workspace != Active {
		t.Fatalf("zero Status storage/workspace = %v/%v", s.Storage, s.Workspace)
	}
}

func TestStatusSummary(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		s    Status
		want string
	}{
		{
			name: "the design line",
			s: Status{
				Network:        Direct,
				Local:          LocalState{Committed: true},
				Replication:    Partial,
				PartialCurrent: 2,
				PartialTotal:   3,
			},
			want: "Saved on this device · 2 of 3 devices up to date",
		},
		{
			name: "fully synchronized",
			s: Status{
				Network:      Direct,
				Local:        LocalState{Committed: true},
				Replication:  Synced,
				PartialTotal: 3,
			},
			want: "Saved on this device · All 3 devices up to date",
		},
		{
			name: "committed but nothing sent yet",
			s: Status{
				Network:     Offline,
				Local:       LocalState{Committed: true, PendingOps: 7},
				Replication: Isolated,
			},
			want: "Saved on this device, 7 changes waiting to send · Offline · No other devices reachable",
		},
		{
			name: "one pending change reads as one",
			s: Status{
				Local:       LocalState{Committed: true, PendingOps: 1},
				Replication: Isolated,
			},
			want: "Saved on this device, 1 change waiting to send · Offline · No other devices reachable",
		},
		{
			name: "relay path is worth saying",
			s: Status{
				Network:        RelayOnly,
				Local:          LocalState{Committed: true},
				Replication:    Partial,
				PartialCurrent: 1,
				PartialTotal:   2,
			},
			want: "Saved on this device · Connected through a relay · 1 of 2 devices up to date",
		},
		{
			name: "degraded storage names its reason",
			s: Status{
				Network:       Direct,
				Local:         LocalState{Committed: true},
				Replication:   Synced,
				PartialTotal:  2,
				Storage:       Degraded,
				StorageReason: "integrity_check reported one bad page",
			},
			want: "Saved on this device · All 2 devices up to date · Storage degraded: integrity_check reported one bad page",
		},
		{
			name: "recovering store is not a sync problem",
			s: Status{
				Network:     Direct,
				Local:       LocalState{Committed: true},
				Replication: Synced,
				Storage:     Recovering,
			},
			want: "Saved on this device · All known devices up to date · Storage recovering, writes are paused",
		},
		{
			name: "governance freeze is surfaced, not hidden",
			s: Status{
				Network:        Direct,
				Local:          LocalState{Committed: true},
				Replication:    Partial,
				PartialCurrent: 2,
				PartialTotal:   4,
				Workspace:      GovernanceFrozen,
			},
			want: "Saved on this device · 2 of 4 devices up to date · Membership changes are frozen pending review",
		},
		{
			name: "upgrade required",
			s: Status{
				Network:      Direct,
				Local:        LocalState{Committed: true},
				Replication:  Synced,
				PartialTotal: 2,
				Workspace:    UpgradeRequired,
			},
			want: "Saved on this device · All 2 devices up to date · Update required to read recent changes",
		},
		{
			name: "nothing committed yet",
			s: Status{
				Local:       LocalState{Committed: false, PendingOps: 2},
				Replication: Isolated,
			},
			want: "Not yet saved on this device, 2 changes in flight · Offline · No other devices reachable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.s.Summary(); got != tc.want {
				t.Fatalf("Summary()\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestSummaryNeverCollapsesLocalAndReplication(t *testing.T) {
	t.Parallel()

	// The §14.1 invariant, as a test: committed-and-isolated and
	// committed-and-synced are different promises and must read differently.
	isolated := Status{Local: LocalState{Committed: true}, Replication: Isolated}
	synced := Status{Local: LocalState{Committed: true}, Replication: Synced}
	if isolated.Summary() == synced.Summary() {
		t.Fatal("isolated and synced produce the same line")
	}

	// And a device that has not committed must never read as saved.
	uncommitted := Status{Local: LocalState{}, Replication: Synced}
	if uncommitted.Summary() == synced.Summary() {
		t.Fatal("uncommitted and committed produce the same line")
	}
}

func TestWorkspaceStatusSummary(t *testing.T) {
	t.Parallel()

	w := WorkspaceStatus{
		ID:             "9f4c21ae",
		Name:           "acme",
		State:          Quarantined,
		StateReason:    "3 operations from a newer schema",
		Local:          LocalState{Committed: true},
		Replication:    Partial,
		PartialCurrent: 1,
		PartialTotal:   3,
		QuarantinedOps: 3,
	}
	const want = "Saved on this device · 1 of 3 devices up to date · " +
		"Some changes are stored but not yet readable: 3 operations from a newer schema"
	if got := w.Summary(); got != want {
		t.Fatalf("Summary()\n got %q\nwant %q", got, want)
	}
}

func TestStatusJSONRoundTrip(t *testing.T) {
	t.Parallel()

	lastAck := time.Date(2026, 2, 11, 9, 0, 0, 0, time.UTC)
	want := Status{
		Network: RelayOnly,
		Peers: []PeerStatus{{
			Replica:  "9f4c21ae",
			Name:     "Dana's iPad",
			State:    PeerBackoff,
			Detail:   "handshake rejected",
			Reason:   ReasonSchemaHashMismatch,
			Path:     PathRelay,
			RTT:      41 * time.Millisecond,
			LastAck:  lastAck,
			AckedSeq: 1204,
			Behind:   6,
			Strikes:  1,
			RetryIn:  12 * time.Second,
		}},
		Local:          LocalState{Committed: true, PendingOps: 6},
		Replication:    Partial,
		Storage:        Degraded,
		Workspace:      GovernanceFrozen,
		StorageReason:  "one bad page",
		PartialCurrent: 2,
		PartialTotal:   3,
	}

	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}

	// The states must appear as names, not as integers — the bundle is read
	// by humans and by tooling that has no copy of this package.
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"network": "relay_only", "replication": "partial",
		"storage": "degraded", "workspace": "governance_frozen",
	} {
		if raw[k] != v {
			t.Fatalf("%s = %v, want %q", k, raw[k], v)
		}
	}

	var got Status
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Network != want.Network || got.Replication != want.Replication ||
		got.Storage != want.Storage || got.Workspace != want.Workspace ||
		got.Local != want.Local || got.StorageReason != want.StorageReason ||
		got.PartialCurrent != want.PartialCurrent || got.PartialTotal != want.PartialTotal {
		t.Fatalf("round trip lost fields:\n got %+v\nwant %+v", got, want)
	}
	if len(got.Peers) != 1 || got.Peers[0] != want.Peers[0] {
		t.Fatalf("peer round trip:\n got %+v\nwant %+v", got.Peers, want.Peers)
	}
}

func TestWorkspaceStatusJSONRoundTrip(t *testing.T) {
	t.Parallel()

	want := WorkspaceStatus{
		ID:             "9f4c21ae",
		Name:           "acme",
		State:          EpochFork,
		StateReason:    "two epochs observed",
		Local:          LocalState{Committed: true, PendingOps: 2},
		Replication:    Isolated,
		PartialCurrent: 0,
		PartialTotal:   3,
		Peers:          []PeerStatus{{Replica: "aabbccdd", State: PeerLive, Path: PathDirect}},
		Epoch:          4,
		SchemaVersion:  3,
		QuarantinedOps: 11,
		Conflicts:      2,
	}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got WorkspaceStatus
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.State != want.State || got.Epoch != want.Epoch || got.QuarantinedOps != want.QuarantinedOps ||
		got.Conflicts != want.Conflicts || got.SchemaVersion != want.SchemaVersion {
		t.Fatalf("round trip:\n got %+v\nwant %+v", got, want)
	}
	if len(got.Peers) != 1 || got.Peers[0] != want.Peers[0] {
		t.Fatalf("peers:\n got %+v\nwant %+v", got.Peers, want.Peers)
	}
}

func TestPeerStatusWhy(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		p    PeerStatus
		want string
	}{
		{
			// The exact line DESIGN.md §14.5 asks for.
			name: "backoff explains itself",
			p: PeerStatus{
				State:   PeerBackoff,
				RetryIn: 12 * time.Second,
				Detail:  "handshake rejected",
				Reason:  ReasonSchemaHashMismatch,
			},
			want: "backoff 12s after handshake rejected: schema_hash_mismatch",
		},
		{
			name: "reason without a transition",
			p:    PeerStatus{State: PeerEjected, Reason: ReasonUnauthorized},
			want: "ejected: unauthorized",
		},
		{
			name: "transition without a code",
			p:    PeerStatus{State: PeerIncompatible, Detail: "protocol below minimum"},
			want: "incompatible after protocol below minimum",
		},
		{
			name: "a state that needs no explanation",
			p:    PeerStatus{State: PeerLive},
			want: "live",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.p.Why(); got != tc.want {
				t.Fatalf("Why() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPeerStatusLastSyncedPhrase(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 2, 11, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		p    PeerStatus
		want string
	}{
		{"days", PeerStatus{Name: "Dana's iPad", LastAck: now.Add(-4 * 24 * time.Hour)}, "Dana's iPad last synced 4 days ago"},
		{"one day", PeerStatus{Name: "Dana's iPad", LastAck: now.Add(-25 * time.Hour)}, "Dana's iPad last synced 1 day ago"},
		{"hours", PeerStatus{Name: "laptop", LastAck: now.Add(-3 * time.Hour)}, "laptop last synced 3 hours ago"},
		{"minutes", PeerStatus{Name: "laptop", LastAck: now.Add(-90 * time.Second)}, "laptop last synced 1 minute ago"},
		{"seconds", PeerStatus{Name: "laptop", LastAck: now.Add(-2 * time.Second)}, "laptop last synced just now"},
		{"never", PeerStatus{Name: "laptop"}, "laptop has never synced"},
		{"falls back to the id", PeerStatus{Replica: "9f4c21ae"}, "9f4c21ae has never synced"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.p.LastSyncedPhrase(now); got != tc.want {
				t.Fatalf("LastSyncedPhrase() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReasonCodes(t *testing.T) {
	t.Parallel()

	// The set DESIGN.md §14.2 names, plus the three the protocol needs.
	want := []ReasonCode{
		"bad_signature", "below_floor", "unauthorized", "unknown_kind",
		"frame_too_large", "schema_hash_mismatch",
		"malformed_frame", "quota_exceeded", "clock_drift",
	}
	if len(ReasonCodes) != len(want) {
		t.Fatalf("ReasonCodes has %d entries, want %d", len(ReasonCodes), len(want))
	}
	for i, c := range want {
		if ReasonCodes[i] != c {
			t.Fatalf("ReasonCodes[%d] = %q, want %q", i, ReasonCodes[i], c)
		}
		if !c.Valid() {
			t.Fatalf("%q is not Valid()", c)
		}
		if c.String() != string(c) {
			t.Fatalf("%q.String() = %q", c, c.String())
		}
	}
	if ReasonCode("looks_plausible").Valid() {
		t.Fatal("an ad-hoc code passed Valid()")
	}
	if ReasonCode("").Valid() {
		t.Fatal("the empty code passed Valid()")
	}

	// A reason code marshals as its own string, which is what makes the
	// PeerStatus JSON greppable by the same field as the logs.
	b, err := json.Marshal(ReasonBelowFloor)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `"below_floor"` {
		t.Fatalf("json = %s", b)
	}
}

func TestAttrNames(t *testing.T) {
	t.Parallel()

	want := []string{"workspace", "replica", "peer", "op_id", "kind", "seq", "hlc", "epoch", "reason_code"}
	if len(AttrNames) != len(want) {
		t.Fatalf("AttrNames has %d entries, want %d", len(AttrNames), len(want))
	}
	for i, n := range want {
		if AttrNames[i] != n {
			t.Fatalf("AttrNames[%d] = %q, want %q", i, AttrNames[i], n)
		}
	}

	id := []byte{0x9f, 0x4c, 0x21, 0xae, 0xde, 0xad, 0xbe, 0xef}
	if a := Peer(id); a.Key != AttrPeer || a.Value.String() != "9f4c21ae" {
		t.Fatalf("Peer() = %v", a)
	}
	if a := Replica(id); a.Key != AttrReplica || a.Value.String() != "9f4c21ae" {
		t.Fatalf("Replica() = %v", a)
	}
	if a := Workspace(id); a.Key != AttrWorkspace || a.Value.String() != "9f4c21ae" {
		t.Fatalf("Workspace() = %v", a)
	}
	if a := OpID(id); a.Key != AttrOpID || a.Value.String() != "9f4c21ae" {
		t.Fatalf("OpID() = %v", a)
	}
	if a := Kind("notes.update"); a.Key != AttrKind || a.Value.String() != "notes.update" {
		t.Fatalf("Kind() = %v", a)
	}
	if a := Seq(1204); a.Key != AttrSeq || a.Value.Uint64() != 1204 {
		t.Fatalf("Seq() = %v", a)
	}
	if a := HLC("2026-02-11T09:00:00.000Z:7"); a.Key != AttrHLC {
		t.Fatalf("HLC() = %v", a)
	}
	if a := Epoch(4); a.Key != AttrEpoch || a.Value.Uint64() != 4 {
		t.Fatalf("Epoch() = %v", a)
	}
	if a := Reason(ReasonBadSignature); a.Key != AttrReasonCode || a.Value.String() != "bad_signature" {
		t.Fatalf("Reason() = %v", a)
	}
	if a := FullID(AttrPeer, id); a.Value.String() != "9f4c21aedeadbeef" {
		t.Fatalf("FullID() = %v", a)
	}
}

func TestShortID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"full identifier", []byte{0x9f, 0x4c, 0x21, 0xae, 0xde, 0xad}, "9f4c21ae"},
		{"exactly four bytes", []byte{0x9f, 0x4c, 0x21, 0xae}, "9f4c21ae"},
		{"short input is not padded", []byte{0x9f, 0x4c}, "9f4c"},
		{"empty", nil, ""},
		{"leading zeros survive", []byte{0x00, 0x00, 0x00, 0x01, 0xff}, "00000001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ShortID(tc.in); got != tc.want {
				t.Fatalf("ShortID(%x) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// ShortID must not alias or truncate the caller's slice.
	id := []byte{0x9f, 0x4c, 0x21, 0xae, 0xde, 0xad}
	_ = ShortID(id)
	if len(id) != 6 {
		t.Fatalf("ShortID mutated its argument: %x", id)
	}
}

func TestPeerAttrs(t *testing.T) {
	t.Parallel()

	p := PeerStatus{
		Replica: "9f4c21ae",
		State:   PeerBackoff,
		Path:    PathRelay,
		Reason:  ReasonSchemaHashMismatch,
		RTT:     41 * time.Millisecond,
		LastAck: time.Date(2026, 2, 11, 9, 0, 0, 0, time.UTC),
	}
	got := map[string]string{}
	for _, a := range p.PeerAttrs() {
		got[a.Key] = a.Value.String()
	}
	if got[AttrPeer] != "9f4c21ae" || got["state"] != "backoff" || got["path"] != "relay" {
		t.Fatalf("attrs = %v", got)
	}
	if got[AttrReasonCode] != "schema_hash_mismatch" {
		t.Fatalf("reason_code = %q", got[AttrReasonCode])
	}

	// Absent facts must be absent, not zero: a "rtt=0s" in a log line reads
	// as a measurement.
	quiet := PeerStatus{Replica: "aabbccdd", State: PeerIdle}
	for _, a := range quiet.PeerAttrs() {
		if a.Key == "rtt" || a.Key == "last_ack" || a.Key == AttrReasonCode {
			t.Fatalf("unmeasured attribute %q present", a.Key)
		}
	}
}
