# Cookbook — identity: roles, invitations, revocation

*Ships with v0.2.0, the release that implements DESIGN.md §9.*

This is the working half of identity. Every Go block below is quoted verbatim
from `localtest/cookbook_identity_test.go`, which compiles in CI and, unlike a
document, **runs**: `TestCookbookIdentityWalkthrough` performs this page in order
against real replicas of one workspace and asserts the outcome each sentence
claims. A step that stopped working would fail the build rather than mislead a
reader.

Read [What this cannot do](#what-this-cannot-do) before you design a joining
flow around any of it. Four things a reader would reasonably assume are not true
at v0.2.0, and the shortest of them is this: **there is no supported way to join
a workspace.**

---

## The model, in four sentences

A **capability** is conferred on a *device*, never on a person. DESIGN.md §9.1
keeps the human and the device apart, so revoking one laptop says nothing about
the same person's phone, and the subject of every call below is a
`local.ReplicaID`.

A capability is one of four **roles** — `reader`, `editor`, `admin`, `owner` —
ordered, so `admin` can do everything `editor` can.

Every membership change is an **ordinary replicated operation**. `Grant` does not
write a `members` row; it emits an `auth.grant` through the same signing,
authorizing and reducing path a note update takes. A membership change made here
and one relayed by a peer are the same event, which is what makes them converge.

Authorization is evaluated **at the operation's own HLC** and never against a
clock (§9.3 rule 5). That is why two replicas reach the same verdict about the
same operation forever, and why "expired" on a panel means *below the newest
operation this replica holds* rather than *before now*.

---

## Conferring a role

The founder of a workspace is its owner: a self-signed `auth.grant` as operation
1 of its own log, which is the root of the trust chain by construction. Every
other capability descends from it.

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookGrant(ctx context.Context, ws *local.Workspace, device local.ReplicaID) error {
	return ws.Grant(ctx, device, auth.RoleEditor)
}
```

There is no permission check in your code. `Grant` emits a grant, and the
pipeline answers "may this device confer that" in the one place that answers it
for every operation. A caller whose role does not reach `auth.grant` gets the
refusal an unauthorized peer's grant would get, and the transaction rolls back.

Raising a role is a second grant:

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookPromote(ctx context.Context, ws *local.Workspace, device local.ReplicaID) error {
	return ws.Grant(ctx, device, auth.RoleAdmin)
}
```

**Lowering one is not.** A grant conferring less takes nothing away — under
§9.3 rule 2, as ROADMAP settles it, the later HLC wins among grants and rule 2's
lower-role tie-break applies only among grants sharing that HLC. Removing
privilege is a revocation, which beats every grant it covers unconditionally.

## Who holds what

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookWhoIsIn(ctx context.Context, ws *local.Workspace) ([]auth.Member, error) {
	return ws.Members(ctx)
}
```

`members` is a snapshot of the present. A device revoked yesterday has no row in
it, and "was that device authorized to write last week" is a question for the
log — which is exactly why authorization never reads this table.

From a terminal, against a running dev replica:

```
$ allons inspect invites
```

That prints the outstanding invitations *and* the membership they produce,
because they are one question: who is in, and who is on their way in.

---

## Invitations

An invitation is a **delegated capability**: a keypair minted by an admin,
signed by that admin's own capability, carrying the role it confers, an expiry,
an advisory use cap, and the issuing device's transport ticket.

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookMintInvitation(ctx context.Context, ws *local.Workspace) (auth.Invite, error) {
	return ws.Invite(ctx, auth.InviteOptions{
		Role:    auth.RoleEditor,
		Expires: 7 * 24 * time.Hour,
		MaxUses: 1,
		Label:   "Dana's iPad",
	})
}
```

`Invite` emits **no operation**. §9.5 defines no `auth.invite` kind, because the
fact worth replicating is the *enrollment* and not the offer. The invitation is
stored on the issuing device so that device can admit the enrollment that
redeems it.

The returned value's `URL()` is the only copy of the secret half that will ever
exist. The private key is deliberately not stored — a bearer credential sitting
in a file nobody thinks about is worse than an invitation that has to be
re-minted. An invitation whose URL was lost is replaced by minting another.

`MaxUses` is **advisory**, in §9.5's own words: peers refuse enrollments beyond
it "once they have observed that many", which converges but does not prevent a
concurrent overuse. Two devices redeeming a single-use link across a partition
is a case the design names as unresolvable — and see
[What this cannot do](#what-this-cannot-do) for what it costs today.

### Listing and withdrawing

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookOutstandingInvitations(ctx context.Context, ws *local.Workspace) ([]auth.InviteRef, error) {
	return ws.Invites(ctx)
}
```

That returns `auth.InviteRef` and not `auth.Invite`: no public key, no signed
body, no secret. A list of these renders into a page without handing out what it
describes.

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookRevokeInvitation(ctx context.Context, ws *local.Workspace, id auth.InviteID) error {
	return ws.RevokeInvite(ctx, id)
}
```

Revoking an invitation is an ordinary revocation of an ordinary key — a replica
id and an invitation's public key are both 32 bytes of ed25519, and revocation
means the same for both. Enrollments already applied stand: the devices are in,
and expelling one is a revocation naming *it*.

**Only the device that holds the invitation can revoke it.** `invites` does not
replicate, so an owner cannot withdraw an offer another admin issued; the call
returns `ErrNotFound`. The walkthrough test asserts this, so if it ever starts
working, this paragraph fails the build.

## Redeeming one

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookRedeem(ctx context.Context, ws *local.Workspace, url string) error {
	inv, err := auth.ParseInvite(url)
	if err != nil {
		return err
	}
	return ws.Enroll(ctx, inv)
}
```

This is the mechanism's whole reason for existing. The envelope is signed by the
joining device's own replica key, which proves possession of that key and
confers nothing. The payload is signed by the *invitation's* private key, which
is what an admin delegated. A peer holding the invitation checks both halves
from bytes alone, so **no admin needs to be online**.

A public invitation — one without the part of the URL after the `#` — cannot be
redeemed, which is exactly the property that makes it safe to show one.

---

## Revocation

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookRevoke(ctx context.Context, ws *local.Workspace, device local.ReplicaID) error {
	return ws.RevokeDevice(ctx, device, "laptop stolen")
}
```

The reason is prose for the audit record and is never interpreted.

It takes effect **from this transaction's HLC**, so it invalidates nothing the
device already authored. Everything the device writes at or after that HLC is
refused by every replica, including by the revoked device itself once the
revocation reaches it.

### Revocation is not retirement

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookRetire(ctx context.Context, ws *local.Workspace, device local.ReplicaID) error {
	return ws.Retire(ctx, device)
}
```

A retired device's past operations stay valid, because it left rather than being
expelled. What the record unblocks is compaction, which arrives at v0.5.0. A
device may always retire *itself*, whatever role it holds — "I will not be back"
is not a privilege.

### Retroactive re-evaluation

DESIGN.md §9.4 is the stolen laptop: the laptop is taken at T, the admin revokes
at T+1h with `effective_hlc = T`, and a colleague has already applied the
thief's operations from T+30m. The revocation converges on its own — every
replica agrees the device was revoked from T — but the *unwinding* does not.

On applying a revocation whose `effective_hlc` is in the past, the framework runs
a re-evaluation pass: it marks the subject's operations at or above that HLC
`applied = 0`, retains them for audit, and recomputes materialized state by
replaying what remains. The result is the state a replica that never received
those operations would hold.

It runs by itself. There is nothing to call. What there *is* to read is the
honest limitation:

<!-- verify source localtest/cookbook_identity_test.go -->

```go
func cookbookUnrecoverable(ctx context.Context, ws *local.Workspace) ([]local.UnrecoverableRevocation, error) {
	return ws.UnrecoverableRevocations(ctx)
}
```

Below the compaction floor the operations are gone, so a replay cannot
reconstruct anything, and the pass refuses to recompute rather than destroying
history it cannot rebuild. Those cases are recorded, durably, with the operations
they affect — because the condition itself is durable: the operations stay
un-applied, the materialized state still contains their effects, and the two
disagree until somebody with the missing history repairs it. An empty list is the
ordinary answer.

There is a fault-matrix test for the whole sequence:
`localtest/identity_faults_test.go`, `TestFaultMatrixRevokedDeviceKeepsWritingInItsOwnPartition`.

---

## Diagnosing it

`allons inspect invites` prints invitations, members, revoked keys, and — when
there is one — the ownership fork. In a dev build the same information is at
`/_allons/dev/panel/members` and `/_allons/dev/panel/invites`, which additionally
show the ownership chain and, on the peers panel, the machine-readable reason a
peer was refused.

The two questions those panels exist to answer:

* **"Why can that device not write?"** — the members panel, which carries every
  capability's provenance: who conferred it, when, and until when.
* **"Why was that peer refused?"** — the peers panel's refusal table, read from
  DESIGN.md §8.4's durable strike ledger, with the §14.2 reason code and one
  sentence of what to do about it.

---

## What this cannot do

These are recorded gaps, not oversights. A cookbook that let you assume any of
them works would be worse than no cookbook.

### There is no supported way to join a workspace

This is the big one. Two half-mechanisms exist and neither is the whole:

* **Pairing** exchanges addresses so two devices can dial each other. It confers
  **no capability** — and a device with no capability is refused at the
  handshake, so nothing replicates to it at all. The grant that would admit it
  travels over the session being refused. `local/replication_test.go`'s
  `TestPairingAloneDoesNotAdmitADevice` asserts exactly this.
* **Enrollment** confers a capability and needs **the log already there**.
  `Workspace.Enroll` is a method on an open workspace, and a device that cannot
  replicate cannot obtain one.

DESIGN.md §3.1's `App.JoinWorkspace(ctx, invite)` — the call that would create
the database, dial the address in the invitation, replicate, and then enroll —
**does not exist**. Every example on this page therefore redeems an invitation on
a device that already holds a copy of the workspace, which is what the second
walkthrough test demonstrates by name.

### §9.4's retroactive revocation is unreachable from the public API

The mechanism is complete and tested. The *trigger* is not reachable:
`RevokeDevice` takes no HLC, so every revocation this API can issue is effective
from its own transaction and reaches nothing in the past. The stolen laptop is
therefore a scenario the framework handles when the revocation arrives from
somewhere else, and one you cannot cause from an application. DESIGN.md §3.1
spells the signature without an HLC in it, so widening it is a design change
rather than a fix.

### `invites` does not replicate

The invitation table is local. Consequences, in order of how likely they are to
surprise you:

* A third peer that never saw the invitation **cannot verify an enrollment**
  against it and quarantines the enrollment instead. §9.5's "any peer can verify"
  is true of the issuing device and of any device the URL was handed to, and not
  yet of a third one.
* An owner **cannot revoke an invitation** another admin issued.
* Two devices redeeming a `max_uses = 1` link in separate partitions can both be
  admitted, and the replicas **do not converge** on which one is in: each admits
  the enrollment it applied first. `localtest/identity_faults_test.go`'s
  `TestFaultMatrixAnInvitationIsRedeemedTwiceAgainstMaxUsesOne` states that
  property and currently fails, which is what a fault-matrix entry is for.

### Capability expiry has no renewal

An enrollment carries its invitation's `not_after`, and DESIGN specifies no
mechanism that extends one. When the window closes, the device's operations stop
being authorized and the only remedy is a fresh grant or a fresh invitation. That
is also why the founding owner's capability has no expiry at all: an owner with a
window, nobody above them to re-grant, and no renewal is a workspace that locks
itself out on a timer.

Expiry also does not end a *session*. A peer's admission is answered from
replicated membership with no clock consulted, deliberately — a handshake has no
operation and therefore no HLC to evaluate a window at — so a capability that
expires mid-session stops the operations rather than the connection.

---

## Where the rules live

| Question | File |
|---|---|
| The API you call | `local/identity_api.go` |
| The rules, as pure functions | `local/auth/` |
| The reducers that record a change | `local/auth_reduce.go` |
| The membership view a decision is made against | `local/membership.go` |
| §9.4's re-evaluation pass | `local/reevaluate.go` |
| The fault-matrix entries | `localtest/identity_faults_test.go` |
| These examples, compiled and run | `localtest/cookbook_identity_test.go` |
