// Package pairing turns a transport ticket into a peer: one pasteable string
// that carries which workspace to join, where to reach a device that already
// holds it, and when the string stops being honoured.
//
// This is ROADMAP 0.1-e, "pairing by ticket, single implicit editor role", and
// the whole shape of it follows from one fact about this release: **there is no
// membership.** DESIGN.md §9.2 makes authorization a set of replicated `auth.*`
// operations, and ROADMAP puts every one of their reducers at v0.2.0. The kinds
// are frozen vocabulary already (local/vocabulary.go); the mechanisms are not
// here. So pairing at v0.1.0 cannot record who joined, cannot express a role,
// and cannot revoke — and this package's job is to be exact about that rather
// than to imply a boundary it does not enforce.
//
// # What an offer is, and what it is not
//
// An offer is an *address plus an expiry*. It is not a capability. Compare
// DESIGN.md §9.5's invitation, which arrives at v0.2.0: that is a delegated
// capability keypair, and the joining device signs an `auth.enroll` with the
// invite's private half so that any peer can later verify — from the log alone,
// with no admin online — that the holder was authorized at role R until
// `not_after`. None of that machinery can exist yet, because the verification
// step is a reducer that does not exist and the record it leaves is a table that
// is not written.
//
// Which is why an offer carries **no key material**. A secret in this token
// would be theatre twice over: there is no frozen HELLO field to carry a proof
// of holding it (DESIGN.md §8.1's field set is frozen, and `membership_cert` is
// spoken for by v0.2.0's capability certificate — putting a v0.1.0 invention
// there would be exactly the payload-semantics reuse local/vocabulary.go
// forbids), and there is no reducer that could record the redemption if a proof
// did cross.
//
// # The access boundary at v0.1.0, stated plainly
//
// local/sync/handshake.go verifies that a peer holds the replica key it claims
// and that its HELLO names *this* workspace. The membership check is marked
// LEFT FOR v0.2.0 there. So the practical situation is:
//
//	Anyone who knows a workspace id and can reach a device that holds it
//	replicates the whole workspace, read and write.
//
// The workspace id is therefore access-bearing at v0.1.0, and so is any offer
// that contains one. That is the sentence to put in front of a user before they
// paste one into a chat, and it is why the CLI prints a warning it cannot be
// asked to suppress.
//
// # Lifetime, reuse, and revocation
//
// Lifetime: [DefaultLifetime] is 24 hours, which is DESIGN.md §9.5's default for
// the invitation this replaces. [Parse] does not enforce it — a caller may want
// to *display* an expired offer, and a decoder that refused would make "this
// expired yesterday" indistinguishable from "this is not an offer" — so
// [Offer.Expired] and [Redeem] enforce it.
//
// **That enforcement is a convention of this build, not a boundary.** A modified
// client ignores it, and it would not matter if it did not: the endpoint the
// ticket names is the device's persistent iroh endpoint (DESIGN.md §9.1 puts it
// in `keys/endpoint.key`, rotatable but not per-offer), and the workspace id is
// unchanging. Anyone who kept the token can extract both and dial anyway. The
// expiry is what stops a stale link from being *followed by mistake* — the
// failure ROADMAP's "an invitation posted in a chat log is a permanent backdoor"
// names — and nothing stronger.
//
// Reuse: unlimited, within the window. DESIGN.md §9.5 already concedes that
// single-use "is not enforceable without an online authority", and at v0.1.0 not
// even §9.5's advisory `max_uses` can be approximated, because counting
// redemptions needs a membership view to count them in. So the honest answer is
// that an offer is a bearer token with an expiry, and the only number it carries
// is that expiry.
//
// Revocation: **there is none.** A device that redeemed an offer before it
// expired is a peer with full read and write on that workspace, permanently, and
// nothing in this release withdraws it:
//
//   - there is no `auth.revoke` reducer, so the operation that would do it is
//     quarantined by every replica in this release (DESIGN.md §10.2);
//   - a *local* refusal to connect would be worse than nothing, because the
//     device keeps its complete copy and reaches the workspace through any third
//     peer — so a block would report a protection that does not exist;
//   - and there is no membership history, so "who let this device in" is
//     answerable only from what the minting side chose to write down locally.
//
// The remedy at v0.1.0 is the blunt one: stop using that workspace and make
// another. Saying so is the point of this milestone. Implying anything softer
// would be the worst possible outcome of it — a design partner would treat 0.1.0
// as if revocation existed, and find out otherwise at the moment it mattered.
//
// # What the minting side sees
//
// At the moment of minting: the offer's [OfferID], its [Offer.Fingerprint], and
// its expiry. After that, nothing about the offer.
//
// A redemption is invisible as such. What appears is a new entry in
// `(*sync.Engine).Peers()` — and therefore in the inspector's peers panel
// (DESIGN.md §14.5) — identified by the joining device's replica id, with no link
// back to the offer that let it in. So "a device joined" is observable and "which
// invitation admitted it" is not, which is the exact inverse of DESIGN.md §9.5's
// promise that every enrollment lands in `membership_history` carrying its
// `invite_id`. That promise needs the `auth.enroll` reducer, and the reducer is
// v0.2.0.
//
// A caller that wants the list — "these are the offers I handed out" — has to
// write it down itself, and should be told that its list is a note rather than a
// record: it cannot say which entries were used, and a device that copied the
// token can redeem an entry the list shows as untouched.
//
// # Why this is not `allons-invite:v1:`
//
// DESIGN.md §9.5 spells that string, and its payload is the capability keypair
// above. A v0.1.0 token that carried no role, no issuer certificate and no
// admin signature under the same name would be a different payload behind a
// shipped string — the one edit local/vocabulary.go says is never allowed —
// and a v0.2.0 build parsing it would read our fields as theirs.
//
// [Scheme] is a separate name for a separate thing, and it is deliberately *not*
// frozen vocabulary. Nothing here enters an operation, an envelope, or a HELLO
// frame: an offer is consumed once, at pairing time, and leaves no trace in any
// workspace's history. So v0.2.0 may delete this format outright when §9.5's
// invitations land, and no log anywhere needs migrating. That is the one genuine
// freedom this milestone has, and it comes from exactly the same fact that makes
// everything else here hard.
package pairing

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
	"lukechampine.com/blake3"
)

// Scheme and Version name the token format. They are printed together as a
// prefix so that a string in a chat log is identifiable as an allons pairing
// offer without being decoded, and so that a future format is a new version
// rather than a silent reinterpretation of this one.
const (
	// Scheme is the URI-ish prefix.
	Scheme = "allons-pair"
	// Version is this format's version. [Parse] refuses any other, by name.
	Version = "v1"
)

// prefix is what an encoded offer starts with.
const prefix = Scheme + ":" + Version + ":"

// DefaultLifetime is how long a minted offer is honoured, matching
// DESIGN.md §9.5's default expiry for the invitation this stands in for.
//
// Twenty-four hours is chosen for the same reason there: it is long enough to
// cover "I will set up the other laptop this evening" and short enough that a
// link forgotten in a message thread is dead before it is rediscovered.
const DefaultLifetime = 24 * time.Hour

// MaxLifetime caps what [Mint] will issue.
//
// DESIGN.md §9.5 says admins "must opt into longer" than the default, which
// presumes a role that can be asked. There are no roles at v0.1.0, so the cap
// stands in for the missing authority: a week is long enough for any legitimate
// setup and short enough that an offer cannot quietly become permanent. Without
// membership there is nothing behind it but this constant — which is precisely
// why the constant is small.
const MaxLifetime = 7 * 24 * time.Hour

// Limits on what [Parse] will accept from a pasted string. They exist because
// the input is untrusted and arrives before anything has been authenticated:
// DESIGN.md §13.4 lists `FuzzInviteParse` for this decoder's successor, and the
// property it asserts — no panic, no unbounded allocation — needs a bound to
// assert against.
const (
	// MaxNameLen bounds the workspace name an offer carries.
	MaxNameLen = 128
	// MaxTicketLen bounds the transport ticket. An iroh ticket with a relay URL
	// and a handful of direct addresses is a few hundred bytes; this leaves room
	// for a device with many interfaces without leaving room for a payload.
	MaxTicketLen = 4096
	// MaxEncodedLen bounds the whole token before any of it is decoded, so a
	// hostile paste costs a length check rather than a base32 allocation.
	MaxEncodedLen = 16 << 10
)

// formatByte is the first byte of the decoded body, and a second guard on the
// version.
//
// The prefix is what a human sees and the byte is what the decoder checks. Both,
// because they fail differently: a mistyped prefix is a paste that lost its
// beginning, and a wrong format byte is a payload that came from somewhere else
// entirely.
const formatByte = 1

// checksumLen is how much of the body digest is appended.
//
// Eight bytes, and it is a *transcription* check, not integrity: the digest is
// unkeyed, so anyone can recompute it over an altered body. What it buys is that
// a truncated or mangled paste fails as "this is not a whole offer" instead of
// dialing a garbage endpoint or trusting a corrupted expiry — the two ways a
// half-copied token turns into a confusing bug report rather than an error.
const checksumLen = 8

// domain separates this digest from every other BLAKE3 use in the framework.
const domain = "allons.pairing.offer.v1"

// encoding is base32 without padding, matching the shape DESIGN.md §9.5 uses for
// an invitation.
//
// Base32 rather than base64 because these strings are read aloud, retyped, and
// pasted through software that helpfully capitalises things: the alphabet has no
// case pairs to confuse and no characters a chat client turns into markup.
// [Parse] upper-cases before decoding, so a token that arrived lower-cased still
// works.
var encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// OfferID identifies one minted offer.
//
// It exists so the minting side can keep a list — "these are the three offers I
// handed out, and this is when each stops being honoured". That is the v0.1.0
// stand-in for DESIGN.md §9.5's much better answer, where every enrollment lands
// in `membership_history` carrying its `invite_id` and "who let this device in"
// is answerable from the replicated log. Here it is answerable only from
// whatever the minting device wrote down, which is a local note and not a
// record.
type OfferID [16]byte

// String renders the identifier as lower-case base32, short enough to name in a
// sentence.
func (id OfferID) String() string { return strings.ToLower(encoding.EncodeToString(id[:])) }

// Short is the first four bytes, matching how every other identifier is
// abbreviated in a log line (DESIGN.md §14.2).
func (id OfferID) Short() string { return strings.ToLower(encoding.EncodeToString(id[:4])) }

// IsZero reports whether the identifier is unset.
func (id OfferID) IsZero() bool { return id == OfferID{} }

// Offer is a pairing offer: everything a second device needs in order to reach
// the first and replicate one workspace with it.
type Offer struct {
	// ID names this offer, for the minting side's own records.
	ID OfferID

	// Workspace is the workspace to replicate. It is also, at v0.1.0, the whole
	// access check — see the package comment.
	Workspace oplog.WorkspaceID

	// Name is the workspace's display name, so a joining device has something to
	// show a user before any operation has arrived. It is advisory: the workspace
	// is identified by Workspace, and two devices may legitimately call it
	// different things.
	Name string

	// Ticket is the transport's own shareable address, opaque here. Only the
	// transport that minted one parses it (DESIGN.md §9.5), which is why this
	// package carries the bytes and never inspects them.
	Ticket transport.Ticket

	// NotAfter is when this offer stops being honoured, truncated to the
	// millisecond by the encoding.
	NotAfter time.Time
}

// Options configures [Mint].
type Options struct {
	// Name is the workspace's display name for the joining device.
	Name string
	// Lifetime is how long the offer is honoured. Zero means [DefaultLifetime];
	// anything above [MaxLifetime] is refused rather than clamped, because
	// silently shortening an expiry a caller asked for would make the offer
	// stop working at a moment nobody chose.
	Lifetime time.Duration
	// Now overrides the clock, for tests.
	Now func() time.Time
}

// Errors this package returns. They are distinguishable because the three mean
// different things to whoever pasted the string: malformed is "that is not an
// offer", expired is "that was an offer yesterday", and the workspace mismatch
// is "that is an offer for something else you are not part of".
var (
	// ErrMalformed means the string is not a well-formed offer of this version.
	ErrMalformed = errors.New("pairing: not a well-formed pairing offer")
	// ErrExpired means the offer's NotAfter has passed.
	ErrExpired = errors.New("pairing: this pairing offer has expired")
	// ErrOtherWorkspace means the offer names a workspace this device is not
	// replicating.
	ErrOtherWorkspace = errors.New("pairing: the offer is for another workspace")
)

// Mint builds an offer for one workspace at one transport ticket.
//
// It does not reach the network and does not talk to a workspace: the caller has
// already asked its transport for a ticket, and that call is the only thing that
// knows how this device is reachable. Keeping Mint pure is what lets the token
// format be tested, fuzzed, and reasoned about without an endpoint.
func Mint(ws oplog.WorkspaceID, ticket transport.Ticket, o Options) (Offer, error) {
	if ws.IsZero() {
		return Offer{}, errors.New("pairing: cannot mint an offer for the zero workspace")
	}
	if ticket == "" {
		return Offer{}, errors.New("pairing: cannot mint an offer with no transport ticket — " +
			"ask the transport for one with Transport.Ticket first")
	}
	if len(ticket) > MaxTicketLen {
		return Offer{}, fmt.Errorf("pairing: the transport ticket is %d bytes, over the %d-byte limit",
			len(ticket), MaxTicketLen)
	}
	if len(o.Name) > MaxNameLen {
		return Offer{}, fmt.Errorf("pairing: the workspace name is %d bytes, over the %d-byte limit",
			len(o.Name), MaxNameLen)
	}
	life := o.Lifetime
	if life == 0 {
		life = DefaultLifetime
	}
	if life < 0 {
		return Offer{}, errors.New("pairing: a negative lifetime would mint an offer that is already expired")
	}
	if life > MaxLifetime {
		return Offer{}, fmt.Errorf("pairing: a %s lifetime is over the %s ceiling — "+
			"an offer is a bearer token with no revocation at v0.1.0, so the ceiling is the only "+
			"thing bounding it (see DESIGN.md §9.5)", life, MaxLifetime)
	}

	now := time.Now
	if o.Now != nil {
		now = o.Now
	}

	var id OfferID
	if _, err := rand.Read(id[:]); err != nil {
		// An identifier drawn from a broken RNG would collide with another
		// offer's, and the minting side's list is the only record this release
		// has of what was handed out. Refusing beats keeping a list that cannot
		// tell two offers apart.
		return Offer{}, fmt.Errorf("pairing: draw an offer id: %w", err)
	}
	return Offer{
		ID:        id,
		Workspace: ws,
		Name:      o.Name,
		Ticket:    ticket,
		NotAfter:  now().Add(life).UTC().Truncate(time.Millisecond),
	}, nil
}

// Expired reports whether the offer's window has closed.
func (o Offer) Expired(now time.Time) bool { return !now.Before(o.NotAfter) }

// Fingerprint is a short digest of the offer, for a human comparing two strings
// — over the phone, or against what the other device says it minted.
//
// It covers the workspace, the ticket and the expiry, so two offers that differ
// in any of the three read differently. It is not a signature: it authenticates
// nothing and cannot, for the reason the package comment gives.
func (o Offer) Fingerprint() string {
	h := blake3.New(32, nil)
	h.Write([]byte(domain + ".fingerprint"))
	h.Write(o.Workspace[:])
	h.Write([]byte(o.Ticket))
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(o.NotAfter.UnixMilli()))
	h.Write(buf[:])
	sum := h.Sum(nil)
	return strings.ToLower(encoding.EncodeToString(sum[:5]))
}

// String is the encoded offer: the whole pasteable token.
func (o Offer) String() string { return o.Encode() }

// Encode renders the offer as one string.
//
// The layout is fixed and length-prefixed rather than self-describing, because
// every field is mandatory and a decoder that skipped unknown fields would be
// tolerating exactly the corruption the checksum is there to catch.
//
//	1  format byte
//	32 workspace id
//	16 offer id
//	8  not_after, unix milliseconds, big endian
//	2  name length, big endian, then the name
//	2  ticket length, big endian, then the ticket
//	8  BLAKE3(domain ‖ everything above), truncated
func (o Offer) Encode() string {
	body := make([]byte, 0, 1+32+16+8+2+len(o.Name)+2+len(o.Ticket)+checksumLen)
	body = append(body, formatByte)
	body = append(body, o.Workspace[:]...)
	body = append(body, o.ID[:]...)
	body = binary.BigEndian.AppendUint64(body, uint64(o.NotAfter.UnixMilli()))
	body = binary.BigEndian.AppendUint16(body, uint16(len(o.Name)))
	body = append(body, o.Name...)
	body = binary.BigEndian.AppendUint16(body, uint16(len(o.Ticket)))
	body = append(body, o.Ticket...)
	body = append(body, checksum(body)...)
	return prefix + strings.ToLower(encoding.EncodeToString(body))
}

func checksum(body []byte) []byte {
	h := blake3.New(32, nil)
	h.Write([]byte(domain))
	h.Write(body)
	return h.Sum(nil)[:checksumLen]
}

// Parse decodes a token.
//
// It does not check the expiry. Displaying an expired offer is a legitimate
// thing to want — "this one died yesterday" is the most useful sentence the CLI
// prints — and a decoder that refused would collapse that into "this is not an
// offer", which sends the reader looking for a typo. [Redeem] enforces the
// window; [Offer.Expired] reports it.
//
// Every failure is wrapped in [ErrMalformed] and also says which part failed,
// because the two audiences differ: a caller branches on the sentinel and a
// human needs to know whether the paste was truncated or was never an offer at
// all (DESIGN.md §14.6).
func Parse(s string) (Offer, error) {
	s = strings.TrimSpace(s)
	if len(s) > MaxEncodedLen {
		return Offer{}, fmt.Errorf("%w: it is %d characters, over the %d-character limit",
			ErrMalformed, len(s), MaxEncodedLen)
	}
	// The prefix is matched case-insensitively for the same reason the body is
	// upper-cased below: a token that survived a chat client's autocapitalise is
	// still the token that was minted.
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		if v, _, ok := otherVersion(s); ok {
			return Offer{}, fmt.Errorf("%w: it is an %s:%s offer and this build reads %s:%s",
				ErrMalformed, Scheme, v, Scheme, Version)
		}
		return Offer{}, fmt.Errorf("%w: it does not begin with %q", ErrMalformed, prefix)
	}

	raw, err := encoding.DecodeString(strings.ToUpper(s[len(prefix):]))
	if err != nil {
		return Offer{}, fmt.Errorf("%w: the body is not base32 — the paste is probably incomplete",
			ErrMalformed)
	}

	const fixed = 1 + 32 + 16 + 8 + 2
	if len(raw) < fixed+2+checksumLen {
		return Offer{}, fmt.Errorf("%w: the body is %d bytes, too short to be an offer",
			ErrMalformed, len(raw))
	}
	body, sum := raw[:len(raw)-checksumLen], raw[len(raw)-checksumLen:]
	if got := checksum(body); string(got) != string(sum) {
		return Offer{}, fmt.Errorf("%w: its checksum does not match, so some of it was lost or "+
			"changed in transit", ErrMalformed)
	}
	if body[0] != formatByte {
		return Offer{}, fmt.Errorf("%w: its format byte is %d and this build reads %d",
			ErrMalformed, body[0], formatByte)
	}

	var o Offer
	p := body[1:]
	copy(o.Workspace[:], p[:32])
	copy(o.ID[:], p[32:48])
	o.NotAfter = time.UnixMilli(int64(binary.BigEndian.Uint64(p[48:56]))).UTC()
	p = p[56:]

	name, p, err := field(p, MaxNameLen, "workspace name")
	if err != nil {
		return Offer{}, err
	}
	o.Name = string(name)
	ticket, p, err := field(p, MaxTicketLen, "transport ticket")
	if err != nil {
		return Offer{}, err
	}
	o.Ticket = transport.Ticket(ticket)

	if len(p) != 0 {
		return Offer{}, fmt.Errorf("%w: it has %d bytes after its last field", ErrMalformed, len(p))
	}
	if o.Workspace.IsZero() {
		return Offer{}, fmt.Errorf("%w: it names the zero workspace", ErrMalformed)
	}
	if o.Ticket == "" {
		return Offer{}, fmt.Errorf("%w: it carries no transport ticket, so there is nothing to dial",
			ErrMalformed)
	}
	return o, nil
}

// field reads one length-prefixed value, refusing a length that overruns the
// buffer or the limit. Both checks are here rather than at the call site so that
// no caller can forget one — an unchecked 16-bit length is a 64 KiB allocation
// from a string somebody pasted.
func field(p []byte, limit int, what string) (value, rest []byte, err error) {
	if len(p) < 2 {
		return nil, nil, fmt.Errorf("%w: it ends before its %s", ErrMalformed, what)
	}
	n := int(binary.BigEndian.Uint16(p[:2]))
	p = p[2:]
	if n > limit {
		return nil, nil, fmt.Errorf("%w: its %s is %d bytes, over the %d-byte limit",
			ErrMalformed, what, n, limit)
	}
	if len(p) < n {
		return nil, nil, fmt.Errorf("%w: its %s is cut short", ErrMalformed, what)
	}
	return p[:n], p[n:], nil
}

// otherVersion recognises a token of this scheme at some other version, so that
// a future format produces "this build reads v1" rather than "that is not an
// offer". Being able to say which is the difference between telling a user to
// update and telling them they mistyped.
func otherVersion(s string) (version, body string, ok bool) {
	if len(s) <= len(Scheme)+1 || !strings.EqualFold(s[:len(Scheme)+1], Scheme+":") {
		return "", "", false
	}
	rest := s[len(Scheme)+1:]
	v, b, found := strings.Cut(rest, ":")
	if !found || v == "" {
		return "", "", false
	}
	return v, b, true
}

// ── redemption ──────────────────────────────────────────────────────────────

// PeerAdder is the half of the sync engine redemption needs: a ticket goes in, a
// peer the engine will keep trying to reach comes out.
//
// It is an interface rather than a *sync.Engine so that this package does not
// depend on the engine, and so a caller can see from one line exactly how much
// authority redemption has. It has one method, and that method cannot write to
// the log, cannot grant anything, and cannot be undone — which is the accurate
// summary of what joining is at v0.1.0.
//
// [*sync.Engine] satisfies it (DESIGN.md §3.6).
type PeerAdder interface {
	AddPeer(ctx context.Context, ticket transport.Ticket) error
}

// Redeem accepts an offer: it checks the window and the workspace, then makes
// the offer's device a peer of this one.
//
// local is this device's workspace identifier, and the check against it is local
// courtesy rather than security — the handshake refuses a mismatched workspace
// anyway (local/sync/handshake.go), and refuses it *hard*, on the semantic
// backoff budget of DESIGN.md §8.3, which is a peer that retries every half hour
// and a UI that says "incompatible". Catching it here instead costs no dial and
// produces a sentence naming both workspaces.
//
// After this returns the engine will dial, handshake, and converge on its own
// schedule; nothing about pairing is synchronous. What it does *not* do is
// record anything: there is no operation to emit, which is the whole of
// "single implicit editor role". Everyone who reaches a workspace at v0.1.0 may
// write to it, and no log anywhere says when they arrived.
func Redeem(ctx context.Context, e PeerAdder, o Offer, local oplog.WorkspaceID, now time.Time) error {
	if o.Expired(now) {
		return fmt.Errorf("%w: it stopped being honoured at %s, %s ago",
			ErrExpired, o.NotAfter.Format(time.RFC3339), now.Sub(o.NotAfter).Round(time.Second))
	}
	if !local.IsZero() && o.Workspace != local {
		return fmt.Errorf("%w: the offer is for workspace %s and this one is %s",
			ErrOtherWorkspace, o.Workspace.Short(), local.Short())
	}
	if err := e.AddPeer(ctx, o.Ticket); err != nil {
		return fmt.Errorf("pairing: add the offer's device as a peer: %w", err)
	}
	return nil
}
