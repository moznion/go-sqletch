package mysql

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/opcode"

	// The parser requires a value-expression driver; the test_driver is
	// the standalone one (the same choice sqlc makes). sqletch only
	// parses — it never evaluates expressions — so the driver's
	// restricted type support is irrelevant. Its ParamMarkerExpr is the
	// concrete placeholder node ValueTargets matches.
	driver "github.com/pingcap/tidb/pkg/parser/test_driver"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// Frontend is the TiDB-parser-backed grammar frontend for MySQL.
//
// Unlike pg_query, the TiDB AST carries byte offsets on expression
// nodes but NOT on relation nodes (TableName/TableSource). Relation
// locations are recovered lexically: in MySQL a relation name in FROM
// position is always preceded by FROM/JOIN/','/'('/'.'/INTO/UPDATE,
// so a monotonic token scan that skips subqueries pins each relation
// to its name token. See locateRelations.
type Frontend struct{}

var _ dialect.Frontend = Frontend{}

func (Frontend) Parse(sql string) (dialect.Tree, error) {
	stmts, err := parseSQL(sql)
	if err != nil {
		return nil, toParseError(sql, err)
	}
	return &tree{sql: sql, stmts: stmts}, nil
}

// parseSQL wraps parser.ParseSQL with a panic guard. The test_driver
// value backend the parser requires (see the blank import) panics on
// literals its stub arithmetic does not model — MyDecimal.FromString
// on an integer literal wide enough to overflow into the decimal
// path, for one — and the parser's lexer folds such literals during
// scanning, so the panic is reachable from ANY parse of adversarial
// input. It must surface as an ordinary parse error, never a crash.
func parseSQL(sql string) (stmts []ast.StmtNode, err error) {
	defer func() {
		if r := recover(); r != nil {
			stmts = nil
			err = fmt.Errorf("parser panic: %v", r)
		}
	}()
	stmts, _, err = parser.New().ParseSQL(sql)
	return stmts, err
}

var lineColRe = regexp.MustCompile(`line (\d+) column (\d+)`)

func toParseError(sql string, err error) error {
	msg := err.Error()
	pos := 0
	if m := lineColRe.FindStringSubmatch(msg); m != nil {
		line, _ := strconv.Atoi(m[1])
		col, _ := strconv.Atoi(m[2])
		pos = lineColOffset(sql, line, col)
	}
	return &dialect.ParseError{Pos: pos, Msg: msg}
}

// lineColOffset converts a 1-based line/column pair to a byte offset,
// clamped to the statement.
func lineColOffset(sql string, line, col int) int {
	off := 0
	for l := 1; l < line; l++ {
		nl := strings.IndexByte(sql[off:], '\n')
		if nl < 0 {
			break
		}
		off += nl + 1
	}
	off += col - 1
	if off < 0 {
		return 0
	}
	if off >= len(sql) {
		return len(sql) - 1
	}
	return off
}

// ---- Probes ----------------------------------------------------------------

func (f Frontend) probeSelect(sql string) (*ast.SelectStmt, error) {
	t, err := f.Parse(sql)
	if err != nil {
		return nil, err
	}
	tr := t.(*tree)
	if len(tr.stmts) != 1 {
		return nil, &dialect.ParseError{Pos: 0, Msg: "fragment splits the probe statement"}
	}
	sel, ok := tr.stmts[0].(*ast.SelectStmt)
	if !ok {
		return nil, &dialect.ParseError{Pos: 0, Msg: "fragment changes the probe statement kind"}
	}
	return sel, nil
}

// ProbeExpr checks that expr forms exactly one boolean-position
// expression: it must parse when parenthesized as a WHERE condition
// and contribute nothing beyond it. Parenthesis balance is the rules'
// (lexer-level) concern.
func (f Frontend) ProbeExpr(expr string) error {
	sel, err := f.probeSelect("SELECT 1 WHERE (" + expr + "\n)")
	if err != nil {
		return err
	}
	if sel.Where == nil || sel.From != nil || sel.GroupBy != nil || sel.Having != nil ||
		sel.OrderBy != nil || sel.Limit != nil || hasLock(sel) {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a single predicate expression"}
	}
	return nil
}

// ProbeJoinItem checks that item is a join item attachable to a
// preceding FROM entry.
func (f Frontend) ProbeJoinItem(item string) error {
	sel, err := f.probeSelect("SELECT 1 FROM " + dialect.JoinProbeTable + " " + item)
	if err != nil {
		return err
	}
	bad := &dialect.ParseError{Pos: 0, Msg: "fragment is not a single join item"}
	if sel.From == nil || sel.Where != nil || sel.GroupBy != nil || sel.Having != nil ||
		sel.OrderBy != nil || sel.Limit != nil || hasLock(sel) {
		return bad
	}
	var rels []dialect.RelRef
	collectJoin(sel.From.TableRefs, dialect.JoinBase, false, &rels)
	if len(rels) != 2 {
		return bad
	}
	if !dialect.IsJoinProbeBase(rels[0]) {
		return &dialect.ParseError{Pos: 0, Msg: dialect.JoinProbeBaseChanged}
	}
	if rels[1].Join == dialect.JoinBase {
		return &dialect.ParseError{Pos: 0, Msg: "fragment does not join onto the preceding FROM entry"}
	}
	// MySQL takes an inner join without ON and gives it the second of two
	// ONs that follow a later join (`JOIN z JOIN b ON … ON …`). Without
	// the item, no join is left for that ON.
	if rels[1].Join == dialect.JoinCross {
		return &dialect.ParseError{Pos: 0, Msg: "an optional join needs its own ON or USING"}
	}
	return nil
}

// ProbeOrderBy checks that clause is exactly one statement-level
// ORDER BY clause and nothing more.
func (f Frontend) ProbeOrderBy(clause string) error {
	sel, err := f.probeSelect("SELECT 1 " + clause)
	if err != nil {
		return err
	}
	if sel.OrderBy == nil || len(sel.OrderBy.Items) == 0 ||
		sel.Where != nil || sel.From != nil || sel.GroupBy != nil || sel.Having != nil ||
		sel.Limit != nil || hasLock(sel) || sel.Distinct {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a bare ORDER BY clause"}
	}
	return nil
}

// ProbeOrderByKey checks that expr is exactly one sort key.
func (f Frontend) ProbeOrderByKey(expr string) error {
	sel, err := f.probeSelect("SELECT 1 ORDER BY " + expr + "\n")
	if err != nil {
		return err
	}
	if sel.OrderBy == nil || len(sel.OrderBy.Items) != 1 ||
		sel.Where != nil || sel.From != nil || sel.GroupBy != nil ||
		sel.Limit != nil || hasLock(sel) {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a single sort key"}
	}
	return nil
}

// ProbeGroupBy checks that clause is exactly one statement-level
// GROUP BY clause and nothing more.
func (f Frontend) ProbeGroupBy(clause string) error {
	sel, err := f.probeSelect("SELECT 1 " + clause)
	if err != nil {
		return err
	}
	if sel.GroupBy == nil || len(sel.GroupBy.Items) == 0 ||
		sel.Where != nil || sel.From != nil || sel.Having != nil ||
		sel.OrderBy != nil || sel.Limit != nil || hasLock(sel) || sel.Distinct {
		return &dialect.ParseError{Pos: 0, Msg: "fragment is not a bare GROUP BY clause"}
	}
	return nil
}

// ProbeSetItem checks that item is exactly one UPDATE SET assignment.
func (f Frontend) ProbeSetItem(item string) error {
	t, err := f.Parse("UPDATE sqletch_probe_t SET " + item)
	if err != nil {
		return err
	}
	tr := t.(*tree)
	bad := &dialect.ParseError{Pos: 0, Msg: "fragment is not a single SET assignment"}
	if len(tr.stmts) != 1 {
		return bad
	}
	up, ok := tr.stmts[0].(*ast.UpdateStmt)
	if !ok || len(up.List) != 1 || up.Where != nil || up.Order != nil || up.Limit != nil {
		return bad
	}
	return nil
}

// ProbeInsertValue checks that expr is exactly one VALUES row item
// (including the DEFAULT keyword, which is only legal there).
func (f Frontend) ProbeInsertValue(expr string) error {
	t, err := f.Parse("INSERT INTO sqletch_probe_t (c) VALUES (" + expr + "\n)")
	if err != nil {
		return err
	}
	tr := t.(*tree)
	bad := &dialect.ParseError{Pos: 0, Msg: "fragment is not a single VALUES item"}
	if len(tr.stmts) != 1 {
		return bad
	}
	ins, ok := tr.stmts[0].(*ast.InsertStmt)
	if !ok || ins.Select != nil || ins.OnDuplicate != nil ||
		len(ins.Lists) != 1 || len(ins.Lists[0]) != 1 {
		return bad
	}
	return nil
}

func hasLock(sel *ast.SelectStmt) bool {
	return sel.LockInfo != nil && sel.LockInfo.LockType != ast.SelectLockNone
}

// ---- Tree facade -----------------------------------------------------------

type tree struct {
	sql   string
	stmts []ast.StmtNode
}

func (t *tree) StmtCount() int { return len(t.stmts) }

func (t *tree) first() ast.StmtNode {
	if len(t.stmts) == 0 {
		return nil
	}
	return t.stmts[0]
}

func (t *tree) Kind() dialect.StmtKind {
	switch t.first().(type) {
	case *ast.SelectStmt:
		return dialect.StmtSelect
	case *ast.UpdateStmt:
		return dialect.StmtUpdate
	case *ast.InsertStmt:
		return dialect.StmtInsert
	case *ast.DeleteStmt:
		return dialect.StmtDelete
	default:
		return dialect.StmtOther
	}
}

// NestedDML reports nothing: MySQL admits only SELECT bodies in a WITH
// clause (the parser's CTE node holds a select, never DML), so no
// data-modifying statement can nest inside another.
func (t *tree) NestedDML() []dialect.NestedDML { return nil }

func (t *tree) HasConflictUpdate() bool {
	ins, ok := t.first().(*ast.InsertStmt)
	if !ok {
		return false
	}
	// ON DUPLICATE KEY UPDATE populates OnDuplicate (a list of
	// assignments); it modifies rows on a unique-key collision. REPLACE
	// (IsReplace, every form: VALUES, SET, SELECT) deletes the colliding
	// row — whoever owns it — and inserts the new one: the existing row
	// is replaced, so it is row-modifying too (security finding F10).
	return ins.IsReplace || len(ins.OnDuplicate) > 0
}

// HasConflictDelete implements dialect.ConflictDeleter: REPLACE resolves
// a unique-key collision by DELETING the existing row, so a policy
// covering `delete` governs it as well (design 14 §5, F10).
func (t *tree) HasConflictDelete() bool {
	ins, ok := t.first().(*ast.InsertStmt)
	return ok && ins.IsReplace
}

// ValueTargets reports design 20's direct value positions: VALUES items
// paired with an explicit column list (INSERT/REPLACE), and SET items of
// a single-table UPDATE. ON DUPLICATE KEY UPDATE and INSERT … SET are
// never walked; a multi-table UPDATE reports nothing, because an
// assignment there may write any joined table. The parser does not set
// UpdateStmt.MultipleTable (the planner does), so the table references
// are counted instead.
func (t *tree) ValueTargets() []dialect.ValueTarget {
	var out []dialect.ValueTarget
	switch s := t.first().(type) {
	case *ast.InsertStmt:
		if s.Setlist || s.Select != nil || len(s.Columns) == 0 {
			return nil
		}
		for _, row := range s.Lists {
			if len(row) != len(s.Columns) {
				continue
			}
			for i, e := range row {
				if vt, ok := valueTarget(s.Columns[i], e); ok {
					out = append(out, vt)
				}
			}
		}
	case *ast.UpdateStmt:
		if s.TableRefs == nil {
			return nil
		}
		var rels []dialect.RelRef
		collectJoin(s.TableRefs.TableRefs, dialect.JoinBase, false, &rels)
		if s.MultipleTable || len(rels) != 1 {
			return nil
		}
		for _, a := range s.List {
			if vt, ok := valueTarget(a.Column, a.Expr); ok {
				out = append(out, vt)
			}
		}
	}
	return out
}

func valueTarget(col *ast.ColumnName, e ast.ExprNode) (dialect.ValueTarget, bool) {
	// A schema-qualified target cannot be matched against the statement's
	// relation by name alone; under-report it.
	if col == nil || col.Schema.O != "" {
		return dialect.ValueTarget{}, false
	}
	loc, ok := placeholderLoc(e)
	if !ok {
		return dialect.ValueTarget{}, false
	}
	return dialect.ValueTarget{Column: col.Name.O, Qualifier: col.Table.O, Loc: loc}, true
}

// placeholderLoc returns the byte offset of the placeholder that e is,
// looking through parentheses and FuncCastExpr (CAST, CONVERT(…, T),
// BINARY) only: a cast of NULL is NULL, so the wrapper does not change
// what a NULL bind writes.
func placeholderLoc(e ast.ExprNode) (int, bool) {
	for {
		switch v := e.(type) {
		case *driver.ParamMarkerExpr:
			return v.Offset, true
		case *ast.ParenthesesExpr:
			e = v.Expr
		case *ast.FuncCastExpr:
			e = v.Expr
		default:
			return 0, false
		}
	}
}

func (t *tree) sel() *ast.SelectStmt {
	s, _ := t.first().(*ast.SelectStmt)
	return s
}

func (t *tree) Relations() []dialect.RelRef {
	var out []dialect.RelRef
	switch s := t.first().(type) {
	case *ast.SelectStmt:
		if s.From != nil {
			collectJoin(s.From.TableRefs, dialect.JoinBase, false, &out)
		}
	case *ast.UpdateStmt:
		if s.TableRefs != nil {
			collectJoin(s.TableRefs.TableRefs, dialect.JoinBase, false, &out)
		}
		written := make([]writtenName, len(s.List))
		for i, a := range s.List {
			written[i] = writtenName{schema: a.Column.Schema.O, name: a.Column.Table.O}
		}
		markDMLTarget(out, written)
	case *ast.DeleteStmt:
		if s.TableRefs != nil {
			collectJoin(s.TableRefs.TableRefs, dialect.JoinBase, false, &out)
		}
		var written []writtenName
		if s.Tables != nil {
			for _, tn := range s.Tables.Tables {
				written = append(written, writtenName{schema: tn.Schema.O, name: tn.Name.O})
			}
		}
		markDMLTarget(out, written)
	case *ast.InsertStmt:
		if s.Table != nil {
			collectJoin(s.Table.TableRefs, dialect.JoinBase, false, &out)
		}
	}
	locateRelations(fromUsing(t.first(), t.sql), out)
	return out
}

// fromUsing returns sql for the locator. In `DELETE FROM a, b USING refs`
// the table references follow USING, and the names in front of it only
// refer to them: there the USING reads FROM and everything in front of it
// is blank, with every offset kept.
func fromUsing(n ast.StmtNode, sql string) string {
	del, ok := n.(*ast.DeleteStmt)
	if !ok || !del.IsMultiTable || del.BeforeFrom {
		return sql
	}
	toks := topTokens(sql)
	i := 0
	for i < len(toks) && (!isWord(toks[i], "USING") || i > 0 && toks[i-1].Text == ".") {
		i++
	}
	if i == len(toks) {
		return sql
	}
	return strings.Repeat(" ", toks[i].End-len("FROM")) + "FROM" + sql[toks[i].End:]
}

// writtenName is a relation name as an UPDATE's SET column or a
// multi-table DELETE's target list spells it; name is "" for an
// unqualified SET column.
type writtenName struct{ schema, name string }

// markDMLTarget sets DMLTarget on the one relation the statement writes:
// its only base table, or the one every written name means. It marks
// nothing when the names mean several relations or one cannot be told from
// the text, which callers read as "every relation is read". Names compare
// exactly, since alias case can be significant.
func markDMLTarget(rels []dialect.RelRef, written []writtenName) {
	target, bases := -1, 0
	for i, r := range rels {
		if r.Table != "" {
			target = i
			bases++
		}
	}
	if bases != 1 {
		target = -1
		for _, w := range written {
			at := -1
			for i, r := range rels {
				bound := r.Alias
				if bound == "" {
					bound = r.Table
				}
				if bound != w.name || w.schema != "" && w.schema != r.Schema {
					continue
				}
				if at >= 0 {
					return // ambiguous
				}
				at = i
			}
			if at < 0 || target >= 0 && at != target {
				return
			}
			target = at
		}
	}
	if target >= 0 {
		rels[target].DMLTarget = true
	}
}

func mapJoin(j *ast.Join) dialect.JoinType {
	switch j.Tp {
	case ast.CrossJoin:
		// TiDB models INNER JOIN as CrossJoin with a condition.
		if j.On == nil && len(j.Using) == 0 && !j.NaturalJoin {
			return dialect.JoinCross
		}
		return dialect.JoinInner
	case ast.LeftJoin:
		return dialect.JoinLeft
	case ast.RightJoin:
		return dialect.JoinRight
	default:
		return dialect.JoinOther
	}
}

// collectJoin flattens the FROM tree. nullable tracks null-extended
// outer-join sides (right of LEFT, left of RIGHT); MySQL has no FULL
// JOIN.
func collectJoin(node ast.ResultSetNode, join dialect.JoinType, nullable bool, out *[]dialect.RelRef) {
	switch v := node.(type) {
	case *ast.Join:
		leftNullable, rightNullable := nullable, nullable
		switch v.Tp {
		case ast.LeftJoin:
			rightNullable = true
		case ast.RightJoin:
			leftNullable = true
		}
		collectJoin(v.Left, join, leftNullable, out)
		if v.Right != nil {
			collectJoin(v.Right, mapJoin(v), rightNullable, out)
		}
	case *ast.TableSource:
		switch s := v.Source.(type) {
		case *ast.TableName:
			*out = append(*out, dialect.RelRef{
				Alias: v.AsName.O, Table: s.Name.O, Schema: s.Schema.O, Loc: -1,
				Join: join, NullableSide: nullable,
			})
		case *ast.Join: // parenthesized join
			collectJoin(s, join, nullable, out)
		default: // derived table (SELECT …) AS alias
			*out = append(*out, dialect.RelRef{
				Alias: v.AsName.O, Loc: -1, Join: join, NullableSide: nullable,
			})
		}
	case *ast.TableName:
		*out = append(*out, dialect.RelRef{
			Table: v.Name.O, Schema: v.Schema.O, Loc: -1, Join: join, NullableSide: nullable,
		})
	}
}

// subTree wraps a subquery node (a derived-table body or a CTE body)
// in its own facade for recursive analysis. The sql text is dropped:
// relation locations inside subtrees stay -1, which the analyzer
// treats as "no fragment-range information" (guard skipping is a
// precision aid there, not a soundness requirement — R2 keeps guarded
// join columns out of the result).
func subTree(node ast.StmtNode) *tree { return &tree{stmts: []ast.StmtNode{node}} }

// HasSetOperation reports a statement-level set operation.
func (t *tree) HasSetOperation() bool {
	_, ok := t.first().(*ast.SetOprStmt)
	return ok
}

// SetOpBranches flattens a statement-level set operation into its leaf
// query cores (SetOprSelectList nesting = parenthesized operands) in
// document order. TiDB relation nodes carry no offsets, so every
// branch's relations are located in ONE forward pass over the original
// SQL in set-operation mode, which sees through parenthesized operands.
// Clauses owned by a SetOprStmt/SetOprSelectList (the set-level WITH,
// ORDER BY, LIMIT) belong to no branch.
// NestedCores is nil: nested-core weaving (design 14 §14) is enabled on
// PostgreSQL only, so a designated read in a CTE body or FROM subquery
// stays a hidden read the weaver refuses.
func (t *tree) NestedCores() []dialect.Tree { return nil }

func (t *tree) SetOpBranches() []dialect.Tree {
	so, ok := t.first().(*ast.SetOprStmt)
	if !ok || so.SelectList == nil {
		return nil
	}
	var leaves []*ast.SelectStmt
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		switch v := n.(type) {
		case *ast.SetOprSelectList:
			for _, s := range v.Selects {
				walk(s)
			}
		case *ast.SetOprStmt:
			if v.SelectList != nil {
				walk(v.SelectList)
			}
		case *ast.SelectStmt:
			leaves = append(leaves, v)
		}
	}
	walk(so.SelectList)

	per := make([][]dialect.RelRef, len(leaves))
	var flat []dialect.RelRef
	for i, l := range leaves {
		if l.From != nil {
			collectJoin(l.From.TableRefs, dialect.JoinBase, false, &per[i])
		}
		flat = append(flat, per[i]...)
	}
	locateRelationsIn(t.sql, flat, true)
	out := make([]dialect.Tree, len(leaves))
	k := 0
	for i, l := range leaves {
		rels := make([]dialect.RelRef, len(per[i]))
		copy(rels, flat[k:k+len(per[i])])
		k += len(per[i])
		out[i] = &branchTree{tree: subTree(l), rels: rels}
	}
	return out
}

// branchTree is a set-operation branch's sub-facade: an ordinary
// subTree whose Relations are the ones located against the whole
// statement's SQL (a bare subTree has no SQL text, hence no locations).
type branchTree struct {
	*tree
	rels []dialect.RelRef
}

func (b *branchTree) Relations() []dialect.RelRef { return b.rels }

// HasUnresolvableProvenance: the protocol's org_table carries no
// database qualifier, so ANY db-qualified reference anywhere in the
// statement can be attributed to a same-named table of the connected
// database — every name-keyed attribution becomes untrustworthy.
func (t *tree) HasUnresolvableProvenance() bool {
	for _, tr := range t.DeepTables() {
		if tr.Schema != "" {
			return true
		}
	}
	return false
}

// DerivedRels collects FROM-reachable derived tables with
// sub-facades, tracking null-extension exactly like collectJoin.
func (t *tree) DerivedRels() []dialect.SubRel {
	var out []dialect.SubRel
	switch s := t.first().(type) {
	case *ast.SelectStmt:
		if s.From != nil {
			collectDerived(s.From.TableRefs, false, &out)
		}
	case *ast.UpdateStmt:
		if s.TableRefs != nil {
			collectDerived(s.TableRefs.TableRefs, false, &out)
		}
	case *ast.DeleteStmt:
		if s.TableRefs != nil {
			collectDerived(s.TableRefs.TableRefs, false, &out)
		}
	}
	return out
}

func collectDerived(node ast.ResultSetNode, nullable bool, out *[]dialect.SubRel) {
	switch v := node.(type) {
	case *ast.Join:
		leftNullable, rightNullable := nullable, nullable
		switch v.Tp {
		case ast.LeftJoin:
			rightNullable = true
		case ast.RightJoin:
			leftNullable = true
		}
		if v.Left != nil {
			collectDerived(v.Left, leftNullable, out)
		}
		if v.Right != nil {
			collectDerived(v.Right, rightNullable, out)
		}
	case *ast.TableSource:
		switch s := v.Source.(type) {
		case *ast.TableName:
		case *ast.Join: // parenthesized join
			collectDerived(s, nullable, out)
		case ast.StmtNode: // derived table (SELECT …/set op) AS alias
			*out = append(*out, dialect.SubRel{
				Alias: v.AsName.O, NullableSide: nullable, Lateral: v.Lateral,
				Columns: identNames(v.ColumnNames), Tree: subTree(s),
			})
		}
	}
}

func (t *tree) MergedColumns() (using []string, natural bool) {
	return dialect.MergedNames(t.MergingJoins())
}

func (t *tree) MergingJoins() []dialect.MergingJoin {
	var out []dialect.MergingJoin
	// walk returns how many relations node has; the first one's index is from.
	var walk func(node ast.ResultSetNode, from int) int
	walk = func(node ast.ResultSetNode, from int) int {
		if ts, ok := node.(*ast.TableSource); ok {
			if j, ok := ts.Source.(*ast.Join); ok { // parenthesized
				node = j
			}
		}
		j, ok := node.(*ast.Join)
		if !ok {
			var rels []dialect.RelRef
			collectJoin(node, dialect.JoinBase, false, &rels)
			return len(rels)
		}
		at, merges := len(out), j.NaturalJoin || len(j.Using) > 0
		if merges {
			mj := dialect.MergingJoin{Natural: j.NaturalJoin}
			for _, c := range j.Using {
				mj.Using = append(mj.Using, c.Name.O)
			}
			out = append(out, mj)
		}
		left := walk(j.Left, from)
		right := walk(j.Right, from+left)
		if merges {
			out[at].Left = dialect.RelRange{From: from, To: from + left}
			out[at].Right = dialect.RelRange{From: from + left, To: from + left + right}
		}
		return left + right
	}
	switch s := t.first().(type) {
	case *ast.SelectStmt:
		if s.From != nil {
			walk(s.From.TableRefs, 0)
		}
	case *ast.UpdateStmt:
		if s.TableRefs != nil {
			walk(s.TableRefs.TableRefs, 0)
		}
	case *ast.DeleteStmt:
		if s.TableRefs != nil {
			walk(s.TableRefs.TableRefs, 0)
		}
	}
	return out
}

// StarMerges reports how the FROM joins merge a star's columns. MySQL puts
// the right side of a merging RIGHT JOIN first and moves the relations of
// any RIGHT JOIN below a merging one, so ok is false when both are present.
// It is false for a NATURAL join too: which columns that merges depends on
// INVISIBLE ones, which the catalog does not tell apart.
func (t *tree) StarMerges() (using [][]string, ok bool) {
	s := t.sel()
	if s == nil || s.From == nil {
		return nil, false
	}
	var merges, natural, reorders bool
	var walk func(ast.ResultSetNode)
	walk = func(node ast.ResultSetNode) {
		switch v := node.(type) {
		case *ast.Join:
			walk(v.Left)
			if v.Right == nil {
				return
			}
			right := len(using)
			walk(v.Right)
			natural = natural || v.NaturalJoin
			reorders = reorders || v.Tp == ast.RightJoin || len(using) != right+1
			if len(v.Using) > 0 {
				merges = true
				for _, c := range v.Using {
					using[right] = append(using[right], c.Name.O)
				}
			}
		case *ast.TableSource:
			if j, isJoin := v.Source.(*ast.Join); isJoin { // parenthesized join
				walk(j)
				return
			}
			using = append(using, nil)
		case *ast.TableName:
			using = append(using, nil)
		}
	}
	walk(s.From.TableRefs)
	if natural || merges && reorders {
		return nil, false
	}
	return using, true
}

// CTEs returns the statement's WITH-list definitions. MySQL CTE
// bodies are always queries, so Tree is always non-nil.
func (t *tree) CTEs() []dialect.CTEDef {
	var wc *ast.WithClause
	switch s := t.first().(type) {
	case *ast.SelectStmt:
		wc = s.With
	case *ast.SetOprStmt:
		wc = s.With
	case *ast.UpdateStmt:
		wc = s.With
	case *ast.DeleteStmt:
		wc = s.With
	}
	if wc == nil {
		return nil
	}
	var out []dialect.CTEDef
	for _, c := range wc.CTEs {
		def := dialect.CTEDef{Name: c.Name.O, Recursive: wc.IsRecursive || c.IsRecursive,
			Columns: identNames(c.ColNameList)}
		if c.Query != nil {
			if body, ok := c.Query.Query.(ast.StmtNode); ok {
				def.Tree = subTree(body)
			}
		}
		out = append(out, def)
	}
	return out
}

func identNames(ids []ast.CIStr) []string {
	var out []string
	for _, id := range ids {
		out = append(out, id.O)
	}
	return out
}

// HasGroupingSets reports MySQL's GROUP BY … WITH ROLLUP, which nulls
// grouping columns in super-aggregate rows.
func (t *tree) HasGroupingSets() bool {
	s := t.sel()
	return s != nil && s.GroupBy != nil && s.GroupBy.Rollup
}

// locateRelations assigns Loc to each named relation by scanning the
// SQL token stream left to right, tracking FROM-clause context. A
// relation name in FROM position is preceded by
// FROM/JOIN/STRAIGHT_JOIN/INTO/UPDATE (keyword predecessors, always
// valid), or by ','/'(' — but those two are structural ONLY inside a
// FROM/JOIN region: a comma in the SELECT list or a function-argument
// list, and parens introducing a SELECT-list/expression/function-call
// value or an index hint, are NOT FROM openings. A '.' predecessor
// introduces the table half of a db-qualified name whose qualifier was
// itself in FROM position (`db.t`). Subqueries and (VALUES …) table
// constructors (parens whose first token is SELECT/WITH/VALUES) are
// skipped whole; so are opaque parens outside table-factor position.
//
// The scan is a single forward pass: scanFor resumes the shared position
// and context, so the relations must be supplied in source order
// (collectJoin produces them left to right).
func locateRelations(sql string, rels []dialect.RelRef) {
	locateRelationsIn(sql, rels, false)
}

// locateRelationsIn is locateRelations with an optional set-operation
// mode (design 14 §13): with setOp, a '(' in set-operation OPERAND
// position — the statement start, directly after UNION/INTERSECT/EXCEPT
// (optionally followed by ALL/DISTINCT), or directly inside another such
// paren — opens a parenthesized operand, which is transparent instead of
// being skipped whole like a subquery, so the relations of every branch
// of `(SELECT …) UNION (SELECT …)` are located. Every other paren keeps
// its ordinary treatment; in particular a quantified `> ALL (SELECT …)`
// subquery is not in operand position (its ALL does not follow a set
// operator) and stays opaque.
func locateRelationsIn(sql string, rels []dialect.RelRef, setOp bool) {
	src := []byte(sql)
	// opState tracks set-operation operand position: 0 = not an operand
	// position; 1 = directly after a set operator; 2 = after its ALL /
	// DISTINCT quantifier; 3 = the statement start or directly inside a
	// transparent operand paren.
	opState := 3
	profile := Profile{}
	pos := 0
	prev := ""                  // previous significant token, uppercased for idents
	inFrom := false             // are we inside a FROM/JOIN table-reference region
	prevIdentInFrom := false    // was the previous ident in FROM position
	dotQualifierInFrom := false // set when a '.' follows such an ident
	aliasSlot := false          // an optional table-alias slot is open here

	next := func() (dialect.Token, bool) {
		for {
			tok, err := profile.NextToken(src, pos)
			if err != nil || tok.Kind == dialect.KindEOF {
				return tok, false
			}
			pos = tok.End
			switch tok.Kind {
			case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
				continue
			}
			return tok, true
		}
	}
	// skipParen consumes tokens until the matching ')' (the '(' has
	// already been consumed).
	var skipParen func()
	skipParen = func() {
		for {
			tok, ok := next()
			if !ok {
				return
			}
			switch tok.Kind {
			case dialect.KindLParen:
				skipParen()
			case dialect.KindRParen:
				return
			}
		}
	}

	// scanFor advances until an ident token equal to name in FROM
	// position; returns its start offset or -1 when the stream ends.
	scanFor := func(name string) int {
		for {
			tok, ok := next()
			if !ok {
				return -1
			}
			operandPos := setOp && opState != 0
			nextState := 0
			if tok.Kind == dialect.KindIdent {
				switch u := dialect.ASCIIUpper(tok.Text); {
				case u == "UNION" || u == "INTERSECT" || u == "EXCEPT":
					nextState = 1
				case (u == "ALL" || u == "DISTINCT") && opState == 1:
					nextState = 2
				}
			}
			opState = nextState
			switch tok.Kind {
			case dialect.KindLParen:
				// Peek: subqueries and (VALUES …) table constructors are
				// opaque and skipped whole. A parenthesized table-references
				// group is transparent ONLY when the '(' sits at a
				// table-factor start inside a FROM region; every other paren
				// (function call, expression, index/partition hint, ON
				// condition) is opaque so its contents never match.
				aliasSlot = false
				save := pos
				peek, ok2 := next()
				if operandPos && ok2 && (peek.Kind == dialect.KindLParen || peek.Kind == dialect.KindIdent) {
					// A parenthesized set-operation operand (setOp mode
					// only): transparent, so its relations are located.
					pos = save
					opState = 3
					prev = setOpParenPrev
					prevIdentInFrom = false
					continue
				}
				if ok2 && peek.Kind == dialect.KindIdent {
					if u := dialect.ASCIIUpper(peek.Text); u == "SELECT" || u == "WITH" || u == "VALUES" {
						cteBody := prev == "AS"
						skipParen()
						if setOp && cteBody {
							// `name AS (…)` closes a WITH-list body: what
							// follows is another CTE (after a ',') or the
							// set operation's first operand, which may be
							// parenthesized.
							opState = 3
						}
						prev = ")"
						prevIdentInFrom = false
						continue
					}
				}
				pos = save
				if inFrom && tableFactorStart(prev) {
					// Transparent grouping paren: the '(' is a valid
					// predecessor for the table factor that follows.
					prev = "("
					prevIdentInFrom = false
				} else {
					skipParen()
					prev = ")"
					prevIdentInFrom = false
				}
			case dialect.KindIdent, dialect.KindQuotedIdent:
				tokName := tok.Text
				if tok.Kind == dialect.KindQuotedIdent {
					tokName = strings.ReplaceAll(tokName[1:len(tokName)-1], "``", "`")
				}
				inPos := keywordPred(prev) ||
					(prev == "," && inFrom) ||
					prev == "(" || // set only for a transparent grouping paren
					(prev == "." && dotQualifierInFrom)
				match := tokName == name && inPos
				// aliasSlot: the previous token left an optional table-alias
				// slot open — either a relation in FROM position, or a
				// `relation AS` pair. A NON-RESERVED keyword landing here is
				// that bare alias, not a clause, so it must not close the
				// FROM region (`FROM t1 offset, t2` / `FROM t1 AS offset,
				// t2`: `offset` aliases t1, and closing here would orphan t2
				// at Loc=-1). A RESERVED closer (WHERE/GROUP/…) can never be
				// a bare alias, so it still closes even in this slot.
				curAlias := aliasSlot
				aliasSlot = false
				if tok.Kind == dialect.KindIdent {
					u := dialect.ASCIIUpper(tok.Text)
					// STRAIGHT_JOIN has TWO positions in MySQL: a join
					// operator (`a STRAIGHT_JOIN b`, always inside an already
					// open FROM region) and a SELECT modifier (`SELECT
					// STRAIGHT_JOIN col …`, among the select options like
					// SQL_CALC_FOUND_ROWS/DISTINCT). A modifier occurrence —
					// reached with NO FROM region open and not itself in
					// relation position — must NOT open the region or
					// introduce the following identifier as a relation, or a
					// bare select-list column equal to a table name would be
					// pinned at its select-list offset. Neutralize prev so it
					// is not a keyword predecessor for the next token; the
					// join-operator form (inFrom already true) falls through
					// and opens/continues the region as before.
					if u == "STRAIGHT_JOIN" && !inFrom && !inPos {
						prev = selectOptionPrev
					} else {
						prev = u
						// FROM-region state: openers enter it, clause-enders
						// leave it. This gates the structural ',' predecessor so
						// a `GROUP BY a, b` comma is never a table separator.
						// A keyword that ARRIVED in FROM position (inPos) is
						// being used as a non-reserved UNQUOTED table name —
						// MySQL allows `FROM offset o, t2`, where `offset` is a
						// relation, not the OFFSET clause. It is consumed as a
						// relation here, so it must NOT also close the region and
						// orphan the following comma-joined relation (Loc=-1).
						// Likewise an alias-capable keyword filling an alias slot.
						// Only a closer NOT in relation position and NOT filling
						// an alias slot ends the region.
						if !inPos {
							if isFromOpener(u) {
								inFrom = true
							} else if isFromCloser(u) && (!curAlias || !isAliasCapableCloser(u)) {
								inFrom = false
							}
						}
						// Reopen the alias slot for the NEXT token: after a
						// relation in FROM position, or after an `AS` that itself
						// sat in an alias slot (`relation AS <alias>`).
						if inPos || (curAlias && u == "AS") {
							aliasSlot = true
						}
					}
				} else {
					// A quoted identifier is never a keyword: keep its
					// content out of `prev` so a relation named e.g.
					// `FROM` cannot act as the FROM keyword for the next
					// token, and it never opens/closes the FROM region. Its
					// FROM-position status still flows through
					// prevIdentInFrom for a following qualified name.
					prev = quotedIdentPrev
					// A quoted relation may still take an alias next.
					if inPos {
						aliasSlot = true
					}
				}
				prevIdentInFrom = inPos
				if match {
					return tok.Start
				}
			default:
				// Punctuation (',', '.', operators) never fills an alias
				// slot; the next relation after a ',' opens a fresh one.
				aliasSlot = false
				if tok.Text == "." {
					dotQualifierInFrom = prevIdentInFrom
				}
				prev = tok.Text
				prevIdentInFrom = false
			}
		}
	}

	for i := range rels {
		if rels[i].Table == "" {
			continue
		}
		rels[i].Loc = scanFor(rels[i].Table)
	}
}

// quotedIdentPrev is the `prev` sentinel recorded after a backquoted
// identifier: a non-keyword, non-punctuation marker so quoted content can
// never be read as a FROM-introducing token.
const quotedIdentPrev = "\x00quoted"

// setOpParenPrev is the neutral `prev` sentinel recorded for a
// transparent set-operation operand paren (locateRelationsIn): like
// selectOptionPrev it neither opens the FROM region nor introduces the
// following token as a relation.
const setOpParenPrev = "\x00setop("

// selectOptionPrev is the neutral `prev` sentinel recorded for a
// STRAIGHT_JOIN seen in SELECT-modifier position (like
// SQL_CALC_FOUND_ROWS). It is a non-keyword, non-punctuation marker so
// that occurrence neither opens the FROM region nor acts as a
// relation-introducing predecessor for the following token.
const selectOptionPrev = "\x00option"

// keywordPred reports whether prev is a keyword that directly introduces
// a relation name, valid anywhere (these keywords only appear as FROM
// openers at statement depth; nested occurrences are skipped whole).
// '.' is deliberately excluded: a qualified name's '.' is handled with a
// qualifier-in-FROM check so a `x.y` column reference is not mistaken for
// a relation. ','/'(' are excluded here — they are structural predecessors
// gated on FROM context by the caller.
func keywordPred(prev string) bool {
	switch prev {
	case "FROM", "JOIN", "STRAIGHT_JOIN", "INTO", "UPDATE":
		return true
	}
	return false
}

// tableFactorStart reports whether prev marks the start of a table factor,
// where a '(' opens a parenthesized table-references group (transparent)
// rather than an expression or index hint (opaque).
func tableFactorStart(prev string) bool {
	switch prev {
	case "FROM", "JOIN", "STRAIGHT_JOIN", "INTO", "UPDATE", ",", "(":
		return true
	}
	return false
}

// isFromOpener reports whether the uppercased keyword opens a FROM/JOIN
// table-reference region.
func isFromOpener(u string) bool {
	switch u {
	case "FROM", "JOIN", "STRAIGHT_JOIN", "INTO", "UPDATE":
		return true
	}
	return false
}

// isFromCloser reports whether the uppercased keyword ends the FROM/JOIN
// region at statement depth (the following ','/'(' are no longer
// structural). ON/USING are deliberately NOT closers: a comma after a
// join condition resumes the table-reference list (a cross join), and ON
// parens are already opaque because ON is not a table-factor start.
func isFromCloser(u string) bool {
	switch u {
	case "WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "OFFSET",
		"WINDOW", "UNION", "EXCEPT", "INTERSECT", "FOR", "LOCK",
		"SET", "VALUES", "PROCEDURE":
		return true
	}
	return false
}

// isAliasCapableCloser reports whether a FROM-region closer keyword is
// ALSO a non-reserved MySQL keyword, hence a legal bare table alias. Only
// such a keyword may fill an alias slot; when it does it is the alias, not
// the clause, so it must NOT close the region (`FROM t1 offset, t2`).
// Among the closer set only OFFSET is non-reserved — WHERE/GROUP/HAVING/
// ORDER/LIMIT/WINDOW/UNION/EXCEPT/INTERSECT/FOR/LOCK/SET/VALUES/PROCEDURE
// are all reserved and so can never stand as a bare alias (they still
// close even directly after a relation, e.g. `FROM offset GROUP BY …`).
func isAliasCapableCloser(u string) bool {
	return u == "OFFSET"
}

// ColumnRefs walks the statement collecting every column reference,
// marking those inside subquery scopes (derived tables, CTEs,
// sub-selects) for the resolver's conservative treatment.
func (t *tree) ColumnRefs() []dialect.ColRef {
	n := t.first()
	if n == nil {
		return nil
	}
	ctes := cteNames{}
	n.Accept(ctes)
	v := &colRefVisitor{sql: t.sql, root: n, ctes: ctes, sees: map[ast.Node]dialect.RelRange{}}
	if refs := tableRefs(n); refs != nil && refs.TableRefs != nil {
		v.ownFrom(refs.TableRefs, 0, dialect.RelRange{})
	}
	n.Accept(v)
	return slices.Concat(v.out, t.lockedRelations(), t.deletedRelations())
}

// relationNames reports tables as relation references. locs are their
// offsets in order; every Loc is -1 when their number differs.
func relationNames(tables []*ast.TableName, locs []int) []dialect.ColRef {
	out := make([]dialect.ColRef, len(tables))
	for i, tn := range tables {
		cr := dialect.ColRef{Relation: true, Loc: -1}
		if len(locs) == len(tables) {
			cr.Loc = locs[i]
		}
		if tn.Schema.O != "" {
			cr.Fields = append(cr.Fields, tn.Schema.O)
		}
		cr.Fields = append(cr.Fields, tn.Name.O)
		out[i] = cr
	}
	return out
}

// deletedRelations reports the table list of a multi-table DELETE
// (`DELETE o, u FROM …`, `DELETE FROM o, u USING …`): each entry names a
// relation of the FROM clause, by its alias when it has one.
func (t *tree) deletedRelations() []dialect.ColRef {
	del, ok := t.first().(*ast.DeleteStmt)
	if !ok || !del.IsMultiTable || del.Tables == nil {
		return nil
	}
	return relationNames(del.Tables.Tables, deletedNameLocs(t.sql))
}

// deletedNameLocs returns the byte offset of each table name (its last
// part) in the table list of the multi-table DELETE sql.
func deletedNameLocs(sql string) []int {
	toks := topTokens(sql)
	i := slices.IndexFunc(toks, func(t dialect.Token) bool { return isWord(t, "DELETE") }) + 1
	for i < len(toks) && isWord(toks[i], "LOW_PRIORITY", "QUICK", "IGNORE", "FROM") {
		i++
	}
	return nameListLocs(toks, i)
}

// lockedRelations reports the table list of the statement's own locking
// clause (`FOR UPDATE OF o, u`) as relation references. MySQL matches
// each name against the tables of that query block only — the alias when
// there is one — so a locking clause in a subquery never names a
// relation of this statement and is not reported.
//
// The parser gives table names no offsets: they are read from the token
// stream, the names after the last depth-0 `OF` that follows
// `FOR UPDATE` / `FOR SHARE`. When the stream does not give exactly the
// names the tree has, every Loc is -1 (the reference is still reported).
func (t *tree) lockedRelations() []dialect.ColRef {
	sel, ok := t.first().(*ast.SelectStmt)
	if !ok || !hasLock(sel) || len(sel.LockInfo.Tables) == 0 {
		return nil
	}
	return relationNames(sel.LockInfo.Tables, lockedNameLocs(t.sql))
}

// lockedNameLocs returns the byte offset of each table name (its last
// part) in the table list of the last depth-0 `FOR UPDATE OF` /
// `FOR SHARE OF` of sql.
func lockedNameLocs(sql string) []int {
	toks := topTokens(sql)
	for i := len(toks) - 1; i >= 2; i-- {
		if isWord(toks[i], "OF") && isWord(toks[i-1], "UPDATE", "SHARE") && isWord(toks[i-2], "FOR") {
			return nameListLocs(toks, i+1)
		}
	}
	return nil
}

// topTokens returns the significant tokens of sql outside parentheses.
func topTokens(sql string) []dialect.Token {
	src := []byte(sql)
	var toks []dialect.Token
	depth := 0
	for pos := 0; ; {
		tok, err := Profile{}.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return toks
		}
		pos = tok.End
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			continue
		case dialect.KindLParen:
			depth++
			continue
		case dialect.KindRParen:
			depth--
			continue
		}
		if depth == 0 {
			toks = append(toks, tok)
		}
	}
}

func isWord(t dialect.Token, words ...string) bool {
	return t.Kind == dialect.KindIdent && slices.Contains(words, dialect.ASCIIUpper(t.Text))
}

// nameListLocs reads the comma-separated table names that start at
// toks[i]. A name can be qualified, and in a DELETE end in `.*`.
func nameListLocs(toks []dialect.Token, i int) []int {
	isName := func(i int) bool {
		return i < len(toks) && (toks[i].Kind == dialect.KindIdent || toks[i].Kind == dialect.KindQuotedIdent)
	}
	isText := func(i int, text string) bool { return i < len(toks) && toks[i].Text == text }
	var locs []int
	for isName(i) {
		for isText(i+1, ".") && isName(i+2) {
			i += 2
		}
		locs = append(locs, toks[i].Start)
		if isText(i+1, ".") && isText(i+2, "*") {
			i += 2
		}
		if !isText(i+1, ",") {
			break
		}
		i += 2
	}
	return locs
}

type colRefVisitor struct {
	sql      string
	root     ast.Node
	ctes     map[string]bool // every CTE name of the statement, folded
	subDepth int
	// detached counts the enclosing WITH clauses and derived tables of the
	// root statement, whose bodies do not see its FROM clause.
	detached int
	out      []dialect.ColRef
	// scopes holds the FROM items of the enclosing subquery selects, flat,
	// with marks recording each pushed frame's start so Leave can pop it. A
	// column reference's Scope is a copy of the whole stack (the union
	// across enclosing subquery levels). The top-level select's FROM is
	// never pushed (n == root).
	scopes []dialect.ScopeItem
	marks  []int
	// selects stacks the selects, and outputs the output aliases of the
	// subqueries that the clause being walked reads, own those of the
	// statement.
	selects []*ast.SelectStmt
	outputs []string
	own     []string
	// sees maps the parts of the statement's own FROM clause that do not see
	// all of its relations to ColRef.Visible (ownFrom); seen stacks the
	// current ones.
	sees map[ast.Node]dialect.RelRange
	seen []dialect.RelRange
	// setOrder holds the ORDER BY of each set operation: it reads output
	// columns, so it sees one more item that can have any name.
	setOrder []*ast.OrderByClause
	// visible says, for the parts of a subquery's FROM clause that do not
	// see all of its items, which ones they see (fromScopes).
	visible map[ast.Node][]dialect.ScopeItem
	// hidden stacks the FROM frames set aside while a part of a select is
	// walked that sees other items than the rest of it: a WITH clause
	// (none of them) and the nodes in visible.
	hidden [][]dialect.ScopeItem
}

// ownClause returns n's select when n is a clause of a select that
// can read its output aliases (MySQL: GROUP BY, HAVING and ORDER BY).
func (v *colRefVisitor) ownClause(n ast.Node) *ast.SelectStmt {
	if len(v.selects) == 0 {
		return nil
	}
	sel := v.selects[len(v.selects)-1]
	switch x := n.(type) {
	case *ast.GroupByClause:
		if x == sel.GroupBy {
			return sel
		}
	case *ast.HavingClause:
		if x == sel.Having {
			return sel
		}
	case *ast.OrderByClause:
		if x == sel.OrderBy {
			return sel
		}
	}
	return nil
}

func outputAliases(sel *ast.SelectStmt) []string {
	var out []string
	if sel.Fields != nil {
		for _, f := range sel.Fields.Fields {
			if f.AsName.O != "" {
				out = append(out, f.AsName.O)
			}
		}
	}
	return out
}

// rootDerived reports whether n is a derived table of the root statement
// that does not see the items before it.
func (v *colRefVisitor) rootDerived(n ast.Node) bool {
	ts, ok := n.(*ast.TableSource)
	if !ok || v.subDepth > 0 || ts.Lateral {
		return false
	}
	switch ts.Source.(type) {
	case *ast.TableName, *ast.Join:
		return false
	}
	return true
}

// narrow sets the current select's frame aside and shows items instead;
// widen undoes it. The root select has no frame: nothing to hide.
func (v *colRefVisitor) narrow(items []dialect.ScopeItem) {
	if len(v.marks) == 0 {
		v.hidden = append(v.hidden, nil)
		return
	}
	m := v.marks[len(v.marks)-1]
	v.hidden = append(v.hidden, slices.Clone(v.scopes[m:]))
	v.scopes = append(v.scopes[:m], items...)
}

func (v *colRefVisitor) widen() {
	last := len(v.hidden) - 1
	if len(v.marks) > 0 {
		v.scopes = append(v.scopes[:v.marks[len(v.marks)-1]], v.hidden[last]...)
	}
	v.hidden = v.hidden[:last]
}

func (v *colRefVisitor) Enter(n ast.Node) (ast.Node, bool) {
	if items, ok := v.visible[n]; ok {
		v.narrow(items)
	}
	if v.rootDerived(n) {
		v.detached++
	}
	if sel := v.ownClause(n); sel == v.root && sel != nil {
		v.own = outputAliases(sel)
	} else if sel != nil {
		v.outputs = append(v.outputs, outputAliases(sel)...)
	}
	if rels, ok := v.sees[n]; ok {
		v.seen = append(v.seen, rels)
	}
	switch x := n.(type) {
	case *ast.SetOprStmt:
		if x.OrderBy != nil {
			v.setOrder = append(v.setOrder, x.OrderBy)
		}
	case *ast.OrderByClause:
		if slices.Contains(v.setOrder, x) {
			v.scopes = append(v.scopes, dialect.ScopeItem{})
		}
	case *ast.SubqueryExpr:
		v.subDepth++
	case *ast.SelectStmt:
		v.selects = append(v.selects, x)
		if n != v.root {
			v.subDepth++
			v.marks = append(v.marks, len(v.scopes))
			if x.From != nil {
				v.scopes = append(v.scopes, v.fromScopes(x.From.TableRefs, nil)...)
			}
		}
	case *ast.WithClause:
		// CTE bodies see only the enclosing scope, never the FROM names
		// of the select that defines the WITH.
		if v.subDepth == 0 {
			v.detached++
		}
		v.narrow(nil)
	case *ast.ColumnNameExpr:
		v.column(x.Name, x.OriginTextPosition())
	case *ast.DefaultExpr: // DEFAULT(col); Accept does not visit the name
		if x.Name != nil {
			v.column(x.Name, v.argumentLocs(x.OriginTextPosition(), 1)[0])
		}
	case *ast.MatchAgainst:
		locs := v.argumentLocs(x.OriginTextPosition(), len(x.ColumnNames))
		for i, c := range x.ColumnNames {
			v.column(c, locs[i])
		}
	case *ast.SelectField:
		if x.WildCard != nil && v.subDepth == 0 {
			cr := dialect.ColRef{Star: true, Loc: x.Offset}
			if x.WildCard.Schema.O != "" {
				cr.Fields = append(cr.Fields, x.WildCard.Schema.O)
			}
			if x.WildCard.Table.O != "" {
				cr.Fields = append(cr.Fields, x.WildCard.Table.O)
			}
			v.out = append(v.out, cr)
		}
	}
	return n, false
}

// argumentLocs returns the offsets of the n column names in the
// parentheses behind the function word at loc, whose names the parser
// gives no offset. All are loc when the text does not hold n of them.
func (v *colRefVisitor) argumentLocs(loc, n int) []int {
	src := []byte(v.sql)
	var locs []int
	for pos, inside, next := loc, false, true; loc >= 0; {
		tok, err := Profile{}.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF || inside && tok.Kind == dialect.KindRParen {
			break
		}
		pos = tok.End
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
		case dialect.KindLParen:
			inside = true
		case dialect.KindComma:
			next = true
		default:
			if inside && next {
				locs, next = append(locs, tok.Start), false
			}
		}
	}
	if len(locs) != n {
		return slices.Repeat([]int{loc}, n)
	}
	return locs
}

func (v *colRefVisitor) column(name *ast.ColumnName, loc int) {
	cr := dialect.ColRef{
		Loc: loc, InSubquery: v.subDepth > 0, Detached: v.detached > 0,
		Scope: slices.Clone(v.scopes), ScopeAliases: dialect.ScopeNames(v.scopes), ScopeOutputs: slices.Clone(v.outputs),
		Outputs: v.own,
	}
	if len(v.seen) > 0 {
		cr.Visible = v.seen[len(v.seen)-1]
	}
	if name.Schema.O != "" {
		cr.Fields = append(cr.Fields, name.Schema.O)
	}
	if name.Table.O != "" {
		cr.Fields = append(cr.Fields, name.Table.O)
	}
	cr.Fields = append(cr.Fields, name.Name.O)
	v.out = append(v.out, cr)
}

func (v *colRefVisitor) Leave(n ast.Node) (ast.Node, bool) {
	switch x := n.(type) {
	case *ast.OrderByClause:
		if slices.Contains(v.setOrder, x) {
			v.scopes = v.scopes[:len(v.scopes)-1]
		}
	case *ast.SubqueryExpr:
		v.subDepth--
	case *ast.SelectStmt:
		if n != v.root {
			v.subDepth--
			last := len(v.marks) - 1
			v.scopes = v.scopes[:v.marks[last]]
			v.marks = v.marks[:last]
		}
		v.selects = v.selects[:len(v.selects)-1]
	case *ast.WithClause:
		v.widen()
		if v.subDepth == 0 {
			v.detached--
		}
	}
	if _, ok := v.sees[n]; ok {
		v.seen = v.seen[:len(v.seen)-1]
	}
	if sel := v.ownClause(n); sel == v.root && sel != nil {
		v.own = nil
	} else if sel != nil {
		v.outputs = v.outputs[:len(v.outputs)-len(outputAliases(sel))]
	}
	if v.rootDerived(n) {
		v.detached--
	}
	if _, ok := v.visible[n]; ok {
		v.widen()
	}
	return n, true
}

func (v *colRefVisitor) setVisible(n ast.Node, items []dialect.ScopeItem) {
	if v.visible == nil {
		v.visible = map[ast.Node][]dialect.ScopeItem{}
	}
	v.visible[n] = items
}

// fromScopes returns the items under node, a part of a FROM clause, in text
// order. It records in visible what a derived table and a join's ON see of
// them: a derived table nothing, or the items before it (left) when it is
// LATERAL, and an ON its own join's two sides. MySQL looks any other name
// up in the enclosing query.
func (v *colRefVisitor) fromScopes(node ast.ResultSetNode, left []dialect.ScopeItem) []dialect.ScopeItem {
	switch x := node.(type) {
	case *ast.Join:
		if x == nil || x.Left == nil {
			return nil
		}
		items := v.fromScopes(x.Left, left)
		if x.Right != nil {
			items = append(items, v.fromScopes(x.Right, slices.Concat(left, items))...)
		}
		if x.On != nil {
			v.setVisible(x.On, slices.Clone(items))
		}
		return items
	case *ast.TableSource:
		it := dialect.ScopeItem{Name: x.AsName.O, Aliased: x.AsName.O != ""}
		switch src := x.Source.(type) {
		case *ast.Join:
			return v.fromScopes(src, left)
		case *ast.TableName:
			if it.Name == "" {
				it.Name = src.Name.O
			}
			if src.Schema.O != "" || !v.ctes[(Profile{}).FoldRelationMay(src.Name.O)] {
				it.Table, it.Schema = src.Name.O, src.Schema.O
			}
		default:
			v.setVisible(x, nil)
			if x.Lateral {
				v.setVisible(x, left)
			}
		}
		return []dialect.ScopeItem{it}
	}
	return []dialect.ScopeItem{{}}
}

// tableRefs returns the FROM clause of a statement that reads one.
func tableRefs(n ast.Node) *ast.TableRefsClause {
	switch s := n.(type) {
	case *ast.SelectStmt:
		return s.From
	case *ast.UpdateStmt:
		return s.TableRefs
	case *ast.DeleteStmt:
		return s.TableRefs
	}
	return nil
}

// ownFrom is fromScopes for the FROM clause of the statement itself: it
// fills sees with parts of Relations. node's first relation has the index
// first, and left are those before it; it returns how many node has.
func (v *colRefVisitor) ownFrom(node ast.ResultSetNode, first int, left dialect.RelRange) int {
	switch x := node.(type) {
	case *ast.Join:
		if x == nil || x.Left == nil {
			return 0
		}
		n := v.ownFrom(x.Left, first, left)
		if x.Right != nil {
			n += v.ownFrom(x.Right, first+n, left.Extend(first, first+n))
		}
		if x.On != nil {
			v.sees[x.On] = dialect.RelRange{From: first, To: first + n}
		}
		return n
	case *ast.TableSource:
		if j, ok := x.Source.(*ast.Join); ok {
			return v.ownFrom(j, first, left)
		}
		if x.Lateral {
			v.sees[x] = left
		}
	}
	var rels []dialect.RelRef
	collectJoin(node, dialect.JoinBase, false, &rels)
	return len(rels)
}

// cteNames collects every CTE name, folded.
type cteNames map[string]bool

func (c cteNames) Enter(n ast.Node) (ast.Node, bool) {
	if w, ok := n.(*ast.WithClause); ok {
		for _, cte := range w.CTEs {
			c[(Profile{}).FoldRelationMay(cte.Name.O)] = true
		}
	}
	return n, false
}

func (c cteNames) Leave(n ast.Node) (ast.Node, bool) { return n, true }

// DeepTables walks the whole statement and collects every TableName —
// subqueries and CTE bodies included, and CTE-name references with
// them (conservative, design 14 §11.1). TiDB relation nodes carry no
// byte offsets, so Loc is -1 throughout.
func (t *tree) DeepTables() []dialect.TableRef {
	n := t.first()
	if n == nil {
		return nil
	}
	v := &tableNameVisitor{}
	n.Accept(v)
	return v.out
}

type tableNameVisitor struct {
	out []dialect.TableRef
}

func (v *tableNameVisitor) Enter(n ast.Node) (ast.Node, bool) {
	if tn, ok := n.(*ast.TableName); ok {
		v.out = append(v.out, dialect.TableRef{Name: tn.Name.O, Schema: tn.Schema.O, Loc: -1})
	}
	return n, false
}

func (v *tableNameVisitor) Leave(n ast.Node) (ast.Node, bool) { return n, true }

func (t *tree) TargetItems() []dialect.TargetItem {
	sel := t.sel()
	if sel == nil || sel.Fields == nil {
		return nil
	}
	var out []dialect.TargetItem
	for _, f := range sel.Fields.Fields {
		item := dialect.TargetItem{Name: f.AsName.O, Loc: f.Offset}
		if f.WildCard != nil {
			item.Star = true
			item.Qualifier = f.WildCard.Table.O
		}
		switch e := f.Expr.(type) {
		case *ast.FuncCallExpr:
			// A schema-qualified call (`mydb.count(x)`) invokes a STORED
			// function that merely shares a builtin's name — it is not the
			// total builtin. Leaving FuncName blank keeps the nullability
			// analyzer's funcWhitelist/strictAggs from matching it, so its
			// column is not narrowed to non-nullable on a false pretense.
			// MySQL matches builtin names ASCII-only (`İFNULL(…)` is a
			// stored-function lookup on 8.4), so never TiDB's
			// strings.ToLower-folded FnName.L.
			if e.Schema.O == "" {
				item.FuncName = dialect.ASCIILower(e.FnName.O)
			}
		case *ast.AggregateFuncExpr:
			item.FuncName = dialect.ASCIILower(e.F)
			// MySQL has no FILTER clause, and window functions parse
			// as WindowFuncExpr — a plain aggregate over one bare
			// column qualifies.
			if len(e.Args) == 1 {
				if cn, ok := e.Args[0].(*ast.ColumnNameExpr); ok {
					item.AggArg = columnPath(cn.Name)
				}
			}
		}
		item.Column = bareColumn(f.Expr)
		item.Total = totalExpr(f.Expr)
		out = append(out, item)
	}
	return out
}

// bareColumn returns the column path of a column reference, looking through
// parentheses only: MySQL reports `(x.n)` like `x.n`.
func bareColumn(e ast.ExprNode) []string {
	for {
		switch v := e.(type) {
		case *ast.ParenthesesExpr:
			e = v.Expr
		case *ast.ColumnNameExpr:
			return columnPath(v.Name)
		default:
			return nil
		}
	}
}

func columnPath(n *ast.ColumnName) []string {
	var out []string
	if n.Table.O != "" {
		out = append(out, n.Table.O)
	}
	out = append(out, n.Name.O)
	return out
}

// totalExpr reports a data-independent never-NULL expression (see
// dialect.TargetItem.Total).
func totalExpr(e ast.ExprNode) bool {
	switch v := e.(type) {
	case ast.ValueExpr:
		return v.GetValue() != nil
	case *ast.ExistsSubqueryExpr:
		return true
	case *ast.IsNullExpr, *ast.IsTruthExpr:
		return true
	case *ast.ParenthesesExpr:
		return totalExpr(v.Expr)
	case *ast.FuncCastExpr:
		// MySQL CAST returns NULL on conversion failure — never total.
		return false
	case *ast.FuncCallExpr:
		if dialect.ASCIILower(v.FnName.O) == "coalesce" {
			for _, arg := range v.Args {
				if totalExpr(arg) {
					return true
				}
			}
		}
		return false
	}
	return false
}

func (t *tree) HasGroupBy() bool {
	s := t.sel()
	return s != nil && s.GroupBy != nil && len(s.GroupBy.Items) > 0
}

// NotNullConjuncts finds depth-0 WHERE conjuncts of the exact form
// `col IS NOT NULL`.
func (t *tree) NotNullConjuncts() []dialect.ColRef {
	var where ast.ExprNode
	switch s := t.first().(type) {
	case *ast.SelectStmt:
		where = s.Where
	case *ast.UpdateStmt:
		where = s.Where
	case *ast.DeleteStmt:
		where = s.Where
	}
	var nodes []ast.ExprNode
	flattenConjunctNodes(where, &nodes)
	var out []dialect.ColRef
	for _, c := range nodes {
		nt, ok := c.(*ast.IsNullExpr)
		if !ok || !nt.Not {
			continue
		}
		cn, ok := nt.Expr.(*ast.ColumnNameExpr)
		if !ok {
			continue
		}
		out = append(out, dialect.ColRef{
			Fields: columnPath(cn.Name), Loc: nt.OriginTextPosition(),
		})
	}
	return out
}

func flattenConjunctNodes(e ast.ExprNode, out *[]ast.ExprNode) {
	switch v := e.(type) {
	case nil:
		return
	case *ast.ParenthesesExpr:
		flattenConjunctNodes(v.Expr, out)
	case *ast.BinaryOperationExpr:
		if v.Op == opcode.LogicAnd {
			flattenConjunctNodes(v.L, out)
			flattenConjunctNodes(v.R, out)
			return
		}
		*out = append(*out, v)
	default:
		*out = append(*out, e)
	}
}

func (t *tree) TopConjunctLocs() []int {
	var where ast.ExprNode
	switch s := t.first().(type) {
	case *ast.SelectStmt:
		where = s.Where
	case *ast.UpdateStmt:
		where = s.Where
	case *ast.DeleteStmt:
		where = s.Where
	}
	var locs []int
	flattenConjuncts(where, &locs)
	return locs
}

func (t *tree) HavingConjunctLocs() []int {
	sel, ok := t.first().(*ast.SelectStmt)
	if !ok || sel.Having == nil {
		return nil
	}
	var locs []int
	flattenConjuncts(sel.Having.Expr, &locs)
	return locs
}

// flattenConjuncts mirrors the PostgreSQL facade's semantics: parens
// are transparent (pg_query drops them from the AST), and nested ANDs
// flatten.
func flattenConjuncts(e ast.ExprNode, out *[]int) {
	switch v := e.(type) {
	case nil:
		return
	case *ast.ParenthesesExpr:
		flattenConjuncts(v.Expr, out)
	case *ast.BinaryOperationExpr:
		if v.Op == opcode.LogicAnd {
			flattenConjuncts(v.L, out)
			flattenConjuncts(v.R, out)
			return
		}
		*out = append(*out, v.OriginTextPosition())
	default:
		*out = append(*out, e.OriginTextPosition())
	}
}

func (t *tree) OrderByLocs() []int {
	sel := t.sel()
	if sel == nil || sel.OrderBy == nil {
		return nil
	}
	var locs []int
	for _, it := range sel.OrderBy.Items {
		loc := it.Expr.OriginTextPosition()
		if p, ok := it.Expr.(*ast.ParenthesesExpr); ok {
			loc = p.Expr.OriginTextPosition()
		}
		locs = append(locs, loc)
	}
	return locs
}

func (t *tree) OrderByNameLocs() []int {
	sel := t.sel()
	if sel == nil || sel.OrderBy == nil {
		return nil
	}
	return bareNameLocs(sel.OrderBy.Items)
}

func (t *tree) GroupByNameLocs() []int {
	sel := t.sel()
	if sel == nil || sel.GroupBy == nil {
		return nil
	}
	return bareNameLocs(sel.GroupBy.Items)
}

// bareNameLocs returns the locations of the items that are one
// unqualified column name, looking through parentheses only.
func bareNameLocs(items []*ast.ByItem) []int {
	var locs []int
	for _, it := range items {
		e := it.Expr
		for {
			p, ok := e.(*ast.ParenthesesExpr)
			if !ok {
				break
			}
			e = p.Expr
		}
		c, ok := e.(*ast.ColumnNameExpr)
		if !ok || c.Name == nil || c.Name.Table.O != "" || c.Name.Schema.O != "" {
			continue
		}
		locs = append(locs, c.OriginTextPosition())
	}
	return locs
}

// HasDistinctOn: MySQL has no DISTINCT ON.
func (t *tree) HasDistinctOn() bool { return false }

func (t *tree) HasLockingClause() bool {
	sel := t.sel()
	return sel != nil && hasLock(sel)
}

// HasFetchWithTies: MySQL has no FETCH FIRST … WITH TIES.
func (t *tree) HasFetchWithTies() bool { return false }
