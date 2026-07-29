package codegen

import (
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/crdt"
)

// The operation layer: what a repository emits, and what a reducer does with it.
//
// Everything in this file is computed once, at generate time, so that the
// emitted reducer holds literal SQL a developer can read and a debugger can
// stop on rather than a table an interpreter walks (DESIGN.md §5.3). The merge
// statements come from local/crdt, whose doc comments own their bind order; the
// two bookkeeping clocks have no builder there because they are not one of the
// four replicated types, so they are assembled below with the same care.
//
// # Why payload field numbers are what they are
//
// A payload field number is a permanent, cross-version identifier in exactly
// the way an operation kind is (DESIGN.md §10.2). Numbers are assigned in the
// order the author declared the fields, skipping the identifier, the two clocks,
// and the delete flag — the identifier is always field 1, the clocks are derived
// from the envelope rather than carried, and the flag has an operation of its
// own. Appending a field to the struct therefore leaves every existing number
// alone, which is what makes the additive-only rule of DESIGN.md §5.3 additive
// on the wire and not merely in SQLite.
//
// Reordering the struct is the dangerous edit, because it renumbers fields
// without changing what any of them mean. [payloadCanonical] exists for that:
// the assignment is mixed into the schema hash, so two builds that number a
// payload differently cannot claim the same hash, and DESIGN.md §10.2's hard
// reject fires instead of one peer silently reading another's title as its body.

// opField is one model field as an operation payload carries it and as the
// reducer merges it. Every spelling the templates need is precomputed here, for
// the same reason genField precomputes its own: a template that has to derive
// anything becomes a template nobody can read.
type opField struct {
	Name string // Go field name, e.g. "Title"
	Kind local.Kind
	Elem string // element type for a set

	// SideConst names the generated constant holding this field's own table,
	// for the kinds that have one. Naming it through the constant rather than a
	// literal is what keeps the emitted statement and the repository's reads
	// pointed at the same table.
	SideConst string

	// Num is the payload field number. For an observed-remove set it is the
	// number of the *add* list, and RemoveNum is the removes'.
	Num       int
	RemoveNum int

	// PayloadType is the field's type inside Payload. Every value-carrying
	// field is a pointer, because absence has to be distinguishable from a
	// value that happens to be the type's zero: clearing a title and not
	// touching one are different operations, and a payload that could not tell
	// them apart would make the first unrepresentable.
	PayloadType string

	// Wire is the wire type this field's tag must carry. The decoder checks it
	// before it reads a single byte of the value, so a tag naming the right
	// field with the wrong shape is a malformed payload rather than a misparse.
	Wire string

	// Encode is the append call the encoder emits, minus the `b = ` prefix.
	Encode string
	// Decode is the body of the decoder's case for this field.
	Decode []string

	// StmtConst names the constant holding Stmt, and Bind is the argument list
	// that goes with it. The two travel together because the bind order is part
	// of the statement's contract (see local/crdt/sql.go).
	StmtConst string
	Stmt      string
	Bind      string

	// RemoveStmtConst and RemoveStmt are the second half of an observed-remove
	// set: the tag-keyed tombstone that makes concurrent add and remove resolve
	// add-wins. Empty for every other kind.
	RemoveStmtConst string
	RemoveStmt      string

	// Deprecated marks a field that has left the Go API but not the wire. Its
	// operations still arrive from peers running the build that could still
	// write it, and a reducer that ignored them would diverge from that peer
	// with nothing to detect it (DESIGN.md §5.3).
	Deprecated bool
}

// IsSet reports whether the field is an observed-remove set.
func (f opField) IsSet() bool { return f.Kind == local.KindORSet }

// IsCounter reports whether the field is a PN-counter.
func (f opField) IsCounter() bool { return f.Kind == local.KindCounter }

// buildOps fills in the operation layer of a model's template context.
func buildOps(g *genModel, m local.Model) {
	g.KindCreate = m.Package + ".create"
	g.KindUpdate = m.Package + ".update"
	g.KindDelete = m.Package + ".delete"

	num := 2 // field 1 is always the entity identifier
	for _, f := range m.Fields {
		switch f.Kind {
		case local.KindID, local.KindCreated, local.KindUpdated:
			// The identifier is field 1; the two clocks are read off the
			// envelope's HLC rather than carried, so nobody can forge a
			// creation time that disagrees with the operation that set it.
			continue
		case local.KindTombstone:
			// The delete flag has an operation of its own, so that a field
			// update and a delete are separately orderable and a delete never
			// arrives welded to values it did not intend to write.
			op := tombstoneOp(m, f)
			g.OpTombstone = &op
			continue
		}

		op := opField{
			Name:       f.Name,
			Kind:       f.Kind,
			Elem:       f.Elem,
			Num:        num,
			Wire:       wireOf(f),
			Deprecated: f.Deprecated,
		}
		num++

		switch f.Kind {
		case local.KindORSet:
			op.RemoveNum = num
			num++
			op.SideConst = lowerCamel(f.Name) + "Table"
			op.PayloadType = "[]" + f.Elem
			op.StmtConst = "add" + f.Name + "Stmt"
			op.Stmt = crdt.SetAdd(setTable(m, f))
			op.RemoveStmtConst = "remove" + f.Name + "Stmt"
			op.RemoveStmt = crdt.SetRemove(setTable(m, f))
			g.OpSets = append(g.OpSets, op)

		case local.KindCounter:
			op.PayloadType = "*int64"
			op.Encode = fmt.Sprintf("appendSignedField(b, field%s, *p.%s)", f.Name, f.Name)
			op.Decode = decodeSigned(f.Name, "int64", "")
			op.StmtConst = "count" + f.Name + "Stmt"
			op.Stmt = crdt.CounterAdd(setTable(m, f))
			g.OpCounters = append(g.OpCounters, op)

		default: // lww and blob: a register over a value or a content hash
			op.PayloadType = "*" + f.GoType
			op.Encode, op.Decode = scalarCodec(f)
			op.StmtConst = "merge" + f.Name + "Stmt"
			op.Stmt = registerUpdate(m.Table, f.Column, metaPrefix(f))
			value := "*p." + f.Name
			if f.Kind == local.KindBlob {
				// Only the content hash is replicated; size and MIME live in
				// the attachments table the framework owns (DESIGN.md §8.5).
				value = "p." + f.Name + ".Hash[:]"
			}
			op.Bind = value + ", hlc, rep, ws, p.ID, hlc, rep"
			g.OpRegisters = append(g.OpRegisters, op)
		}
		g.Ops = append(g.Ops, op)
	}

	g.MaterializeStmt = crdt.InsertIfAbsent(m.Table, []string{"workspace_id", "id"})
	if g.Created != nil {
		g.CreatedStmt = createdUpdate(m.Table, g.Created.Column)
	}
	if g.Updated != nil {
		g.UpdatedStmt = updatedUpdate(m.Table, g.Updated.Column)
	}

	g.MergeNeedsRep = len(g.OpRegisters) > 0 || len(g.OpCounters) > 0
	g.MergeNeedsHLC = len(g.OpRegisters) > 0 || len(g.OpSets) > 0 || g.UpdatedStmt != ""
	g.ChangedExpr = changedExpr(g.Ops)
}

// tombstoneOp describes the delete flag: not a payload field of the create or
// update operation, but the whole of the delete operation's own payload.
func tombstoneOp(m local.Model, f local.Field) opField {
	return opField{
		Name:        f.Name,
		Kind:        f.Kind,
		PayloadType: "bool",
		StmtConst:   "merge" + f.Name + "Stmt",
		Stmt:        crdt.TombstoneUpdate(m.Table, f.Column),
		// DESIGN.md §7.3's exception is in the statement's sort key, not here:
		// the flag sits between the two identity legs so a delete beats a
		// concurrent restore on an exact HLC tie.
		Bind: "p.Deleted, hlc, rep, ws, p.ID, hlc, p.Deleted, rep",
	}
}

// registerUpdate is [crdt.RegisterUpdate] for the one case where a register's
// value column and its metadata stem are not the same name.
//
// DESIGN.md §6.2 stores an attachment reference as `cover_hash` with
// `cover_hlc` and `cover_rep` beside it — the stem follows the Go field, so that
// a blob's metadata reads `cover_hlc` rather than `cover_hash_hlc`. The builder
// in local/crdt takes one column name and derives both, which is right for every
// other register and off by a suffix for this one.
//
// Rather than write the statement out again here — where it would be free to
// drift from the comparison local/crdt owns and tests — the shape is taken from
// the builder and only the assigned column is substituted. The check is exact:
// if the builder's SET clause ever stops looking like this, generation fails
// loudly instead of emitting a merge against a column that does not exist.
func registerUpdate(table, column, meta string) string {
	stmt := crdt.RegisterUpdate(table, meta)
	if column == meta {
		return stmt
	}
	want := " SET " + meta + " = ?,"
	if !strings.Contains(stmt, want) {
		panic("codegen: crdt.RegisterUpdate no longer assigns " + meta +
			" first, so the blob column substitution is unsafe")
	}
	return strings.Replace(stmt, want, " SET "+column+" = ?,", 1)
}

// createdUpdate is the `created` clock's merge. It has no builder in local/crdt
// because a creation clock is not one of the four replicated types — it is
// bookkeeping derived from whichever create operation carried the entity into
// existence (DESIGN.md §6.2).
//
// Bind order: hlc, workspace_id, id, hlc.
//
//	UPDATE notes SET created_hlc = ?
//	 WHERE workspace_id = ? AND id = ? AND (created_hlc = 0 OR created_hlc > ?)
//
// The guard is what makes it order-independent. Zero is DESIGN.md §6.2's
// never-written sentinel, so the skeleton row [crdt.InsertIfAbsent] writes loses
// to the first real create whenever that create arrives; and taking the earliest
// clock rather than the latest means the answer does not depend on which of two
// creates for one identifier landed first. Two such creates cannot occur — two
// replicas would have to choose the same identifier — but a merge whose result
// depends on arrival order is not something to leave in the design on the
// strength of an input never occurring.
func createdUpdate(table, column string) string {
	return "UPDATE " + table + " SET " + column + " = ?" +
		" WHERE workspace_id = ? AND id = ?" +
		" AND (" + column + " = 0 OR " + column + " > ?)"
}

// updatedUpdate is the `updated` clock's merge: the maximum HLC of every
// operation applied to the entity, so it moves forward and never back
// (DESIGN.md §7.3).
//
// Bind order: hlc, workspace_id, id.
//
//	UPDATE notes SET updated_hlc = MAX(updated_hlc, ?) WHERE workspace_id = ? AND id = ?
//
// MAX is a lattice join, which is the whole reason it can run from every
// reducer for the model without anyone tracking which operation was latest.
func updatedUpdate(table, column string) string {
	return "UPDATE " + table + " SET " + column + " = MAX(" + column + ", ?)" +
		" WHERE workspace_id = ? AND id = ?"
}

// changedExpr renders the test for "this update carries something". An update
// that changes nothing is not an operation, and appending one would put a row in
// every peer's log for a form somebody opened and closed.
func changedExpr(ops []opField) string {
	var parts []string
	for _, f := range ops {
		if f.Deprecated {
			// A deprecated field has no verb, so nothing local can set it. It
			// still decodes and still merges — a peer running the build that
			// could write it keeps sending these — but this build cannot
			// author one (DESIGN.md §5.3).
			continue
		}
		if f.IsSet() {
			parts = append(parts,
				fmt.Sprintf("len(p.Add%s) > 0", f.Name),
				fmt.Sprintf("len(p.Remove%s) > 0", f.Name))
			continue
		}
		parts = append(parts, fmt.Sprintf("p.%s != nil", f.Name))
	}
	if len(parts) == 0 {
		// A model whose only fields are the identifier and its clocks has
		// nothing an update could carry.
		return "false"
	}
	return strings.Join(parts, " ||\n\t\t")
}

// ── per-type payload encoding ───────────────────────────────────────────────

// scalarCodec picks how one register's value crosses the wire and comes back.
//
// The mapping is a closed list rather than a fallback for the same reason
// scalarSQLType is: a Go type nobody chose an encoding for must fail at generate
// time, loudly, rather than reach a peer as bytes neither side agrees on.
func scalarCodec(f local.Field) (encode string, decode []string) {
	name := f.Name
	switch f.Kind {
	case local.KindBlob:
		return fmt.Sprintf("appendBytesField(b, field%s, p.%s.Hash[:])", name, name),
			[]string{
				"raw, err := d.fixed(32)",
				"if err != nil {\nreturn Payload{}, err\n}",
				"var v local.Blob",
				"copy(v.Hash[:], raw)",
				fmt.Sprintf("p.%s = &v", name),
			}
	}

	switch f.GoType {
	case "string":
		return fmt.Sprintf("appendStringField(b, field%s, *p.%s)", name, name),
			[]string{
				"v, err := d.string()",
				"if err != nil {\nreturn Payload{}, err\n}",
				fmt.Sprintf("p.%s = &v", name),
			}
	case "bool":
		return fmt.Sprintf("appendBoolField(b, field%s, *p.%s)", name, name),
			[]string{
				"v, err := d.bool()",
				"if err != nil {\nreturn Payload{}, err\n}",
				fmt.Sprintf("p.%s = &v", name),
			}
	case "float32", "float64":
		return fmt.Sprintf("appendFloatField(b, field%s, float64(*p.%s))", name, name),
			[]string{
				"raw, err := d.float()",
				"if err != nil {\nreturn Payload{}, err\n}",
				fmt.Sprintf("v := %s(raw)", f.GoType),
				fmt.Sprintf("p.%s = &v", name),
			}
	case "local.ID":
		return fmt.Sprintf("appendBytesField(b, field%s, (*p.%s)[:])", name, name),
			[]string{
				"raw, err := d.fixed(16)",
				"if err != nil {\nreturn Payload{}, err\n}",
				"var v local.ID",
				"copy(v[:], raw)",
				fmt.Sprintf("p.%s = &v", name),
			}
	case "local.HLC":
		return fmt.Sprintf("appendVarintField(b, field%s, uint64(*p.%s))", name, name),
			[]string{
				"raw, err := d.varint()",
				"if err != nil {\nreturn Payload{}, err\n}",
				"v := local.HLC(raw)",
				fmt.Sprintf("p.%s = &v", name),
			}
	case "[]byte":
		return fmt.Sprintf("appendBytesField(b, field%s, *p.%s)", name, name),
			[]string{
				"raw, err := d.bytes()",
				"if err != nil {\nreturn Payload{}, err\n}",
				"v := append([]byte(nil), raw...)",
				fmt.Sprintf("p.%s = &v", name),
			}
	case "int", "int8", "int16", "int32", "int64":
		return fmt.Sprintf("appendSignedField(b, field%s, int64(*p.%s))", name, name),
			decodeSigned(name, f.GoType, boundsOf(f.GoType))
	case "uint8", "uint16", "uint32":
		return fmt.Sprintf("appendVarintField(b, field%s, uint64(*p.%s))", name, name),
			decodeUnsigned(name, f.GoType)
	default:
		// Unreachable: buildField already refused anything scalarSQLType does
		// not name. Panicking rather than emitting nothing keeps a future kind
		// from silently producing a payload that drops a field.
		panic("codegen: no payload encoding for " + f.GoType)
	}
}

// wireOf is the wire type one field's tag carries: length-delimited for
// anything with a body, a varint for anything that fits in one.
func wireOf(f local.Field) string {
	switch f.Kind {
	case local.KindORSet, local.KindBlob:
		return "wireBytes"
	case local.KindCounter:
		return "wireVarint"
	}
	switch f.GoType {
	case "string", "float32", "float64", "local.ID", "[]byte":
		return "wireBytes"
	default:
		return "wireVarint"
	}
}

func decodeSigned(name, goType, bounds string) []string {
	out := []string{
		"raw, err := d.signed()",
		"if err != nil {\nreturn Payload{}, err\n}",
	}
	if bounds != "" {
		out = append(out, fmt.Sprintf(
			"if raw < %s {\nreturn Payload{}, malformed(\"field %s does not fit in %s: %%d\", raw)\n}",
			bounds, name, goType))
	}
	if goType == "int64" {
		out = append(out, "v := raw")
	} else {
		out = append(out, fmt.Sprintf("v := %s(raw)", goType))
	}
	return append(out, fmt.Sprintf("p.%s = &v", name))
}

func decodeUnsigned(name, goType string) []string {
	return []string{
		"raw, err := d.varint()",
		"if err != nil {\nreturn Payload{}, err\n}",
		fmt.Sprintf("if raw > math.Max%s {\nreturn Payload{}, malformed(\"field %s does not fit in %s: %%d\", raw)\n}",
			strings.ToUpper(goType[:1])+goType[1:], name, goType),
		fmt.Sprintf("v := %s(raw)", goType),
		fmt.Sprintf("p.%s = &v", name),
	}
}

// boundsOf is the range check for a signed type narrower than int64. int64
// itself needs none, because the decoder already produced one.
func boundsOf(goType string) string {
	switch goType {
	case "int64":
		return ""
	case "int":
		// int is 64-bit on every platform this framework builds for, but the
		// check costs nothing and does not assume it.
		return "math.MinInt || raw > math.MaxInt"
	case "int8":
		return "math.MinInt8 || raw > math.MaxInt8"
	case "int16":
		return "math.MinInt16 || raw > math.MaxInt16"
	case "int32":
		return "math.MinInt32 || raw > math.MaxInt32"
	}
	return ""
}

// ── the hash input ──────────────────────────────────────────────────────────

// payloadCanonical renders the payload field-number assignment in the stable
// form the schema hash covers.
//
// It is here rather than in local.Schema.Canonical because the assignment is the
// generator's decision and nothing at runtime re-derives it — the hash is baked
// into gen/registry.go as a literal. Covering it matters because
// Schema.Canonical sorts fields by name, so reordering a struct changes no other
// hashed value while changing every field number after the move. Without this
// line two builds would advertise the same hash and read each other's payloads
// through different numbering, which is precisely the silent divergence
// DESIGN.md §10.2's hard reject exists to prevent.
func payloadCanonical(models []local.Model) string {
	var b strings.Builder
	for _, m := range models {
		g := genModel{}
		buildClocks(&g, m)
		buildOps(&g, m)
		for _, f := range g.Ops {
			if f.IsSet() {
				fmt.Fprintf(&b, "payload\t%s\t%s\tadd\t%d\n", m.Name, f.Name, f.Num)
				fmt.Fprintf(&b, "payload\t%s\t%s\tremove\t%d\n", m.Name, f.Name, f.RemoveNum)
				continue
			}
			fmt.Fprintf(&b, "payload\t%s\t%s\tvalue\t%d\n", m.Name, f.Name, f.Num)
		}
		if g.OpTombstone != nil {
			fmt.Fprintf(&b, "payload\t%s\t%s\tdelete\t1\n", m.Name, g.OpTombstone.Name)
		}
	}
	return b.String()
}

// buildClocks records the created and updated fields, which buildOps needs in
// order to decide whether the two bookkeeping statements are emitted at all. It
// is split out so that payloadCanonical can run without building the whole
// template context.
func buildClocks(g *genModel, m local.Model) {
	for _, f := range m.Fields {
		gf := buildGenField(m, f)
		switch f.Kind {
		case local.KindCreated:
			cp := gf
			g.Created = &cp
		case local.KindUpdated:
			cp := gf
			g.Updated = &cp
		}
	}
}
