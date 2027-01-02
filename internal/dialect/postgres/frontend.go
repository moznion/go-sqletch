package postgres

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	pgquery "github.com/pganalyze/pg_query_go/v6"
	pgparser "github.com/pganalyze/pg_query_go/v6/parser"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// Frontend is the pg_query-backed grammar frontend (design 02 §3).
type Frontend struct{}

var _ dialect.Frontend = Frontend{}

// parse is the one call of the parser.
func parse(sql string) (*pgquery.ParseResult, error) {
	if err := checkParseDepth(sql); err != nil {
		return nil, err
	}
	return pgquery.Parse(sql) //nolint:forbidigo // behind checkParseDepth
}

func (Frontend) Parse(sql string) (dialect.Tree, error) {
	res, err := parse(sql)
	if err != nil {
		return nil, toParseError(err)
	}
	return &tree{res: res, sql: sql}, nil
}

// subTree wraps a subquery node (a RangeSubselect body or a CTE body)
// in its own facade for recursive analysis. Node locations stay
// absolute offsets into the ORIGINAL sql string, so fragment-range
// checks keep working at any depth.
func subTree(node *pgquery.Node) *tree { return &tree{node: node} }

func toParseError(err error) error {
	if pe, ok := errors.AsType[*dialect.ParseError](err); ok {
		return pe
	}
	pos := 0
	msg := err.Error()
	if pe, ok := errors.AsType[*pgparser.Error](err); ok {
		// Cursorpos is 1-based; 0 means unknown.
		if pe.Cursorpos > 0 {
			pos = pe.Cursorpos - 1
		}
		msg = pe.Message
	}
	return &dialect.ParseError{Pos: pos, Msg: msg}
}

// ProbeExpr checks that expr forms exactly one boolean-position
// expression: it must parse when parenthesized as a WHERE qual.
// Balance of parentheses is the caller's (rules') concern via the
// lexer; parse failure here means the body is not one expression.
func (f Frontend) ProbeExpr(expr string) error {
	res, err := parse("SELECT 1 WHERE (" + expr + "\n)")
	if err != nil {
		return toParseError(err)
	}
	sel := singleSelect(res)
	if sel == nil || sel.WhereClause == nil || len(sel.FromClause) != 0 ||
		len(sel.GroupClause) != 0 || len(sel.SortClause) != 0 ||
		sel.LimitCount != nil || sel.LimitOffset != nil || len(sel.LockingClause) != 0 {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a single predicate expression"}
	}
	return nil
}

// ProbeJoinItem checks that item is a join item attachable to a
// preceding FROM entry: `SELECT 1 FROM sqletch_probe_t <item>` must
// parse into exactly one FROM tree and contribute nothing else.
func (f Frontend) ProbeJoinItem(item string) error {
	res, err := parse("SELECT 1 FROM " + dialect.JoinProbeTable + " " + item)
	if err != nil {
		return toParseError(err)
	}
	sel := singleSelect(res)
	bad := &dialect.ParseError{Pos: 0, Msg: "fragment is not a single join item"}
	if sel == nil || len(sel.FromClause) != 1 ||
		sel.WhereClause != nil || len(sel.GroupClause) != 0 ||
		sel.HavingClause != nil || len(sel.SortClause) != 0 ||
		sel.LimitCount != nil || sel.LimitOffset != nil ||
		len(sel.WindowClause) != 0 || len(sel.DistinctClause) != 0 ||
		len(sel.LockingClause) != 0 {
		return bad
	}
	if sel.FromClause[0].GetJoinExpr() == nil {
		return &dialect.ParseError{Pos: 0, Msg: "fragment does not join onto the preceding FROM entry"}
	}
	// The fragment must introduce exactly ONE joined relation onto the
	// probe table: the flattened FROM tree therefore holds exactly two
	// relations (probe + join). A single JoinExpr can nest a whole CHAIN
	// of joins (`JOIN a ON … JOIN (SELECT …) AS d ON …`); such a chain
	// smuggles extra — possibly derived (Loc==-1), guard-detached —
	// relations past R2/R3, so reject anything but a two-relation join
	// (mirrors the mysql/sqlite probes).
	var rels []dialect.RelRef
	collectFromItem(sel.FromClause[0], dialect.JoinBase, false, &rels)
	if len(rels) != 2 {
		return bad
	}
	if !dialect.IsJoinProbeBase(rels[0]) {
		return &dialect.ParseError{Pos: 0, Msg: dialect.JoinProbeBaseChanged}
	}
	return nil
}

// ProbeOrderBy checks that clause is exactly one statement-level
// ORDER BY clause and nothing more.
func (f Frontend) ProbeOrderBy(clause string) error {
	res, err := parse("SELECT 1 " + clause)
	if err != nil {
		return toParseError(err)
	}
	sel := singleSelect(res)
	if sel == nil || len(sel.SortClause) == 0 ||
		sel.WhereClause != nil || len(sel.FromClause) != 0 ||
		len(sel.GroupClause) != 0 || sel.LimitCount != nil ||
		sel.LimitOffset != nil || len(sel.LockingClause) != 0 ||
		len(sel.DistinctClause) != 0 {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a bare ORDER BY clause"}
	}
	return nil
}

// ProbeOrderByKey checks that expr is exactly one sort key.
func (f Frontend) ProbeOrderByKey(expr string) error {
	res, err := parse("SELECT 1 ORDER BY " + expr + "\n")
	if err != nil {
		return toParseError(err)
	}
	sel := singleSelect(res)
	if sel == nil || len(sel.SortClause) != 1 ||
		sel.WhereClause != nil || len(sel.FromClause) != 0 ||
		len(sel.GroupClause) != 0 || sel.HavingClause != nil ||
		sel.LimitCount != nil || sel.LimitOffset != nil ||
		len(sel.WindowClause) != 0 || len(sel.DistinctClause) != 0 ||
		len(sel.LockingClause) != 0 {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a single sort key"}
	}
	return nil
}

// ProbeGroupBy checks that clause is exactly one statement-level
// GROUP BY clause and nothing more.
func (f Frontend) ProbeGroupBy(clause string) error {
	res, err := parse("SELECT 1 " + clause)
	if err != nil {
		return toParseError(err)
	}
	sel := singleSelect(res)
	if sel == nil || len(sel.GroupClause) == 0 ||
		sel.WhereClause != nil || len(sel.FromClause) != 0 ||
		len(sel.SortClause) != 0 || sel.LimitCount != nil ||
		sel.LimitOffset != nil || len(sel.LockingClause) != 0 ||
		sel.HavingClause != nil || len(sel.DistinctClause) != 0 {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a bare GROUP BY clause"}
	}
	return nil
}

// ProbeSetItem checks that item is exactly one UPDATE SET assignment.
func (f Frontend) ProbeSetItem(item string) error {
	res, err := parse("UPDATE sqletch_probe_t SET " + item)
	if err != nil {
		return toParseError(err)
	}
	if len(res.Stmts) != 1 {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a single SET assignment"}
	}
	up := res.Stmts[0].Stmt.GetUpdateStmt()
	if up == nil || len(up.TargetList) != 1 || up.WhereClause != nil ||
		len(up.FromClause) != 0 || len(up.ReturningList) != 0 {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a single SET assignment"}
	}
	return nil
}

// ProbeInsertValue checks that expr is exactly one VALUES row item
// (including the DEFAULT keyword, which is only legal there).
func (f Frontend) ProbeInsertValue(expr string) error {
	res, err := parse("INSERT INTO sqletch_probe_t (c) VALUES (" + expr + "\n)")
	if err != nil {
		return toParseError(err)
	}
	bad := &dialect.ParseError{Pos: 0, Msg: "fragment is not a single VALUES item"}
	if len(res.Stmts) != 1 {
		return bad
	}
	ins := res.Stmts[0].Stmt.GetInsertStmt()
	if ins == nil || len(ins.ReturningList) != 0 || ins.OnConflictClause != nil || ins.SelectStmt == nil {
		return bad
	}
	sel := ins.SelectStmt.GetSelectStmt()
	if sel == nil || len(sel.ValuesLists) != 1 {
		return bad
	}
	row := sel.ValuesLists[0].GetList()
	if row == nil || len(row.Items) != 1 {
		return bad
	}
	return nil
}

func singleSelect(res *pgquery.ParseResult) *pgquery.SelectStmt {
	if len(res.Stmts) != 1 {
		return nil
	}
	return res.Stmts[0].Stmt.GetSelectStmt()
}

// ---- Tree facade -----------------------------------------------------------

type tree struct {
	res  *pgquery.ParseResult // top-level parse; nil for subtrees
	sql  string               // the parsed text of a top-level parse
	node *pgquery.Node        // subtree root when res is nil
}

func (t *tree) StmtCount() int {
	if t.res == nil {
		return 1
	}
	return len(t.res.Stmts)
}

func (t *tree) stmt() *pgquery.Node {
	if t.res == nil {
		return t.node
	}
	if len(t.res.Stmts) == 0 {
		return nil
	}
	return t.res.Stmts[0].Stmt
}

func (t *tree) Kind() dialect.StmtKind {
	n := t.stmt()
	switch {
	case n == nil:
		return dialect.StmtOther
	case n.GetSelectStmt() != nil:
		return dialect.StmtSelect
	case n.GetUpdateStmt() != nil:
		return dialect.StmtUpdate
	case n.GetInsertStmt() != nil:
		return dialect.StmtInsert
	case n.GetDeleteStmt() != nil:
		return dialect.StmtDelete
	default:
		return dialect.StmtOther
	}
}

func (t *tree) sel() *pgquery.SelectStmt {
	n := t.stmt()
	if n == nil {
		return nil
	}
	return n.GetSelectStmt()
}

func (t *tree) Relations() []dialect.RelRef {
	var out []dialect.RelRef
	n := t.stmt()
	if n == nil {
		return nil
	}
	switch {
	case n.GetSelectStmt() != nil:
		for _, item := range n.GetSelectStmt().FromClause {
			collectFromItem(item, dialect.JoinBase, false, &out)
		}
	case n.GetUpdateStmt() != nil:
		u := n.GetUpdateStmt()
		if u.Relation != nil {
			out = append(out, relFromRangeVar(u.Relation, dialect.JoinBase, false))
			out[0].DMLTarget = true
		}
		for _, item := range u.FromClause {
			collectFromItem(item, dialect.JoinBase, false, &out)
		}
	case n.GetDeleteStmt() != nil:
		d := n.GetDeleteStmt()
		if d.Relation != nil {
			out = append(out, relFromRangeVar(d.Relation, dialect.JoinBase, false))
			out[0].DMLTarget = true
		}
		for _, item := range d.UsingClause {
			collectFromItem(item, dialect.JoinBase, false, &out)
		}
	case n.GetInsertStmt() != nil:
		i := n.GetInsertStmt()
		if i.Relation != nil {
			out = append(out, relFromRangeVar(i.Relation, dialect.JoinBase, false))
		}
	}
	return out
}

func (t *tree) HasConflictUpdate() bool {
	n := t.stmt()
	if n == nil {
		return false
	}
	ins := n.GetInsertStmt()
	if ins == nil || ins.OnConflictClause == nil {
		return false
	}
	return ins.OnConflictClause.Action == pgquery.OnConflictAction_ONCONFLICT_UPDATE
}

// oldRow and newRow are the names PostgreSQL 18 gives the row before and the
// row after the change in a RETURNING list. The bundled parser predates
// `RETURNING WITH (OLD AS o, NEW AS n)`, which gives them other names, and
// rejects it.
const oldRow, newRow = "old", "new"

// ReturningItems implements dialect.ReturningRows. PostgreSQL adds the two
// names only where the statement has no relation of that name; a relation
// inside an aliased join group is not visible and does not count.
func (t *tree) ReturningItems() []dialect.ReturningItem {
	n := t.stmt()
	var list []*pgquery.Node
	switch {
	case n == nil:
		return nil
	case n.GetInsertStmt() != nil:
		list = n.GetInsertStmt().ReturningList
	case n.GetUpdateStmt() != nil:
		list = n.GetUpdateStmt().ReturningList
	case n.GetDeleteStmt() != nil:
		list = n.GetDeleteStmt().ReturningList
	}
	if len(list) == 0 {
		return nil
	}
	taken := map[string]bool{}
	for _, rel := range t.Relations() {
		if rel.JoinAliasHidden {
			continue
		}
		name := rel.Alias
		if name == "" {
			name = rel.Table
		}
		taken[name] = true
	}
	out := make([]dialect.ReturningItem, len(list))
	for i, item := range list {
		val := item.GetResTarget().GetVal()
		if val == nil {
			// Not an item this facade knows: it may read either row.
			out[i] = dialect.ReturningItem{Star: true, Old: !taken[oldRow], New: !taken[newRow]}
			continue
		}
		var rows []string
		collectRowQualifiers(val.ProtoReflect(), &rows)
		out[i] = dialect.ReturningItem{
			Star:         isStarItem(val),
			AllRelations: isStarItem(val) && len(val.GetColumnRef().GetFields()) == 1,
			Loc:          int(item.GetResTarget().Location),
			Old:          !taken[oldRow] && slices.Contains(rows, oldRow),
			New:          !taken[newRow] && slices.Contains(rows, newRow),
		}
	}
	return out
}

// isStarItem reports whether a list item expands to several columns: `*`,
// `t.*`, or `(expr).*`.
func isStarItem(val *pgquery.Node) bool {
	if cr := val.GetColumnRef(); cr != nil {
		return slices.ContainsFunc(cr.Fields, func(f *pgquery.Node) bool { return f.GetAStar() != nil })
	}
	ind := val.GetAIndirection().GetIndirection()
	return len(ind) > 0 && ind[len(ind)-1].GetAStar() != nil
}

// collectRowQualifiers appends the first name of every column reference
// under m: a qualifier (`old.c`, `old.*`) or a name that stands alone,
// which can be the whole row. A whole row hands its columns on in many
// ways (`(old).c`, `c(old)`, `(old::t).c`, a function that takes the
// row), and the server reports some of them with the table's column as
// their source, so no form of expression is exempt. A column that has the
// name of a row is appended too, and subqueries are walked: an extra name
// only costs an Option.
func collectRowQualifiers(m protoreflect.Message, out *[]string) {
	if cr, ok := m.Interface().(*pgquery.ColumnRef); ok {
		if len(cr.GetFields()) > 0 {
			if s := cr.Fields[0].GetString_(); s != nil {
				*out = append(*out, s.Sval)
			}
		}
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		switch {
		case fd.Kind() != protoreflect.MessageKind || fd.IsMap():
		case fd.IsList():
			l := val.List()
			for i := 0; i < l.Len(); i++ {
				collectRowQualifiers(l.Get(i).Message(), out)
			}
		default:
			collectRowQualifiers(val.Message(), out)
		}
		return true
	})
}

// NestedDML reports every data-modifying statement nested inside the
// top-level one. PostgreSQL admits them only as WITH-list bodies (a
// data-modifying CTE), but the walk is the whole protobuf tree — like
// DeepTables — so no nesting position (a wCTE of a wCTE body's own
// WITH, a SELECT CTE's WITH, …) can hide one.
func (t *tree) NestedDML() []dialect.NestedDML {
	n := t.stmt()
	if n == nil {
		return nil
	}
	var out []dialect.NestedDML
	collectNestedDML(n.ProtoReflect(), true, &out)
	if len(out) == 0 {
		return nil
	}
	bodies := map[string][]dialect.TableRef{}
	collectCTEBodies(n.ProtoReflect(), bodies)
	for i := range out {
		out[i].Reads = withCTEReads(out[i].Reads, bodies)
		slices.SortStableFunc(out[i].Reads, func(x, y dialect.TableRef) int { return cmp.Compare(x.Loc, y.Loc) })
	}
	return out
}

// mergeKinds returns the kinds of modification a MERGE can make, each
// once, in the order of its WHEN clauses. An action this facade does not
// know counts as both an update and a delete.
func mergeKinds(ms *pgquery.MergeStmt) []dialect.StmtKind {
	var out []dialect.StmtKind
	add := func(kinds ...dialect.StmtKind) {
		for _, k := range kinds {
			if !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	for _, w := range ms.MergeWhenClauses {
		switch w.GetMergeWhenClause().GetCommandType() {
		case pgquery.CmdType_CMD_NOTHING:
		case pgquery.CmdType_CMD_INSERT:
			add(dialect.StmtInsert)
		case pgquery.CmdType_CMD_UPDATE:
			add(dialect.StmtUpdate)
		case pgquery.CmdType_CMD_DELETE:
			add(dialect.StmtDelete)
		default:
			add(dialect.StmtUpdate, dialect.StmtDelete)
		}
	}
	return out
}

// collectCTEBodies maps the name of every CTE under m to the relations
// its bodies name; definitions of one name are taken together.
func collectCTEBodies(m protoreflect.Message, out map[string][]dialect.TableRef) {
	if cte, ok := m.Interface().(*pgquery.CommonTableExpr); ok {
		refs := out[cte.Ctename]
		collectRangeVars(m, &refs)
		out[cte.Ctename] = refs
	}
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Kind() == protoreflect.MessageKind:
			l := val.List()
			for i := 0; i < l.Len(); i++ {
				collectCTEBodies(l.Get(i).Message(), out)
			}
		case fd.Kind() == protoreflect.MessageKind && !fd.IsMap():
			collectCTEBodies(val.Message(), out)
		}
		return true
	})
}

// withCTEReads appends to refs what the CTEs they name read, and the CTEs
// those name, each CTE once.
func withCTEReads(refs []dialect.TableRef, bodies map[string][]dialect.TableRef) []dialect.TableRef {
	seen := map[string]bool{}
	for i := 0; i < len(refs); i++ {
		if r := refs[i]; r.Schema == "" && !seen[r.Name] {
			seen[r.Name] = true
			refs = append(refs, bodies[r.Name]...)
		}
	}
	return refs
}

// collectNestedDML appends every INSERT/UPDATE/DELETE/MERGE statement
// message under m (a MERGE once for each kind of action it has); root
// suppresses the top-level statement itself (the walk starts at its
// wrapping Node, whose single set field is the statement).
func collectNestedDML(m protoreflect.Message, root bool, out *[]dialect.NestedDML) {
	add := func(kind dialect.StmtKind, rv *pgquery.RangeVar, upsert bool) {
		d := dialect.NestedDML{Kind: kind, Upsert: upsert, Loc: -1}
		if rv != nil {
			d.Table, d.Schema, d.Loc = rv.Relname, rv.Schemaname, int(rv.Location)
		}
		var refs []dialect.TableRef
		collectRangeVars(m, &refs)
		for _, r := range refs {
			if r.Loc != d.Loc {
				d.Reads = append(d.Reads, r)
			}
		}
		*out = append(*out, d)
	}
	isStmt := false
	switch v := m.Interface().(type) {
	case *pgquery.UpdateStmt:
		isStmt = true
		if !root {
			add(dialect.StmtUpdate, v.Relation, false)
		}
	case *pgquery.DeleteStmt:
		isStmt = true
		if !root {
			add(dialect.StmtDelete, v.Relation, false)
		}
	case *pgquery.InsertStmt:
		isStmt = true
		if !root {
			upsert := v.OnConflictClause != nil &&
				v.OnConflictClause.Action == pgquery.OnConflictAction_ONCONFLICT_UPDATE
			add(dialect.StmtInsert, v.Relation, upsert)
		}
	case *pgquery.MergeStmt:
		isStmt = true
		if !root {
			for _, kind := range mergeKinds(v) {
				add(kind, v.Relation, false)
				(*out)[len(*out)-1].Merge = true
			}
		}
	case *pgquery.SelectStmt:
		isStmt = true
	}
	// The wrapping Node of the root statement passes root through to
	// the statement message; every other descent is nested.
	childRoot := root && !isStmt
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Kind() == protoreflect.MessageKind:
			l := val.List()
			for i := 0; i < l.Len(); i++ {
				collectNestedDML(l.Get(i).Message(), childRoot, out)
			}
		case fd.Kind() == protoreflect.MessageKind && !fd.IsMap():
			collectNestedDML(val.Message(), childRoot, out)
		}
		return true
	})
}

// ValueTargets reports design 20's direct value positions: VALUES items
// paired with an explicit column list, and single-column UPDATE SET
// items. The ON CONFLICT arm, RETURNING, and WITH bodies are never
// walked.
func (t *tree) ValueTargets() []dialect.ValueTarget {
	n := t.stmt()
	if n == nil {
		return nil
	}
	var out []dialect.ValueTarget
	switch {
	case n.GetInsertStmt() != nil:
		ins := n.GetInsertStmt()
		if len(ins.Cols) == 0 || ins.SelectStmt == nil {
			return nil
		}
		sel := ins.SelectStmt.GetSelectStmt()
		if sel == nil || sel.Op != pgquery.SetOperation_SETOP_NONE {
			return nil
		}
		cols := make([]string, len(ins.Cols))
		for i, c := range ins.Cols {
			// A subfield or array-element target (`comp.f`, `arr[1]`)
			// writes part of a column, not the column itself.
			if rt := c.GetResTarget(); rt != nil && len(rt.Indirection) == 0 {
				cols[i] = rt.Name
			}
		}
		for _, row := range sel.ValuesLists {
			items := row.GetList().GetItems()
			if len(items) != len(cols) {
				continue
			}
			for i, item := range items {
				if cols[i] == "" {
					continue
				}
				if loc, ok := placeholderLoc(item); ok {
					out = append(out, dialect.ValueTarget{Column: cols[i], Loc: loc})
				}
			}
		}
	case n.GetUpdateStmt() != nil:
		for _, item := range n.GetUpdateStmt().TargetList {
			// A tuple assignment's items carry a MultiAssignRef value,
			// which placeholderLoc rejects.
			rt := item.GetResTarget()
			if rt == nil || len(rt.Indirection) != 0 {
				continue
			}
			if loc, ok := placeholderLoc(rt.Val); ok {
				out = append(out, dialect.ValueTarget{Column: rt.Name, Loc: loc})
			}
		}
	}
	return out
}

// placeholderLoc returns the location of the parameter placeholder that
// node is, looking through explicit casts only (pg_query already drops
// grouping parentheses): a cast of NULL is NULL, so the wrapper does not
// change what a NULL bind writes.
func placeholderLoc(node *pgquery.Node) (int, bool) {
	for node != nil {
		switch {
		case node.GetParamRef() != nil:
			return int(node.GetParamRef().Location), true
		case node.GetTypeCast() != nil:
			node = node.GetTypeCast().Arg
		default:
			return 0, false
		}
	}
	return 0, false
}

func relFromRangeVar(rv *pgquery.RangeVar, join dialect.JoinType, nullable bool) dialect.RelRef {
	alias := ""
	var columns []string
	if rv.Alias != nil {
		alias = rv.Alias.Aliasname
		for _, c := range rv.Alias.Colnames {
			columns = append(columns, c.GetString_().GetSval())
		}
	}
	return dialect.RelRef{
		Alias: alias, ColumnAliases: columns, Renamed: len(columns) > 0,
		Table: rv.Relname, Schema: rv.Schemaname,
		Only: !rv.Inh, Loc: int(rv.Location),
		Join: join, NullableSide: nullable,
	}
}

func mapJoinType(jt pgquery.JoinType, isNatural bool, quals *pgquery.Node) dialect.JoinType {
	switch jt {
	case pgquery.JoinType_JOIN_INNER:
		// pg_query models CROSS JOIN as inner join without quals.
		if quals == nil && !isNatural {
			return dialect.JoinCross
		}
		return dialect.JoinInner
	case pgquery.JoinType_JOIN_LEFT:
		return dialect.JoinLeft
	case pgquery.JoinType_JOIN_RIGHT:
		return dialect.JoinRight
	case pgquery.JoinType_JOIN_FULL:
		return dialect.JoinFull
	default:
		return dialect.JoinOther
	}
}

// collectFromItem flattens the FROM tree. nullable tracks whether the
// current subtree is on a null-extended side of an enclosing outer
// join: LEFT null-extends its right operand, RIGHT its left, FULL
// both.
func collectFromItem(node *pgquery.Node, join dialect.JoinType, nullable bool, out *[]dialect.RelRef) {
	switch {
	case node.GetRangeVar() != nil:
		*out = append(*out, relFromRangeVar(node.GetRangeVar(), join, nullable))
	case node.GetJoinExpr() != nil:
		je := node.GetJoinExpr()
		leftNullable, rightNullable := nullable, nullable
		switch je.Jointype {
		case pgquery.JoinType_JOIN_LEFT:
			rightNullable = true
		case pgquery.JoinType_JOIN_RIGHT:
			leftNullable = true
		case pgquery.JoinType_JOIN_FULL:
			leftNullable, rightNullable = true, true
		}
		first := len(*out)
		collectFromItem(je.Larg, join, leftNullable, out)
		collectFromItem(je.Rarg, mapJoinType(je.Jointype, je.IsNatural, je.Quals), rightNullable, out)
		for i := first; i < len(*out); i++ {
			// `(a JOIN b) AS j`: outside the group only j is
			// referenceable (a USING alias, JoinUsingAlias, hides
			// nothing).
			rel := &(*out)[i]
			rel.JoinAliasHidden = rel.JoinAliasHidden || je.Alias != nil
			rel.JoinColumnsRenamed = rel.JoinColumnsRenamed || len(je.GetAlias().GetColnames()) > 0
			rel.Renamed = rel.Renamed || je.Alias != nil || je.JoinUsingAlias != nil
		}
	case node.GetRangeSubselect() != nil:
		rs := node.GetRangeSubselect()
		alias := ""
		if rs.Alias != nil {
			alias = rs.Alias.Aliasname
		}
		derived := 0 // the ones before it; collectDerived has the same order
		for _, rel := range *out {
			derived = max(derived, rel.Derived)
		}
		*out = append(*out, dialect.RelRef{
			Alias: alias, Renamed: len(rs.GetAlias().GetColnames()) > 0,
			Loc: -1, Join: join, NullableSide: nullable, Derived: derived + 1,
		})
	case node.GetRangeFunction() != nil:
		rf := node.GetRangeFunction()
		alias := ""
		if rf.Alias != nil {
			alias = rf.Alias.Aliasname
		}
		*out = append(*out, functionRel(alias, rf.ProtoReflect(), join, nullable))
	case node.GetRangeTableFunc() != nil: // XMLTABLE
		tf := node.GetRangeTableFunc()
		*out = append(*out, functionRel(tf.GetAlias().GetAliasname(), tf.ProtoReflect(), join, nullable))
	case node.GetJsonTable() != nil: // JSON_TABLE
		jt := node.GetJsonTable()
		*out = append(*out, functionRel(jt.GetAlias().GetAliasname(), jt.ProtoReflect(), join, nullable))
	case node.GetRangeTableSample() != nil:
		// TABLESAMPLE wraps a plain relation; its rows are genuine
		// table rows, so the relation participates normally.
		if r := node.GetRangeTableSample().Relation; r != nil {
			collectFromItem(r, join, nullable, out)
		}
	}
}

// functionRel is the relation of a table function call.
func functionRel(alias string, call protoreflect.Message, join dialect.JoinType, nullable bool) dialect.RelRef {
	rel := dialect.RelRef{Alias: alias, Loc: -1, Join: join, NullableSide: nullable}
	collectColumnRefLocs(call, &rel.ArgRefs)
	return rel
}

// collectColumnRefLocs appends the location of every column reference
// under m, at any depth.
func collectColumnRefLocs(m protoreflect.Message, out *[]int) {
	if cr, ok := m.Interface().(*pgquery.ColumnRef); ok {
		if cr.Location >= 0 {
			*out = append(*out, int(cr.Location))
		}
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		switch {
		case fd.Kind() != protoreflect.MessageKind || fd.IsMap():
		case fd.IsList():
			l := val.List()
			for i := 0; i < l.Len(); i++ {
				collectColumnRefLocs(l.Get(i).Message(), out)
			}
		default:
			collectColumnRefLocs(val.Message(), out)
		}
		return true
	})
}

// HasSetOperation reports a statement-level UNION/INTERSECT/EXCEPT.
func (t *tree) HasSetOperation() bool {
	sel := t.sel()
	return sel != nil && sel.Op != pgquery.SetOperation_SETOP_NONE
}

// SetOpBranches flattens a statement-level set operation into its leaf
// SelectStmts (larg before rarg = document order). A leaf keeps its own
// WITH/ORDER BY/LIMIT (a parenthesized operand's clauses); the
// set-level ones live on the op nodes and belong to no branch. RangeVar
// locations are absolute, so the sub-facades' Relations stay located.
func (t *tree) SetOpBranches() []dialect.Tree {
	sel := t.sel()
	if sel == nil || sel.Op == pgquery.SetOperation_SETOP_NONE {
		return nil
	}
	var out []dialect.Tree
	var walk func(s *pgquery.SelectStmt)
	walk = func(s *pgquery.SelectStmt) {
		if s == nil {
			return
		}
		if s.Op != pgquery.SetOperation_SETOP_NONE {
			walk(s.Larg)
			walk(s.Rarg)
			return
		}
		out = append(out, subTree(&pgquery.Node{Node: &pgquery.Node_SelectStmt{SelectStmt: s}}))
	}
	walk(sel)
	return out
}

// HasUnresolvableProvenance is always false: PostgreSQL attributes
// result columns by OID (resorigtbl), immune to name collisions.
func (t *tree) HasUnresolvableProvenance() bool { return false }

// NestedCores walks the statement's eligible nested positions (design
// 14 §14, §15): non-recursive WITH bodies that are queries,
// FROM-position RangeSubselects (through joins and TABLESAMPLE), and the
// bodies of EXISTS/ANY/ALL/scalar SubLinks in a core's WHERE or HAVING,
// recursively. A set operation met anywhere is flattened into its leaf
// cores (larg before rarg). SubLinks of other kinds, and SubLinks in any
// other clause, are never entered. RangeVar locations are absolute,
// so every sub-facade's Relations stay located. Only a SELECT statement
// has nested cores here: a DML statement's WITH/FROM is not walked, so
// a designated read there stays a refused hidden read.
func (t *tree) NestedCores() []dialect.Tree {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var out []dialect.Tree
	var query func(s *pgquery.SelectStmt, emit bool)
	var fromItem func(n *pgquery.Node)
	withBodies := func(wc *pgquery.WithClause) {
		if wc == nil || wc.Recursive {
			return
		}
		for _, c := range wc.Ctes {
			cte := c.GetCommonTableExpr()
			if cte == nil || cte.Ctequery == nil {
				continue
			}
			if s := cte.Ctequery.GetSelectStmt(); s != nil {
				query(s, true)
			}
		}
	}
	fromItem = func(n *pgquery.Node) {
		switch {
		case n == nil:
		case n.GetRangeSubselect() != nil:
			if sq := n.GetRangeSubselect().Subquery; sq != nil {
				if s := sq.GetSelectStmt(); s != nil {
					query(s, true)
				}
			}
		case n.GetJoinExpr() != nil:
			fromItem(n.GetJoinExpr().Larg)
			fromItem(n.GetJoinExpr().Rarg)
		case n.GetRangeTableSample() != nil:
			fromItem(n.GetRangeTableSample().Relation)
		}
	}
	// query visits one query: its WITH bodies, then its operand cores
	// and their FROM subqueries. emit is false for the top-level
	// statement, whose own cores Relations/SetOpBranches report.
	query = func(s *pgquery.SelectStmt, emit bool) {
		withBodies(s.WithClause)
		if s.Op != pgquery.SetOperation_SETOP_NONE {
			if s.Larg != nil {
				query(s.Larg, emit)
			}
			if s.Rarg != nil {
				query(s.Rarg, emit)
			}
			return
		}
		if emit {
			out = append(out, subTree(&pgquery.Node{Node: &pgquery.Node_SelectStmt{SelectStmt: s}}))
		}
		for _, item := range s.FromClause {
			fromItem(item)
		}
		// §15: the bodies of eligible sublinks in the core's WHERE, then
		// its HAVING, each clause in document order.
		for _, clause := range []*pgquery.Node{s.WhereClause, s.HavingClause} {
			for _, sub := range eligibleSublinks(clause) {
				query(sub, true)
			}
		}
	}
	query(sel, false)
	return out
}

// eligibleSublinks returns the bodies of the sublinks in one WHERE or
// HAVING expression that the policy weaver may scope (design 14 §15.1):
// EXISTS, ANY (IN and op ANY/SOME), ALL, and scalar (EXPR) sublinks, at
// any depth of the expression, in document order. A sublink body is not
// entered here — its own clauses are the caller's next query — but a
// sublink's test expression is: it is an outer-scope expression of the
// same clause. A row comparison `(a, b) = (SELECT …)` is an EXPR
// sublink in the raw tree and is scoped like a scalar one. Any other
// sublink kind (ARRAY, MULTIEXPR) contributes nothing, so a designated
// read in it stays a refused hidden read.
func eligibleSublinks(clause *pgquery.Node) []*pgquery.SelectStmt {
	if clause == nil {
		return nil
	}
	type found struct {
		loc  int32
		body *pgquery.SelectStmt
	}
	var subs []found
	var walk func(m protoreflect.Message)
	walk = func(m protoreflect.Message) {
		if sl, ok := m.Interface().(*pgquery.SubLink); ok {
			switch sl.SubLinkType {
			case pgquery.SubLinkType_EXISTS_SUBLINK, pgquery.SubLinkType_ANY_SUBLINK,
				pgquery.SubLinkType_ALL_SUBLINK, pgquery.SubLinkType_EXPR_SUBLINK:
				if body := sl.Subselect.GetSelectStmt(); body != nil {
					subs = append(subs, found{loc: sl.Location, body: body})
				}
			}
			if sl.Testexpr != nil {
				walk(sl.Testexpr.ProtoReflect())
			}
			return
		}
		m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
			switch {
			case fd.IsList() && fd.Kind() == protoreflect.MessageKind:
				l := val.List()
				for i := range l.Len() {
					walk(l.Get(i).Message())
				}
			case fd.Kind() == protoreflect.MessageKind && !fd.IsMap():
				walk(val.Message())
			}
			return true
		})
	}
	walk(clause.ProtoReflect())
	// protoreflect's Range order is unspecified; the sublink's own
	// location fixes document order.
	slices.SortStableFunc(subs, func(a, b found) int { return int(a.loc) - int(b.loc) })
	out := make([]*pgquery.SelectStmt, len(subs))
	for i, f := range subs {
		out[i] = f.body
	}
	return out
}

// fromItems returns the statement's FROM-position item list.
func (t *tree) fromItems() []*pgquery.Node {
	n := t.stmt()
	switch {
	case n == nil:
		return nil
	case n.GetSelectStmt() != nil:
		return n.GetSelectStmt().FromClause
	case n.GetUpdateStmt() != nil:
		return n.GetUpdateStmt().FromClause
	case n.GetDeleteStmt() != nil:
		return n.GetDeleteStmt().UsingClause
	}
	return nil
}

// DerivedRels collects FROM-reachable derived tables with sub-facades,
// tracking null-extension exactly like collectFromItem.
func (t *tree) DerivedRels() []dialect.SubRel {
	var out []dialect.SubRel
	for _, item := range t.fromItems() {
		collectDerived(item, false, &out)
	}
	return out
}

func (t *tree) MergedColumns() (using []string, natural bool) {
	return dialect.MergedNames(t.MergingJoins())
}

func (t *tree) MergingJoins() []dialect.MergingJoin {
	var out []dialect.MergingJoin
	// walk returns how many relations node has; the first one's index is from.
	var walk func(node *pgquery.Node, from int) int
	walk = func(node *pgquery.Node, from int) int {
		je := node.GetJoinExpr()
		if je == nil {
			var rels []dialect.RelRef
			collectFromItem(node, dialect.JoinBase, false, &rels)
			return len(rels)
		}
		at, merges := len(out), je.IsNatural || len(je.UsingClause) > 0
		if merges {
			mj := dialect.MergingJoin{Natural: je.IsNatural}
			for _, c := range je.UsingClause {
				mj.Using = append(mj.Using, c.GetString_().GetSval())
			}
			out = append(out, mj)
		}
		left := walk(je.Larg, from)
		right := walk(je.Rarg, from+left)
		if merges {
			out[at].Left = dialect.RelRange{From: from, To: from + left}
			out[at].Right = dialect.RelRange{From: from + left, To: from + left + right}
		}
		return left + right
	}
	from := 0
	if k := t.Kind(); k == dialect.StmtUpdate || k == dialect.StmtDelete {
		from = 1 // the written table comes first
	}
	for _, item := range t.fromItems() {
		from += walk(item, from)
	}
	return out
}

func collectDerived(node *pgquery.Node, nullable bool, out *[]dialect.SubRel) {
	switch {
	case node == nil:
		return
	case node.GetRangeSubselect() != nil:
		rs := node.GetRangeSubselect()
		alias := ""
		if rs.Alias != nil {
			alias = rs.Alias.Aliasname
		}
		*out = append(*out, dialect.SubRel{
			Alias: alias, NullableSide: nullable, Lateral: rs.Lateral, Tree: subTree(rs.Subquery),
		})
	case node.GetJoinExpr() != nil:
		je := node.GetJoinExpr()
		leftNullable, rightNullable := nullable, nullable
		switch je.Jointype {
		case pgquery.JoinType_JOIN_LEFT:
			rightNullable = true
		case pgquery.JoinType_JOIN_RIGHT:
			leftNullable = true
		case pgquery.JoinType_JOIN_FULL:
			leftNullable, rightNullable = true, true
		}
		collectDerived(je.Larg, leftNullable, out)
		collectDerived(je.Rarg, rightNullable, out)
	case node.GetRangeTableSample() != nil:
		collectDerived(node.GetRangeTableSample().Relation, nullable, out)
	}
}

// CTEs returns the statement's WITH-list definitions; a
// data-modifying body yields a nil Tree.
func (t *tree) CTEs() []dialect.CTEDef {
	var wc *pgquery.WithClause
	n := t.stmt()
	switch {
	case n == nil:
		return nil
	case n.GetSelectStmt() != nil:
		wc = n.GetSelectStmt().WithClause
	case n.GetUpdateStmt() != nil:
		wc = n.GetUpdateStmt().WithClause
	case n.GetDeleteStmt() != nil:
		wc = n.GetDeleteStmt().WithClause
	case n.GetInsertStmt() != nil:
		wc = n.GetInsertStmt().WithClause
	}
	if wc == nil {
		return nil
	}
	var out []dialect.CTEDef
	for _, c := range wc.Ctes {
		cte := c.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		def := dialect.CTEDef{Name: cte.Ctename, Recursive: wc.Recursive}
		for _, c := range cte.Aliascolnames {
			def.Columns = append(def.Columns, c.GetString_().GetSval())
		}
		switch {
		case cte.Ctequery == nil:
		case cte.Ctequery.GetSelectStmt() != nil:
			def.Tree = subTree(cte.Ctequery)
		default:
			// A data-modifying body (DELETE/UPDATE/INSERT … RETURNING):
			// no plain-query Tree. PostgreSQL attributes its wCTE columns
			// through the RETURNING list to the base tables the DML reads,
			// and one of those may sit on a null-extended join side inside
			// the DML. Expose every table the body mentions so the analyzer
			// poisons them (design 05 §2b) — granting nothing is not enough
			// when a clean outer instance can vouch for the OID.
			var refs []dialect.TableRef
			collectRangeVars(cte.Ctequery.ProtoReflect(), &refs)
			def.PoisonTables = refs
		}
		out = append(out, def)
	}
	return out
}

func (t *tree) HasGroupingSets() bool {
	sel := t.sel()
	if sel == nil {
		return false
	}
	for _, g := range sel.GroupClause {
		if g.GetGroupingSet() != nil {
			return true
		}
	}
	return false
}

// DeepTables walks the whole statement (protobuf reflection) and
// collects every RangeVar name — subqueries and CTE bodies included,
// and CTE-name references with them (conservative, design 14 §11.1).
func (t *tree) DeepTables() []dialect.TableRef {
	n := t.stmt()
	if n == nil {
		return nil
	}
	var out []dialect.TableRef
	collectScopedRangeVars(n.ProtoReflect(), nil, &out)
	return out
}

// collectScopedRangeVars is collectRangeVars with the names of the WITH
// entries in scope (ctes), from which it sets TableRef.Local. An entry is
// visible to the statement that carries the WITH clause and to the
// entries after it, under RECURSIVE to every entry. The target of a
// data-modifying statement never is one.
func collectScopedRangeVars(m protoreflect.Message, ctes []string, out *[]dialect.TableRef) {
	var with *pgquery.WithClause
	targetField := protoreflect.Name("relation")
	switch v := m.Interface().(type) {
	case *pgquery.RangeVar:
		*out = append(*out, dialect.TableRef{
			Name: v.Relname, Schema: v.Schemaname, Loc: int(v.Location),
			Local: v.Schemaname == "" && slices.Contains(ctes, v.Relname),
		})
		return
	case *pgquery.LockingClause:
		from := len(*out)
		collectRangeVars(m, out)
		for i := from; i < len(*out); i++ {
			(*out)[i].Local = true
		}
		return
	case *pgquery.SelectStmt:
		with, targetField = v.WithClause, ""
	case *pgquery.InsertStmt:
		with = v.WithClause
	case *pgquery.UpdateStmt:
		with = v.WithClause
	case *pgquery.DeleteStmt:
		with = v.WithClause
	case *pgquery.MergeStmt:
		with = v.WithClause
	default:
		targetField = ""
	}
	var names []string
	if with != nil {
		for _, c := range with.Ctes {
			names = append(names, c.GetCommonTableExpr().GetCtename())
		}
	}
	all := ctes
	if len(names) > 0 {
		// A new slice, never an append: an entry's scope is a part of it.
		all = slices.Concat(ctes, names)
	}
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		switch {
		case with != nil && fd.Name() == "with_clause":
			for i, c := range with.Ctes {
				scope := all
				if !with.Recursive {
					scope = all[:len(ctes)+i]
				}
				collectScopedRangeVars(c.ProtoReflect(), scope, out)
			}
		case targetField != "" && fd.Name() == targetField:
			collectScopedRangeVars(val.Message(), nil, out)
		case fd.IsList() && fd.Kind() == protoreflect.MessageKind:
			l := val.List()
			for i := 0; i < l.Len(); i++ {
				collectScopedRangeVars(l.Get(i).Message(), all, out)
			}
		case fd.Kind() == protoreflect.MessageKind && !fd.IsMap():
			collectScopedRangeVars(val.Message(), all, out)
		}
		return true
	})
}

func collectRangeVars(m protoreflect.Message, out *[]dialect.TableRef) {
	if rv, ok := m.Interface().(*pgquery.RangeVar); ok {
		*out = append(*out, dialect.TableRef{
			Name: rv.Relname, Schema: rv.Schemaname, Loc: int(rv.Location),
		})
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Kind() == protoreflect.MessageKind:
			l := val.List()
			for i := 0; i < l.Len(); i++ {
				collectRangeVars(l.Get(i).Message(), out)
			}
		case fd.Kind() == protoreflect.MessageKind && !fd.IsMap():
			collectRangeVars(val.Message(), out)
		}
		return true
	})
}

// ColumnRefs walks the whole statement (protobuf reflection) and
// collects every ColumnRef, marking those inside subquery scopes
// (SubLink, derived tables, CTEs) — the resolver treats those
// conservatively (design 03 §6).
func (t *tree) ColumnRefs() []dialect.ColRef {
	n := t.stmt()
	if n == nil {
		return nil
	}
	// An unqualified name can be a CTE's, which has no schema. Whether that
	// WITH is visible there is not judged: the item then has no table.
	c := refCollector{ctes: map[string]bool{}, root: t.sel()}
	collectCTENames(n.ProtoReflect(), c.ctes)
	c.collect(n.ProtoReflect(), refScope{})
	out := c.out
	return append(out, t.lockedRelations()...)
}

// lockedRelations reports the table list of the statement's own locking
// clauses (`FOR UPDATE OF o, u`) as relation references. PostgreSQL
// matches each name against the FROM items of that query level only —
// the alias when there is one — so a locking clause in a subquery never
// names a relation of this statement and is not reported.
func (t *tree) lockedRelations() []dialect.ColRef {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var out []dialect.ColRef
	for _, n := range sel.LockingClause {
		lc := n.GetLockingClause()
		if lc == nil {
			continue
		}
		for _, r := range lc.LockedRels {
			rv := r.GetRangeVar()
			if rv == nil {
				continue
			}
			cr := dialect.ColRef{Relation: true, Loc: int(rv.Location)}
			if rv.Schemaname != "" {
				cr.Fields = append(cr.Fields, rv.Schemaname)
			}
			cr.Fields = append(cr.Fields, rv.Relname)
			out = append(out, cr)
		}
	}
	return out
}

func collectCTENames(m protoreflect.Message, out map[string]bool) {
	if c, ok := m.Interface().(*pgquery.CommonTableExpr); ok {
		out[c.Ctename] = true
	}
	eachChild(m, func(_ string, child protoreflect.Message) { collectCTENames(child, out) })
}

// refCollector walks the statement collecting every ColumnRef.
type refCollector struct {
	ctes map[string]bool // every CTE name of the statement
	root *pgquery.SelectStmt
	out  []dialect.ColRef
}

// refScope is what a reference sees. inSub is set (coarsely) for every
// descendant of a SubLink / derived table / CTE body. items are the FROM
// items of the enclosing subquery scopes, outputs the output names an item
// of their ORDER BY / GROUP BY can read.
type refScope struct {
	inSub, detached bool
	items           []dialect.ScopeItem
	outputs         []string
	// own, ownFirst and visible are ColRef.Outputs, OutputFirst and Visible.
	own      []string
	ownFirst bool
	visible  dialect.RelRange
	// returning is ColRef.Returning.
	returning bool
}

func (s refScope) with(items []dialect.ScopeItem) refScope {
	s.items = slices.Concat(s.items, items)
	return s
}

// body is the scope of a subquery written at s. One that the statement's
// own FROM or WITH holds does not see the statement's relations, unless it
// is LATERAL.
func (s refScope) body(sees bool) refScope {
	s.detached = s.detached || !s.inSub && !sees
	s.inSub = true
	return s
}

// collect walks m. A SubLink's test expression belongs to the enclosing
// scope: it is a sibling of the subquery's body.
func (c *refCollector) collect(m protoreflect.Message, sc refScope) {
	var body *pgquery.Node
	sees := true
	switch v := m.Interface().(type) {
	case *pgquery.ColumnRef:
		cr := dialect.ColRef{
			Loc: int(v.Location), InSubquery: sc.inSub, Detached: sc.detached,
			Scope: sc.items, ScopeAliases: dialect.ScopeNames(sc.items), ScopeOutputs: sc.outputs,
			Outputs: sc.own, OutputFirst: sc.ownFirst, Visible: sc.visible,
			Returning: sc.returning,
		}
		for _, f := range v.Fields {
			if s := f.GetString_(); s != nil {
				cr.Fields = append(cr.Fields, s.Sval)
			}
			if f.GetAStar() != nil {
				cr.Star = true
			}
		}
		c.out = append(c.out, cr)
		return
	case *pgquery.SubLink:
		body = v.Subselect
	case *pgquery.RangeSubselect:
		body, sees = v.Subquery, v.Lateral
	case *pgquery.CommonTableExpr:
		body, sees = v.Ctequery, false
	case *pgquery.SelectStmt:
		if sc.inSub {
			c.selectRefs(v, sc)
			return
		}
		from := v.FromClause
		if v != c.root {
			from = nil // INSERT … SELECT, set operand: not in Relations
		}
		c.statement(m, from, 0, sc, func(field string, child protoreflect.Message) bool {
			if outputClause(field) {
				c.outputItem(v, child, field == "group_clause", sc)
				return true
			}
			return false
		})
		return
	case *pgquery.UpdateStmt:
		if !sc.inSub {
			c.statement(m, v.FromClause, 1, sc, nil)
			return
		}
	case *pgquery.DeleteStmt:
		if !sc.inSub {
			c.statement(m, v.UsingClause, 1, sc, nil)
			return
		}
	}
	eachChild(m, func(_ string, child protoreflect.Message) {
		inner := sc
		if n, ok := child.Interface().(*pgquery.Node); ok && body != nil && n == body {
			inner = sc.body(sees)
		}
		c.collect(child, inner)
	})
}

// statement is collect for m, a statement that is no subquery, whose FROM
// clause is from and has first relations in front of it. from is nil when
// Relations does not list it. other handles a child and reports so, or
// leaves it.
func (c *refCollector) statement(m protoreflect.Message, from []*pgquery.Node, first int, sc refScope,
	other func(field string, child protoreflect.Message) bool) {
	var left dialect.RelRange
	for _, item := range from {
		first += c.ownFrom(item, sc, first, left)
		left.To = first
		if m.Descriptor().Name() != "SelectStmt" {
			left.From = 1 // the written table is not visible in FROM
		}
	}
	eachChild(m, func(field string, child protoreflect.Message) {
		if from != nil && (field == "from_clause" || field == "using_clause") || other != nil && other(field, child) {
			return
		}
		inner := sc
		inner.returning = field == "returning_list"
		c.collect(child, inner)
	})
}

// ownFrom is fromRefs for the FROM clause of the statement itself: it
// counts relations (see Relations) where fromRefs collects scope items.
// item's first relation has the index first; it returns how many there are.
func (c *refCollector) ownFrom(item *pgquery.Node, sc refScope, first int, left dialect.RelRange) int {
	if je := item.GetJoinExpr(); je != nil {
		n := c.ownFrom(je.Larg, sc, first, left)
		n += c.ownFrom(je.Rarg, sc, first+n, left.Extend(first, first+n))
		if je.Quals != nil {
			sc.visible = dialect.RelRange{From: first, To: first + n}
			c.collect(je.Quals.ProtoReflect(), sc)
		}
		return n
	}
	sc.visible = left
	c.collect(item.ProtoReflect(), sc)
	var rels []dialect.RelRef
	collectFromItem(item, dialect.JoinBase, false, &rels)
	return len(rels)
}

// selectRefs is collect for the SELECT of a subquery. Its own FROM names
// shadow same-named enclosing relations, but only where they are visible:
// not in its WITH bodies, and in its FROM items only as fromRefs says. (A
// set operation has no FROM of its own; each operand is a SELECT with its
// own names, and its ORDER BY reads output columns.)
func (c *refCollector) selectRefs(sel *pgquery.SelectStmt, sc refScope) {
	var items []dialect.ScopeItem
	for _, item := range sel.FromClause {
		c.fromRefs(item, sc, items)
		c.fromItems(item, &items)
	}
	own := sc.with(items)
	eachChild(sel.ProtoReflect(), func(field string, child protoreflect.Message) {
		switch field {
		case "from_clause":
		case "with_clause":
			c.collect(child, sc)
		default:
			if outputClause(field) {
				c.outputItem(sel, child, field == "group_clause", own)
				return
			}
			c.collect(child, own)
		}
	})
}

// outputClause names the clauses whose items can read an output column.
func outputClause(field string) bool {
	return field == "sort_clause" || field == "group_clause" || field == "distinct_clause"
}

// outputItem is collect for one ORDER BY, GROUP BY (grouping) or DISTINCT
// ON item of sel. An item that is one name and nothing else can read an
// output column; an expression cannot. GROUP BY takes its items out of
// grouping sets and of rows written without ROW (see UntypedOutputRefs).
func (c *refCollector) outputItem(sel *pgquery.SelectStmt, item protoreflect.Message, grouping bool, sc refScope) {
	n, _ := item.Interface().(*pgquery.Node)
	if by := n.GetSortBy(); by != nil {
		n = by.Node
	}
	var parts []*pgquery.Node
	switch {
	case sel.Op != pgquery.SetOperation_SETOP_NONE:
		sc = sc.with([]dialect.ScopeItem{{}})
	case grouping && n.GetGroupingSet() != nil:
		parts = n.GetGroupingSet().Content
	case grouping && n.GetRowExpr().GetRowFormat() == pgquery.CoercionForm_COERCE_IMPLICIT_CAST:
		parts = n.GetRowExpr().Args
	case n.GetColumnRef() != nil:
		names, known := outputNames(sel.TargetList)
		if sc.inSub {
			sc.outputs = slices.Concat(sc.outputs, names)
		} else {
			sc.own, sc.ownFirst = names, !grouping
		}
		if !known {
			sc = sc.with([]dialect.ScopeItem{{}})
		}
	}
	if parts == nil {
		c.collect(n.ProtoReflect(), sc)
		return
	}
	for _, p := range parts {
		c.outputItem(sel, p.ProtoReflect(), true, sc)
	}
}

// fromRefs collects the references inside one FROM item of a subquery.
// left holds the items before it. PostgreSQL shows them to a function call
// and to a LATERAL subquery only, and a join's ON reads that join's two
// sides and nothing beside it. Anywhere else such a name is looked up in
// the enclosing query.
func (c *refCollector) fromRefs(item *pgquery.Node, sc refScope, left []dialect.ScopeItem) {
	switch {
	case item.GetJoinExpr() != nil:
		je := item.GetJoinExpr()
		var sides []dialect.ScopeItem
		c.fromRefs(je.Larg, sc, left)
		c.fromItems(je.Larg, &sides)
		c.fromRefs(je.Rarg, sc, slices.Concat(left, sides))
		c.fromItems(je.Rarg, &sides)
		if je.Quals != nil {
			c.collect(je.Quals.ProtoReflect(), sc.with(sides))
		}
	case item.GetRangeSubselect() != nil && !item.GetRangeSubselect().Lateral,
		item.GetRangeTableSample() != nil:
		c.collect(item.ProtoReflect(), sc)
	default:
		c.collect(item.ProtoReflect(), sc.with(left))
	}
}

// eachChild calls fn for every message directly under m, with the name of
// the field that holds it.
func eachChild(m protoreflect.Message, fn func(field string, child protoreflect.Message)) {
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsMap() {
			return true
		}
		if !fd.IsList() {
			fn(string(fd.Name()), val.Message())
			return true
		}
		for i, l := 0, val.List(); i < l.Len(); i++ {
			fn(string(fd.Name()), l.Get(i).Message())
		}
		return true
	})
}

// fromItems appends the items that a FROM item shows to its query.
func (c *refCollector) fromItems(node *pgquery.Node, out *[]dialect.ScopeItem) {
	opaque := func(a *pgquery.Alias, function string) {
		*out = append(*out, dialect.ScopeItem{Name: cmp.Or(a.GetAliasname(), function), Aliased: a != nil})
	}
	switch {
	case node.GetRangeVar() != nil:
		rv := node.GetRangeVar()
		it := dialect.ScopeItem{
			Name: cmp.Or(rv.GetAlias().GetAliasname(), rv.Relname), Aliased: rv.Alias != nil,
			Table: rv.Relname, Schema: rv.Schemaname, Renamed: len(rv.GetAlias().GetColnames()) > 0,
		}
		if rv.Schemaname == "" && c.ctes[rv.Relname] {
			it.Table = ""
		}
		*out = append(*out, it)
	case node.GetJoinExpr() != nil:
		je := node.GetJoinExpr()
		// A join alias renames the whole join and HIDES the inner
		// relation names (PostgreSQL §7.2.1.2): `(a JOIN b) AS j` exposes
		// only `j`, so a reference qualified by `a` inside a subquery over
		// this join is correlated outward and must stay checkable. Emitting
		// the inner names here would over-collect and wrongly suppress the
		// R3 guard for a same-named top-level relation.
		if je.Alias != nil && je.Alias.Aliasname != "" {
			opaque(je.Alias, "")
			return
		}
		c.fromItems(je.Larg, out)
		c.fromItems(je.Rarg, out)
	case node.GetRangeTableSample() != nil:
		c.fromItems(node.GetRangeTableSample().Relation, out)
	case node.GetRangeSubselect() != nil:
		opaque(node.GetRangeSubselect().Alias, "")
	case node.GetRangeFunction() != nil:
		opaque(node.GetRangeFunction().Alias, functionName(node.GetRangeFunction()))
	case node.GetRangeTableFunc() != nil:
		opaque(node.GetRangeTableFunc().Alias, "xmltable")
	case node.GetJsonTable() != nil:
		opaque(node.GetJsonTable().Alias, "json_table")
	default:
		opaque(nil, "")
	}
}

// functionName returns the name that PostgreSQL gives a table function
// without an alias, or "" when rf is not one plain call.
func functionName(rf *pgquery.RangeFunction) string {
	if rf.IsRowsfrom || len(rf.Functions) != 1 {
		return ""
	}
	items := rf.Functions[0].GetList().GetItems() // the call and its column definitions
	if len(items) == 0 {
		return ""
	}
	name := items[0].GetFuncCall().GetFuncname()
	if len(name) == 0 {
		return ""
	}
	return name[len(name)-1].GetString_().GetSval()
}

func (t *tree) TargetItems() []dialect.TargetItem {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var out []dialect.TargetItem
	for _, n := range sel.TargetList {
		rt := n.GetResTarget()
		if rt == nil {
			continue
		}
		item := dialect.TargetItem{Name: rt.Name, Loc: int(rt.Location)}
		if cr := rt.Val.GetColumnRef(); cr != nil {
			var quals []string
			for _, f := range cr.Fields {
				if s := f.GetString_(); s != nil {
					quals = append(quals, s.Sval)
				}
				if f.GetAStar() != nil {
					item.Star = true
				}
			}
			if item.Star && len(quals) > 0 {
				item.Qualifier = quals[len(quals)-1]
				item.Loc = int(cr.Location) // not its parentheses: the ColRef's
			}
			if !item.Star {
				item.Column = quals
			}
		}
		if ind := rt.Val.GetAIndirection().GetIndirection(); item.Star || len(ind) > 0 && ind[len(ind)-1].GetAStar() != nil {
			item.Name = "" // the server ignores the alias of a star
		}
		item.Origins = origins(rt.Val)
		if fc := rt.Val.GetFuncCall(); fc != nil {
			if name, ok := builtinFuncName(fc.Funcname); ok {
				item.FuncName = name
			}
			item.AggArg = aggArg(fc)
			item.FieldCall = fieldCall(fc)
		}
		item.Total = totalNode(rt.Val)
		out = append(out, item)
	}
	return out
}

// rowType names the type of a derived table's row. Casting such a row to it adds
// nothing, so its fields are still the columns of the relation.
const rowType = "record"

// polymorphic holds the polymorphic pseudo-types. A cast to one changes neither
// the value nor its type, whatever that is; a call accepts only a string.
var polymorphic = map[string]bool{
	"any": true, "anyelement": true, "anyarray": true, "anynonarray": true,
	"anyenum": true, "anyrange": true, "anymultirange": true,
	"anycompatible": true, "anycompatiblearray": true, "anycompatiblenonarray": true,
	"anycompatiblerange": true, "anycompatiblemultirange": true,
}

// origins returns TargetItem.Origins: PostgreSQL attributes an item that its
// parser turns into a plain column (markTargetListOrigin).
func origins(node *pgquery.Node) []dialect.ColumnOrigin {
	switch {
	case node.GetColumnRef() != nil:
		var path []string
		for _, f := range node.GetColumnRef().Fields {
			if f.GetAStar() == nil {
				path = append(path, f.GetString_().GetSval())
			} else if len(path) > 0 { // a bare star reads the own FROM only
				path = append(path, "*")
			}
		}
		if len(path) == 0 {
			return nil
		}
		out := []dialect.ColumnOrigin{{Path: path}}
		if n := len(path) - 1; n > 0 && path[n] == rowType { // t.record is record(t)
			out = append(out, dialect.ColumnOrigin{Path: path[:n], Casts: path[n:]})
		}
		return out
	case node.GetTypeCast() != nil: // to the column's own type, or not attributed
		return origins(node.GetTypeCast().Arg)
	case node.GetAIndirection() != nil:
		ai := node.GetAIndirection()
		out := origins(ai.Arg)
		for _, ind := range ai.Indirection {
			switch {
			case ind.GetString_() != nil:
				out = applied(out, ind.GetString_().Sval, true)
			case ind.GetAStar() != nil:
				out = fields(out, "*")
			default: // a subscript
				return nil
			}
		}
		return out
	case node.GetFuncCall() != nil:
		if fc := node.GetFuncCall(); len(fc.Args) == 1 && len(fc.Funcname) > 0 {
			name := fc.Funcname[len(fc.Funcname)-1].GetString_().GetSval()
			return applied(origins(fc.Args[0]), name, len(fc.Funcname) == 1)
		}
	}
	return nil
}

// applied returns the origins of `name(x)` and `(x).name`, where from has those
// of x. Both mean the field name of the row x, if name is not qualified, or a
// cast of x to the type name. The parse tree cannot tell these from a function.
func applied(from []dialect.ColumnOrigin, name string, field bool) []dialect.ColumnOrigin {
	var out []dialect.ColumnOrigin
	add := func(o dialect.ColumnOrigin) {
		if !slices.ContainsFunc(out, func(p dialect.ColumnOrigin) bool {
			return slices.Equal(p.Path, o.Path) && slices.Equal(p.Casts, o.Casts)
		}) {
			out = append(out, o)
		}
	}
	if field {
		for _, o := range fields(from, name) {
			add(o)
		}
	}
	for _, o := range from {
		o.Path = row(o.Path)
		if !polymorphic[name] && (name != rowType || !isRow(o)) {
			o.Casts = append(slices.Clip(o.Casts), name)
		}
		add(o)
	}
	return out
}

// fields returns the origins of the field name of a row with the origins from.
func fields(from []dialect.ColumnOrigin, name string) []dialect.ColumnOrigin {
	var out []dialect.ColumnOrigin
	for _, o := range from {
		if len(o.Casts) == 0 || isRow(o) {
			out = append(out, dialect.ColumnOrigin{Path: append(slices.Clip(row(o.Path)), name)})
		}
	}
	return out
}

// row returns the path of the relation in `(t.*).c` and `c(t.*)`.
func row(path []string) []string {
	if n := len(path) - 1; n > 0 && path[n] == "*" {
		return path[:n]
	}
	return path
}

// isRow reports whether o was cast to rowType and nothing else.
func isRow(o dialect.ColumnOrigin) bool { return len(o.Casts) == 1 && o.Casts[0] == rowType }

// builtinFuncName returns the builtin name of a function
// call ONLY when the call names a builtin unambiguously: an UNqualified
// call (a single name part) or one explicitly qualified with the
// pg_catalog schema. A user-schema-qualified call — `myschema.count(x)`,
// `myschema.now()` — names a user function that merely shares a
// builtin's spelling and must NOT inherit the builtin's totality or
// strict-aggregate treatment in the nullability analyzer. Returning
// ok=false there leaves TargetItem.FuncName empty so neither the
// funcWhitelist nor the strictAggs lookup can match. The pg_catalog
// comparison is exact (not case-folded): the parser already downcases
// unquoted identifiers to `pg_catalog`, while a quoted `"PG_CATALOG"`
// is a different, non-catalog schema that must not be blessed. The
// function name is returned exactly as the parser reports it, for the
// same reason: PostgreSQL resolves function names exactly after
// downcasing unquoted ASCII, so a quoted `"COUNT"` or an unquoted `mİn`
// (non-ASCII is never downcased) is a user function, not count/min —
// lowering it narrowed a NULL result (nullability_soundness_devdb_test).
func builtinFuncName(funcname []*pgquery.Node) (string, bool) {
	parts := make([]string, 0, len(funcname))
	for _, fn := range funcname {
		s := fn.GetString_()
		if s == nil {
			return "", false
		}
		parts = append(parts, s.Sval)
	}
	switch len(parts) {
	case 1:
		return parts[0], true
	case 2:
		if parts[0] == "pg_catalog" {
			return parts[1], true
		}
	}
	return "", false
}

// fieldCall reports the call form that PostgreSQL's ParseFuncOrColumn
// reads as the field selection arg.name when no function name takes arg
// and arg is a row (dialect.TargetItem.FieldCall).
func fieldCall(fc *pgquery.FuncCall) bool {
	return len(fc.Funcname) == 1 && len(fc.Args) == 1 && fc.Args[0].GetNamedArgExpr() == nil &&
		!fc.AggStar && !fc.AggDistinct && !fc.FuncVariadic && !fc.AggWithinGroup &&
		len(fc.AggOrder) == 0 && fc.AggFilter == nil && fc.Over == nil
}

// aggArg extracts the single bare-column argument of a plain call —
// no FILTER, no OVER, exactly one ColumnRef argument.
func aggArg(fc *pgquery.FuncCall) []string {
	if fc.AggFilter != nil || fc.Over != nil || fc.AggStar || len(fc.Args) != 1 {
		return nil
	}
	cr := fc.Args[0].GetColumnRef()
	if cr == nil {
		return nil
	}
	var fields []string
	for _, f := range cr.Fields {
		s := f.GetString_()
		if s == nil {
			return nil // a star or other non-ident field
		}
		fields = append(fields, s.Sval)
	}
	return fields
}

// totalNode reports a data-independent never-NULL expression. Column
// references are deliberately not total — their nullability is the
// analyzer's catalog problem, not a syntactic fact.
func totalNode(node *pgquery.Node) bool {
	switch {
	case node == nil:
		return false
	case node.GetAConst() != nil:
		return !node.GetAConst().Isnull
	case node.GetSubLink() != nil:
		return node.GetSubLink().SubLinkType == pgquery.SubLinkType_EXISTS_SUBLINK
	case node.GetNullTest() != nil, node.GetBooleanTest() != nil:
		return true // IS [NOT] NULL / IS [NOT] TRUE… always yield a boolean
	case node.GetSqlvalueFunction() != nil:
		// current_schema is NULL with an empty search_path; every
		// other value function is total.
		return node.GetSqlvalueFunction().Op != pgquery.SQLValueFunctionOp_SVFOP_CURRENT_SCHEMA
	case node.GetTypeCast() != nil:
		return totalCast(node.GetTypeCast())
	case node.GetCoalesceExpr() != nil:
		for _, arg := range node.GetCoalesceExpr().Args {
			if totalNode(arg) {
				return true
			}
		}
		return false
	}
	return false
}

// totalCast reports a cast that cannot return NULL. The target must be
// one of castScalarTypes, named so that no session setting can make the
// name another type (castScalarType). Then:
//   - a string literal is read by the type's input function, which
//     returns a value for every string it accepts; a type modifier adds
//     the type's own length coercion, a pair of builtinCasts. For a user
//     type neither holds: its length coercion is a user-defined cast, and
//     a domain applies the one of its base type;
//   - every other cast runs what pg_cast holds for the pair of types, and
//     a cast function may return NULL for a non-null argument (PostgreSQL
//     18: 'null'::jsonb::int; a CREATE CAST ... WITH FUNCTION on every
//     version, between two built-in types included wherever pg_cast has
//     no row for the pair, which is also where the engine converts
//     through the types' I/O functions: 1::pg_catalog.text). It is total
//     only when the argument is total with a statically known type
//     (knownType) and the two types are the same or a pair of
//     builtinCasts.
func totalCast(tc *pgquery.TypeCast) bool {
	dst, ok := castScalarType(tc.TypeName)
	if !ok {
		return false
	}
	if c := tc.Arg.GetAConst(); c != nil && !c.Isnull && c.GetSval() != nil {
		return true
	}
	src, ok := knownType(tc.Arg)
	return ok && builtinCast(src, dst)
}

// castScalarTypes are the pg_catalog types a cast may start from and end
// at, by their catalog names. json and jsonb are absent (a JSON null
// casts to SQL NULL), and so is every array, pseudo and user type.
// builtinCasts is derived for exactly this list: regenerate it after a
// change here.
var castScalarTypes = []string{
	"bit", "bool", "bpchar", "bytea", "date", "float4", "float8",
	"int2", "int4", "int8", "interval", "numeric", "text", "time",
	"timestamp", "timestamptz", "timetz", "uuid", "varbit", "varchar",
}

var castScalarTypeSet = func() map[string]bool {
	set := make(map[string]bool, len(castScalarTypes))
	for _, name := range castScalarTypes {
		set[name] = true
	}
	return set
}()

var builtinCastSet = func() map[[2]string]bool {
	set := make(map[[2]string]bool, len(builtinCasts))
	for _, pair := range builtinCasts {
		set[pair] = true
	}
	return set
}()

// builtinCast reports a cast between two of castScalarTypes that no
// user-defined cast can take over and that returns a value for every
// non-null argument it accepts:
//   - a pair of builtinCasts: pg_cast holds a built-in row for it, and
//     CREATE CAST refuses a pair that has a row, as DROP CAST refuses a
//     built-in one. A built-in row is not enough: timestamp to time
//     returns NULL for infinity, so the table leaves out the pairs whose
//     cast returned NULL for a sample value;
//   - a type and itself. A type that takes a modifier (numeric(5, 2))
//     has its length coercion in builtinCasts; for any other type the
//     engine applies nothing, a user-defined cast of the type to itself
//     included.
//
// TestBuiltinCastTableMatchesServer derives the table and pins these
// engine facts. Add a type to castScalarTypes only together with sample
// values that reach every NULL its built-in casts can return.
func builtinCast(src, dst string) bool {
	return src == dst || builtinCastSet[[2]string{src, dst}]
}

// CastScalarTypes returns the types the cast rule knows, sorted: what
// the devdb suite reads a server's pg_cast for.
func CastScalarTypes() []string { return slices.Clone(castScalarTypes) }

// BuiltinCasts returns the pairs (source, target) of CastScalarTypes the
// cast rule trusts, sorted: what the devdb suite compares with the pairs
// it derives from a server.
func BuiltinCasts() [][2]string { return slices.Clone(builtinCasts[:]) }

// knownType returns the type of a never-NULL expression when the syntax
// alone fixes it to one of castScalarTypes:
//   - a typed constant (1, 1.5, TRUE, B'1'); a string literal has no type
//     before it is cast;
//   - a boolean no user operator can define: IS [NOT] NULL, a boolean
//     test, EXISTS, and AND/OR/NOT over such booleans (an A_Expr is not
//     one: operators can be user-defined and can return NULL);
//   - a total cast to such a type, so a chain is judged link by link.
//
// Columns, COALESCE, value functions and every function call stay
// unknown: count and now are never NULL only while no user function
// takes the name, which the catalog decides and the syntax cannot show.
func knownType(node *pgquery.Node) (string, bool) {
	switch {
	case node == nil:
		return "", false
	case node.GetAConst() != nil:
		c := node.GetAConst()
		switch {
		case c.Isnull:
			return "", false
		case c.GetBoolval() != nil:
			return "bool", true
		case c.GetIval() != nil:
			return "int4", true
		case c.GetFval() != nil:
			// An integer too large for int4 is an int8 when it fits
			// one; everything else the lexer hands over is numeric.
			if _, err := strconv.ParseInt(c.GetFval().Fval, 10, 64); err == nil {
				return "int8", true
			}
			return "numeric", true
		case c.GetBsval() != nil:
			return "bit", true
		}
		return "", false
	case node.GetNullTest() != nil, node.GetBooleanTest() != nil:
		return "bool", true
	case node.GetSubLink() != nil:
		return "bool", node.GetSubLink().SubLinkType == pgquery.SubLinkType_EXISTS_SUBLINK
	case node.GetBoolExpr() != nil:
		args := node.GetBoolExpr().Args
		for _, arg := range args {
			if typ, ok := knownType(arg); !ok || typ != "bool" {
				return "", false
			}
		}
		return "bool", len(args) > 0
	case node.GetTypeCast() != nil:
		tc := node.GetTypeCast()
		if !totalCast(tc) {
			return "", false
		}
		return castScalarType(tc.TypeName)
	}
	return "", false
}

// castScalarType returns the catalog name of a type name that denotes
// one of castScalarTypes: the two-part form pg_catalog.<name> only. The
// parser writes it for the SQL spellings (bigint is pg_catalog.int8,
// varchar(3) is pg_catalog.varchar), and an author can
// (x::pg_catalog.text). A one-part name (text, date, int8, and a quoted
// "bigint") is resolved by the session: a type of pg_temp, or of a
// schema that search_path puts before pg_catalog, takes the name, and no
// catalog record here says there is none.
func castScalarType(tn *pgquery.TypeName) (string, bool) {
	if tn == nil || tn.Setof || tn.PctType || len(tn.ArrayBounds) > 0 || len(tn.Names) != 2 {
		return "", false
	}
	schema, name := tn.Names[0].GetString_(), tn.Names[1].GetString_()
	if schema == nil || name == nil || schema.Sval != "pg_catalog" {
		return "", false
	}
	return name.Sval, castScalarTypeSet[name.Sval]
}

func (t *tree) HasGroupBy() bool {
	sel := t.sel()
	return sel != nil && len(sel.GroupClause) > 0
}

// Aggregates returns nil: PostgreSQL rejects a column that is neither
// grouped nor aggregated (42803), so no output column can be null because
// an aggregate found no rows.
func (t *tree) Aggregates() []dialect.AggregateCall { return nil }

// NotNullConjuncts finds depth-0 WHERE conjuncts of the exact form
// `col IS NOT NULL`.
func (t *tree) NotNullConjuncts() []dialect.ColRef {
	var where *pgquery.Node
	n := t.stmt()
	switch {
	case n == nil:
		return nil
	case n.GetSelectStmt() != nil:
		where = n.GetSelectStmt().WhereClause
	case n.GetUpdateStmt() != nil:
		where = n.GetUpdateStmt().WhereClause
	case n.GetDeleteStmt() != nil:
		where = n.GetDeleteStmt().WhereClause
	}
	var nodes []*pgquery.Node
	flattenConjunctNodes(where, &nodes)
	var out []dialect.ColRef
	for _, c := range nodes {
		nt := c.GetNullTest()
		if nt == nil || nt.Nulltesttype != pgquery.NullTestType_IS_NOT_NULL {
			continue
		}
		cr := nt.Arg.GetColumnRef()
		if cr == nil {
			continue
		}
		ref := dialect.ColRef{Loc: int(nt.Location)}
		ok := true
		for _, f := range cr.Fields {
			s := f.GetString_()
			if s == nil {
				ok = false
				break
			}
			ref.Fields = append(ref.Fields, s.Sval)
		}
		if ok && len(ref.Fields) > 0 {
			out = append(out, ref)
		}
	}
	return out
}

func flattenConjunctNodes(node *pgquery.Node, out *[]*pgquery.Node) {
	if node == nil {
		return
	}
	if be := node.GetBoolExpr(); be != nil && be.Boolop == pgquery.BoolExprType_AND_EXPR {
		for _, arg := range be.Args {
			flattenConjunctNodes(arg, out)
		}
		return
	}
	*out = append(*out, node)
}

func (t *tree) TopConjunctLocs() []int {
	var where *pgquery.Node
	n := t.stmt()
	switch {
	case n == nil:
		return nil
	case n.GetSelectStmt() != nil:
		where = n.GetSelectStmt().WhereClause
	case n.GetUpdateStmt() != nil:
		where = n.GetUpdateStmt().WhereClause
	case n.GetDeleteStmt() != nil:
		where = n.GetDeleteStmt().WhereClause
	}
	var locs []int
	flattenConjuncts(where, &locs)
	return locs
}

func (t *tree) HavingConjunctLocs() []int {
	n := t.stmt()
	if n == nil || n.GetSelectStmt() == nil {
		return nil
	}
	var locs []int
	flattenConjuncts(n.GetSelectStmt().HavingClause, &locs)
	return locs
}

func flattenConjuncts(node *pgquery.Node, out *[]int) {
	if node == nil {
		return
	}
	if be := node.GetBoolExpr(); be != nil && be.Boolop == pgquery.BoolExprType_AND_EXPR {
		for _, arg := range be.Args {
			flattenConjuncts(arg, out)
		}
		return
	}
	*out = append(*out, nodeLoc(node))
}

// nodeLoc extracts the location of the AST node kinds that can appear
// as conjuncts or sort keys; -1 when unknown.
func nodeLoc(node *pgquery.Node) int {
	switch {
	case node == nil:
		return -1
	case node.GetAExpr() != nil:
		return int(node.GetAExpr().Location)
	case node.GetColumnRef() != nil:
		return int(node.GetColumnRef().Location)
	case node.GetAConst() != nil:
		return int(node.GetAConst().Location)
	case node.GetFuncCall() != nil:
		return int(node.GetFuncCall().Location)
	case node.GetBoolExpr() != nil:
		return int(node.GetBoolExpr().Location)
	case node.GetSubLink() != nil:
		return int(node.GetSubLink().Location)
	case node.GetNullTest() != nil:
		return int(node.GetNullTest().Location)
	case node.GetBooleanTest() != nil:
		return int(node.GetBooleanTest().Location)
	case node.GetTypeCast() != nil:
		return int(node.GetTypeCast().Location)
	case node.GetParamRef() != nil:
		return int(node.GetParamRef().Location)
	case node.GetCaseExpr() != nil:
		return int(node.GetCaseExpr().Location)
	case node.GetCoalesceExpr() != nil:
		return int(node.GetCoalesceExpr().Location)
	default:
		return -1
	}
}

func (t *tree) OrderByLocs() []int {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var locs []int
	for _, sb := range sel.SortClause {
		if s := sb.GetSortBy(); s != nil {
			locs = append(locs, nodeLoc(s.Node))
		}
	}
	return locs
}

func (t *tree) OrderByNameLocs() []int {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var locs []int
	for _, sb := range sel.SortClause {
		if s := sb.GetSortBy(); s != nil {
			locs = appendBareNameLoc(locs, s.Node)
		}
	}
	return locs
}

func (t *tree) GroupByNameLocs() []int {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var locs []int
	for _, g := range sel.GroupClause {
		locs = appendBareNameLoc(locs, g)
	}
	return locs
}

// appendBareNameLoc appends n's location when n is one unqualified
// column name. The parser keeps no node for parentheses, so `(o)` is
// the same node as `o`, as it is to the engine.
func appendBareNameLoc(locs []int, n *pgquery.Node) []int {
	cr := n.GetColumnRef()
	if cr == nil || len(cr.Fields) != 1 || cr.Fields[0].GetString_() == nil || cr.Location < 0 {
		return locs
	}
	return append(locs, int(cr.Location))
}

func (t *tree) HasDistinctOn() bool {
	sel := t.sel()
	if sel == nil {
		return false
	}
	for _, d := range sel.DistinctClause {
		// Plain DISTINCT is a single nil-content node; DISTINCT ON
		// carries real expressions.
		if d != nil && d.Node != nil {
			return true
		}
	}
	return false
}

func (t *tree) HasLockingClause() bool {
	sel := t.sel()
	return sel != nil && len(sel.LockingClause) > 0
}

func (t *tree) HasFetchWithTies() bool {
	sel := t.sel()
	return sel != nil && sel.LimitOption == pgquery.LimitOption_LIMIT_OPTION_WITH_TIES
}

// DebugString aids test failures.
func (t *tree) DebugString() string {
	var b strings.Builder
	fmt.Fprintf(&b, "stmts=%d kind=%v rels=%v", t.StmtCount(), t.Kind(), t.Relations())
	return b.String()
}
