package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/inspector"
)

// ── allons explain <request-id|op-id> ───────────────────────────────────────

// `allons explain` prints the §14.5 correlation chain from the terminal, so it
// works over SSH and in CI rather than only in a browser. It is the more
// valuable of the two inspector verbs: the chain is what turns a vague report
// into a five-minute fix, because each of its six facts is individually findable
// and finding all six by hand for one request is the afternoon it saves.
//
// Three properties carry it.
//
// **Either identifier.** A developer has whichever one the report gave them: a
// request id from a browser's network tab or a response header, an op id from a
// log line or from a peer. The inspector's route already matches both
// (local/inspector/handler.go), so this command passes the identifier through
// and does not decide which kind it is.
//
// **It works when the chain is partial**, which is the whole point — a partial
// chain is exactly what you have when something broke. Every rung prints, and a
// rung with nothing behind it says what is missing rather than being omitted: a
// 200 with no operation is the failure this is most often reached for, and a
// silently shorter chain would hide it. Chain.Notes carries what the inspector
// could not claim, and those print too.
//
// **The rungs match the browser's.** The panel template renders the same chain
// (local/inspector/panels.html), and two diagnostic surfaces that disagree about
// one request are worse than one surface — so both read the same fields off the
// same JSON, and the terminal adds no fact of its own.

func cmdExplain(e *env, args []string) int {
	c := newFlags(e, "explain")
	c.targeting()
	url := c.String("url", "", "address of a running replica's inspector, instead of the one it recorded")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	id := c.Arg(0)
	if id == "" {
		return u.failWith(&usageError{
			Cause: "allons explain needs a request id or an operation id",
			Action: "Take a request id from a response's X-Allons-Request header or the browser's " +
				"network tab, or an operation id from a log line's op_id.\n" +
				"  `allons inspect ops` lists the recent operations with their ids.",
		}, exitUsage)
	}
	if c.NArg() > 1 {
		// One chain per invocation. Accepting several and printing them
		// interleaved would make the output unparseable for the `--json` case and
		// ambiguous for the human one.
		return u.failWith(&usageError{
			Cause:  fmt.Sprintf("allons explain takes one identifier, got %d", c.NArg()),
			Action: "Run it once per identifier.",
		}, exitUsage)
	}

	rep, err := resolveReplica(c, e, *url)
	if err != nil {
		return failReplica(u, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
	defer cancel()

	// The route answers 404 with the sentence explaining that chains are bounded
	// and in memory; failReplica relays it rather than inventing a second one.
	var answer struct {
		ID     string            `json:"id"`
		Chains []inspector.Chain `json:"chains"`
	}
	if err := rep.get(ctx, inspectorRoute+"/explain/"+id, &answer); err != nil {
		return failReplica(u, err)
	}

	if u.asJSON {
		fields := map[string]any{
			"id": id, "url": rep.url(inspectorRoute), "chains": answer.Chains, "exit": exitOK,
		}
		if rep.name != "" {
			fields["replica"] = rep.name
		}
		u.emit("explain", fields)
		return exitOK
	}
	for i, chain := range answer.Chains {
		if i > 0 {
			fmt.Fprintln(u.out)
		}
		fmt.Fprint(u.out, renderChain(u, chain))
	}
	return exitOK
}

// renderChain lays out one chain as DESIGN.md §14.5 draws it: the request, then
// one rung per stage, then whatever the chain could not claim.
//
// The rungs are fixed rather than derived from what is present. An absent stage
// is the interesting case — a request that committed nothing, a commit that
// notified nobody, a response with no echo verdict — and a chain that simply
// omitted those lines would read as a shorter, healthier chain.
func renderChain(u *ui, c inspector.Chain) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s → %d in %s%s%s\n",
		or(c.Method, "?"), or(c.Path, "?"), c.Status, took(c.Duration), sep, or(c.Request, "no request id"))

	rungs := []kv{
		{"workspace", or(ids(u, c.Workspace), "none was active, so nothing here authored an operation")},
		// Authorization is a rung §14.5 draws and this build does not have: there
		// is one implicit editor role until roles and capability certificates
		// arrive (DESIGN.md §9, ROADMAP 0.2.0). Printing the rung with that
		// sentence is honest; omitting it would imply the check happened.
		{"authorized", "single implicit editor role at v0.1.0 — roles and capability " +
			"certificates arrive at v0.2.0"},
	}

	if len(c.Ops) == 0 {
		rungs = append(rungs, kv{"committed", "no operation is attributed to this request"})
	}
	for _, op := range c.Ops {
		state := "applied"
		if !op.Applied {
			state = "quarantined"
		}
		rungs = append(rungs, kv{"committed", fmt.Sprintf("op %s kind=%s seq=%d hlc=%s %s",
			opID(u, op), op.Kind, op.Seq, hlcAt(op), state)})
	}

	if len(c.Notices) == 0 {
		rungs = append(rungs, kv{"notified", "no change event carrying this request id was delivered"})
	}
	for _, n := range c.Notices {
		entities := make([]string, 0, len(n.Entities))
		for _, ent := range n.Entities {
			entities = append(entities, ids(u, ent))
		}
		line := fmt.Sprintf("%s entities=[%s] fields=[%s]",
			n.Topic, strings.Join(entities, " "), strings.Join(n.Fields, ","))
		if n.NoOrigin {
			// §11.3: without an origin the bus cannot suppress an echo, so the
			// event drives a refresh the response already rendered. That is a
			// visible flicker rather than a bug, and it is worth naming.
			line += " · no origin, so the bridge cannot suppress it (§11.3)"
		}
		rungs = append(rungs, kv{"notified", line})
	}

	if len(c.Effects) == 0 {
		rungs = append(rungs, kv{"effects", "none queued"})
	}
	for _, ef := range c.Effects {
		line := fmt.Sprintf("%s %s attempts=%d", ef.Effect, ef.State, ef.Attempts)
		if ef.Scope != "" {
			line += " (" + ef.Scope + ")"
		}
		if ef.LastError != "" {
			line += " · " + ef.LastError
		}
		rungs = append(rungs, kv{"effects", line})
	}

	rungs = append(rungs, kv{"echo", echoVerdict(c.Echo)})
	for _, note := range c.Notes {
		rungs = append(rungs, kv{"note", note})
	}
	b.WriteString(renderRungs(rungs))
	return b.String()
}

// echoVerdict explains the response's verdict on its own change event. A missing
// refresh in the UI is almost always a suppress that should have been a dispatch
// (DESIGN.md §11.3), so the word alone is not the answer.
func echoVerdict(echo string) string {
	switch echo {
	case "suppress":
		return "suppress — this response rendered committed state, so the bridge held its own event (§11.3)"
	case "dispatch":
		return "dispatch — the event drives the refresh"
	case "":
		return "no verdict on the response, so the bridge decided for itself"
	default:
		return echo
	}
}

// took renders a duration, in microseconds below a millisecond. "0ms" reads as
// "not measured", which is the one thing a timing on a diagnostic must not do.
//
// The duration is the whole request, handler and commit included — not the
// commit duration §14.5 asks for. It is labelled `in` rather than `committed in`
// for that reason; see docs/deferred.md.
func took(d time.Duration) string {
	switch {
	case d <= 0:
		return "an unmeasured time"
	case d < time.Millisecond:
		return strconv.FormatInt(d.Microseconds(), 10) + "µs"
	case d < time.Second:
		return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 1, 64) + "ms"
	default:
		return d.Round(time.Millisecond).String()
	}
}

// renderRungs lays the chain out as the tree DESIGN.md §14.5 draws, with the
// last rung closing it. The label column is the same width renderKV uses, so a
// chain and a `schema explain` block stack without re-aligning.
func renderRungs(rungs []kv) string {
	width := kvWidth
	for _, r := range rungs {
		if len(r.Key) > width {
			width = len(r.Key)
		}
	}
	indent := 2 + 2 + width + 2
	var b strings.Builder
	for i, r := range rungs {
		branch := "├"
		if i == len(rungs)-1 {
			branch = "└"
		}
		lines := wrap(r.Value, max(kvWrap-indent, 32))
		fmt.Fprintf(&b, "  %s %-*s  %s\n", branch, width, r.Key, lines[0])
		for _, cont := range lines[1:] {
			fmt.Fprintf(&b, "%s%s\n", strings.Repeat(" ", indent), cont)
		}
	}
	return b.String()
}

// ── allons schema explain <field> ───────────────────────────────────────────

// `allons schema explain <field>` answers the one question that is expensive
// to get wrong: which CRDT kind fits, and what the alternatives cost
// (DESIGN.md §17). Changing a field's kind after release is a versioned
// migration of everyone's data and the generator refuses it, so the cost of
// the wrong choice is paid months later by someone else.
//
// The `instead` clause names the concrete data loss rather than a generality.
// "lww is not appropriate for sets" teaches nothing; "the later write wins and
// the other device's additions are lost" is a thing a developer can picture
// happening to a user.

// kindAdvice is the four-line answer.
type kindAdvice struct {
	// Suggested is the kind the field's Go type calls for.
	Suggested local.Kind
	// Why is one clause, opening with the Go type that drove the suggestion.
	Why string
	// Instead names what the most tempting alternative would actually lose.
	Instead string
	// Also lists the other kinds worth knowing about for this shape of field.
	Also string
}

// adviseKind derives the suggestion from the field's Go type. Where a type
// admits more than one kind — bool is both a flag and a tombstone, int64 is
// both a value and a counter — the declared tag disambiguates and the other
// reading moves into Instead.
func adviseKind(f local.Field) kindAdvice {
	switch suggestKind(f) {
	case local.KindID:
		return kindAdvice{
			Suggested: local.KindID,
			Why:       f.GoType + " — the primary key, assigned once by the operation that creates the entity",
			Instead: "lww makes the key itself mergeable; two devices editing the same entity would " +
				"race to rename it, and every reference to the old value would resolve to nothing",
			Also: "nothing — a model has exactly one id field",
		}
	case local.KindORSet:
		return kindAdvice{
			Suggested: local.KindORSet,
			Why:       f.GoType + " — concurrent additions from two devices both survive",
			Instead: "lww replaces the whole slice; the later write wins and the " +
				"other device's additions are lost",
			Also: "counter (numeric totals), tombstone (soft delete)",
		}
	case local.KindCounter:
		return kindAdvice{
			Suggested: local.KindCounter,
			Why:       f.GoType + " — increments commute, so two devices adding to the same total both count",
			Instead: "lww stores the total itself; two devices each recording +1 while offline " +
				"converge on +1, and one of the increments is gone",
			Also: "lww (a number you set rather than accumulate)",
		}
	case local.KindTombstone:
		return kindAdvice{
			Suggested: local.KindTombstone,
			Why:       f.GoType + " — a soft delete, merged as last-writer-wins with delete taking an exact tie",
			Instead: "removing the row outright discards the merge; a peer that edited it while " +
				"offline re-creates the entity carrying only its own changes, and every other " +
				"device's edits to it are gone",
			Also: "lww (an ordinary flag), orset (membership rather than a flag)",
		}
	case local.KindBlob:
		return kindAdvice{
			Suggested: local.KindBlob,
			Why:       f.GoType + " — the attachment is addressed by content hash, and only the hash replicates",
			Instead: "lww on the bytes puts the whole file in every operation; a 3 MB image becomes " +
				"a 3 MB op that every peer must accept before anything else syncs",
			Also: "lww (a path or URL your application resolves itself)",
		}
	case local.KindCreated:
		return kindAdvice{
			Suggested: local.KindCreated,
			Why:       f.GoType + " — set once, from the clock of the operation that created the entity",
			Instead: "lww lets a later write move the creation time, so an \"oldest first\" list " +
				"silently reorders itself after an unrelated edit",
			Also: "updated (the newest operation's clock)",
		}
	case local.KindUpdated:
		return kindAdvice{
			Suggested: local.KindUpdated,
			Why:       f.GoType + " — the maximum clock of every operation applied to the entity",
			Instead: "lww stores whatever the caller passes, so two devices disagree about which " +
				"edit was last and the same list sorts differently on each of them",
			Also: "created (the creating operation's clock)",
		}
	case local.KindCustom:
		return kindAdvice{
			Suggested: local.KindCustom,
			Why:       f.GoType + " — merged by a hand-written reducer declared with +allons:op",
			Instead: "lww takes the later write whole, so whatever structure the value encodes is " +
				"replaced rather than merged and one device's contribution is dropped",
			Also: "orset (set semantics), counter (numeric totals)",
		}
	default:
		return lwwAdvice(f)
	}
}

// lwwAdvice is the register case, whose most tempting alternative depends on
// what the scalar is: a set for a string, a counter for a number, a hard
// delete for a flag.
func lwwAdvice(f local.Field) kindAdvice {
	a := kindAdvice{
		Suggested: local.KindLWW,
		Why:       f.GoType + " — a scalar holds one value, and the later of two writes should win",
		Instead: "orset keeps every concurrent value, so a field edited on two devices renders " +
			"as two values rather than as the newer one",
		Also: "custom (a hand-written merge), tombstone (soft delete)",
	}
	switch {
	case isNumeric(f.GoType):
		a.Instead = "counter accumulates increments instead of storing a value, so a number you " +
			"assign would report how many times it was assigned"
		a.Also = "counter (running totals), custom (a hand-written merge)"
	case f.GoType == "bool":
		a.Why = f.GoType + " — a flag holds one value, and the later of two writes should win"
		a.Instead = "a hard delete in place of a flag discards the merge; a device that edited " +
			"the entity while offline brings it back carrying only its own changes"
		a.Also = "tombstone (soft delete, where delete wins a tie)"
	}
	return a
}

// suggestKind maps a Go type to the kind it calls for. The declared tag only
// breaks ties the type genuinely leaves open — a bool that is a tombstone, an
// int64 that is a counter, an HLC that is created rather than updated — so the
// suggestion still comes from the type rather than echoing the author back.
func suggestKind(f local.Field) local.Kind {
	switch {
	case f.GoType == "local.ID":
		return local.KindID
	case f.GoType == "local.Blob":
		return local.KindBlob
	case strings.HasPrefix(f.GoType, "[]"):
		return local.KindORSet
	case f.GoType == "local.HLC":
		if f.Kind == local.KindCreated {
			return local.KindCreated
		}
		return local.KindUpdated
	case f.Kind == local.KindCustom:
		return local.KindCustom
	case f.GoType == "bool" && f.Kind == local.KindTombstone:
		return local.KindTombstone
	case isNumeric(f.GoType) && f.Kind == local.KindCounter:
		return local.KindCounter
	default:
		return local.KindLWW
	}
}

// isNumeric reports whether a Go type is one a counter could accumulate.
func isNumeric(goType string) bool {
	switch goType {
	case "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64",
		"float32", "float64":
		return true
	}
	return false
}

// ── rendering ───────────────────────────────────────────────────────────────

// kvWidth is the width of a key column in an aligned block. It is the length
// of "suggested", the longest label in DESIGN.md §17's rendering of
// `schema explain`, and every other block in the CLI matches it so that two
// commands' output stack without re-aligning.
const kvWidth = 9

// kvWrap is the column an aligned block wraps at.
const kvWrap = 76

// kv is one label and its value.
type kv struct {
	Key   string
	Value string
}

// renderKV lays out an aligned block: two spaces, the label padded to the
// widest key, two spaces, then the value wrapped with its continuation lines
// under the value column.
func renderKV(rows []kv) string {
	width := kvWidth
	for _, r := range rows {
		if len(r.Key) > width {
			width = len(r.Key)
		}
	}
	indent := 2 + width + 2
	var b strings.Builder
	for _, r := range rows {
		lines := wrap(r.Value, kvWrap-indent)
		fmt.Fprintf(&b, "  %-*s  %s\n", width, r.Key, lines[0])
		for _, cont := range lines[1:] {
			fmt.Fprintf(&b, "%s%s\n", strings.Repeat(" ", indent), cont)
		}
	}
	return b.String()
}

// wrap greedily breaks s at spaces to at most width columns. It always
// returns at least one line, so callers never index into an empty slice.
func wrap(s string, width int) []string {
	words := strings.Fields(s)
	if len(words) == 0 {
		return []string{""}
	}
	lines := []string{words[0]}
	for _, w := range words[1:] {
		last := len(lines) - 1
		// Measured in runes: an em dash is one column and three bytes, and
		// wrapping on byte length would break these lines early.
		if len([]rune(lines[last]))+1+len([]rune(w)) <= width {
			lines[last] += " " + w
			continue
		}
		lines = append(lines, w)
	}
	return lines
}
