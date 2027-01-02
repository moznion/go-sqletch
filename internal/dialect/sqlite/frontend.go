package sqlite

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	rsql "github.com/rqlite/sql"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// Frontend is the rqlite/sql-backed grammar frontend for SQLite: a
// pure-Go parser with byte offsets on every node (including relation
// names, unlike the TiDB AST). RIGHT/FULL JOIN (3.39+) is refused as a
// parse diagnostic; the real-engine oracle backstops everything the
// grammar accepts.
type Frontend struct{}

var _ dialect.Frontend = Frontend{}

// maxSQLBytes is the length of the longest SQL that reaches rqlite/sql. It
// limits brackets but not chains (`a AND b AND …`, `FROM a, b, …`), and the
// walks over its tree recurse per link: 800,000 comma joins (1.6 MB)
// overflow the Go stack, which ends the process. A level of the tree needs
// at least one byte, so the length bounds the depth whatever the SQL says.
const maxSQLBytes = 500_000

func (Frontend) Parse(sqlText string) (dialect.Tree, error) {
	if len(sqlText) > maxSQLBytes {
		return nil, &dialect.ParseError{Msg: fmt.Sprintf(
			"the statement is longer than %d bytes: the code that reads a SQLite statement runs out of stack on very long ones", maxSQLBytes)}
	}
	// This facade does not model RIGHT/FULL JOIN: joinType would report
	// INNER and the analyzer would miss the null-extension of the left
	// side — narrowing a NOT NULL column that the engine can return NULL
	// for (silent for BLOB columns, where a NULL scans as nil with no
	// error; audit-18). Detect the construct lexically and reject it, per
	// this frontend's stated contract; the check does not depend on which
	// join operators the parser version knows. parsedRightFullJoin rejects
	// what the parser read as one and the lexer profile did not.
	if pos, ok := unsupportedRightFullJoin(sqlText); ok {
		return nil, rightFullJoinError(pos)
	}
	r2b := runeToByteTable(sqlText)
	// `$` / non-ASCII inside an unquoted identifier: the engine
	// takes them, rqlite may not (ident_rewrite.go). The rewrite keeps every
	// rune offset.
	parseText, words, err := rewriteIdents(sqlText)
	if err != nil {
		return nil, err
	}
	p := rsql.NewParser(strings.NewReader(parseText)) //nolint:forbidigo // behind maxSQLBytes
	stmts, err := p.ParseStatements()
	if err != nil {
		return nil, toParseError(err, r2b)
	}
	if err := restoreIdents(sqlText, stmts, r2b, words); err != nil {
		return nil, err
	}
	if off, ok := parsedRightFullJoin(sqlText, stmts); ok {
		return nil, rightFullJoinError(runeToByte(r2b, off))
	}
	return &tree{stmts: stmts, r2b: r2b}, nil
}

func rightFullJoinError(pos int) error {
	return &dialect.ParseError{Pos: pos, Msg: "RIGHT/FULL JOIN is not supported by the SQLite frontend; rewrite it as a LEFT JOIN"}
}

// parsedRightFullJoin returns the rune offset of a RIGHT or FULL join operator
// in the parsed statements. The parser takes more characters for space between
// tokens than the lexer profile does (a form feed, as the engine does).
func parsedRightFullJoin(sqlText string, stmts []rsql.Statement) (off int, found bool) {
	if up := dialect.ASCIIUpper(sqlText); !strings.Contains(up, "RIGHT") && !strings.Contains(up, "FULL") {
		return 0, false
	}
	walkPointers(stmts, func(v any) bool {
		// A clause holds its operator as a pointer.
		if op, ok := v.(*rsql.JoinOperator); ok && !found {
			switch {
			case op.Right.IsValid():
				off, found = op.Right.Offset, true
			case op.Full.IsValid():
				off, found = op.Full.Offset, true
			}
		}
		return !found
	})
	return off, found
}

// unsupportedRightFullJoin reports the byte offset of a `RIGHT`/`FULL`
// [`OUTER`] `JOIN` keyword sequence, which the facade does not model, so
// the query must be rejected rather than silently mis-analyzed. A `RIGHT`
// or `FULL` identifier introduced by `AS` is a deliberate table alias
// (`t AS right JOIN u`), which both rqlite and the engine run as an INNER
// join, so it is NOT flagged.
func unsupportedRightFullJoin(sqlText string) (int, bool) {
	prof := Profile{}
	src := []byte(sqlText)
	type tk struct {
		up   string
		off  int
		isAS bool
	}
	var toks []tk
	pos := 0
	for {
		t, err := prof.NextToken(src, pos)
		if err != nil {
			return 0, false // a lex error is surfaced by the real parse
		}
		if t.Kind == dialect.KindEOF {
			break
		}
		pos = t.End
		switch t.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			continue
		}
		up := ""
		if t.Kind == dialect.KindIdent {
			up = dialect.ASCIIUpper(t.Text)
		}
		toks = append(toks, tk{up: up, off: t.Start, isAS: up == "AS"})
	}
	for i, t := range toks {
		if t.up != "RIGHT" && t.up != "FULL" {
			continue
		}
		if i > 0 && toks[i-1].isAS {
			continue // an explicit alias, not a join keyword
		}
		j := i + 1
		if j < len(toks) && toks[j].up == "OUTER" {
			j++
		}
		if j < len(toks) && toks[j].up == "JOIN" {
			return t.off, true
		}
	}
	return 0, false
}

// runeToByteTable maps a rune index to its byte offset in s. rqlite/sql
// reports positions as rune counts (its scanner advances the offset once
// per ReadRune), but the dialect contract — dialect.RelRef.Loc and the
// other Loc fields are documented byte offsets — and every downstream
// fragment-range check (nullability skeleton/guard tests, R1/R3 spans,
// the policy weaver) work in bytes against ast.FragRange. Without this
// translation, a relation or conjunct that follows a multibyte rune is
// reported left of its true byte position, so a guarded predicate can
// read as skeleton text and silently narrow a nullable column. The
// table has one entry per rune plus a trailing len(s), so a
// one-past-the-end position maps to EOF.
func runeToByteTable(s string) []int {
	tbl := make([]int, 0, len(s)+1)
	for i := range s { // range over a string yields each rune's start byte
		tbl = append(tbl, i)
	}
	return append(tbl, len(s))
}

// runeToByte translates a single rqlite rune offset into a byte offset.
// The -1 "no position" sentinel passes through unchanged; out-of-range
// indices clamp to EOF (and a nil table degrades to identity so a
// directly-constructed tree cannot panic).
func runeToByte(r2b []int, off int) int {
	if off < 0 || len(r2b) == 0 {
		return off
	}
	if off >= len(r2b) {
		return r2b[len(r2b)-1]
	}
	return r2b[off]
}

func (t *tree) b(off int) int { return runeToByte(t.r2b, off) }

func toParseError(err error, r2b []int) error {
	if pe, ok := errors.AsType[*rsql.Error](err); ok {
		return &dialect.ParseError{Pos: runeToByte(r2b, pe.Pos.Offset), Msg: pe.Msg}
	}
	return &dialect.ParseError{Pos: 0, Msg: err.Error()}
}

// ---- Probes ----------------------------------------------------------------

func (f Frontend) probeSelect(sqlText string) (*rsql.SelectStatement, error) {
	t, err := f.Parse(sqlText)
	if err != nil {
		return nil, err
	}
	tr := t.(*tree)
	if len(tr.stmts) != 1 {
		return nil, &dialect.ParseError{Pos: 0, Msg: "fragment splits the probe statement"}
	}
	sel, ok := tr.stmts[0].(*rsql.SelectStatement)
	if !ok {
		return nil, &dialect.ParseError{Pos: 0, Msg: "fragment changes the probe statement kind"}
	}
	return sel, nil
}

// ProbeExpr checks that expr forms exactly one boolean-position
// expression. Parenthesis balance is the rules' (lexer-level) concern.
func (f Frontend) ProbeExpr(expr string) error {
	sel, err := f.probeSelect("SELECT 1 WHERE (" + expr + "\n)")
	if err != nil {
		return err
	}
	if sel.WhereExpr == nil || sel.Source != nil || len(sel.GroupByExprs) != 0 ||
		sel.HavingExpr != nil || len(sel.OrderingTerms) != 0 || sel.LimitExpr != nil ||
		sel.Compound != nil {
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
	if sel.Source == nil || sel.WhereExpr != nil || len(sel.GroupByExprs) != 0 ||
		sel.HavingExpr != nil || len(sel.OrderingTerms) != 0 || sel.LimitExpr != nil ||
		sel.Compound != nil {
		return bad
	}
	var rels []dialect.RelRef
	collectSource(sel.Source, dialect.JoinBase, false, &rels)
	if len(rels) != 2 {
		return bad
	}
	if !dialect.IsJoinProbeBase(rels[0]) {
		return &dialect.ParseError{Pos: 0, Msg: dialect.JoinProbeBaseChanged}
	}
	if rels[1].Join == dialect.JoinBase {
		return &dialect.ParseError{Pos: 0, Msg: "fragment does not join onto the preceding FROM entry"}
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
	if len(sel.OrderingTerms) == 0 ||
		sel.WhereExpr != nil || sel.Source != nil || len(sel.GroupByExprs) != 0 ||
		sel.HavingExpr != nil || sel.LimitExpr != nil || sel.Distinct.IsValid() {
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
	if len(sel.OrderingTerms) != 1 ||
		sel.WhereExpr != nil || sel.Source != nil || len(sel.GroupByExprs) != 0 ||
		sel.LimitExpr != nil {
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
	if len(sel.GroupByExprs) == 0 ||
		sel.WhereExpr != nil || sel.Source != nil || sel.HavingExpr != nil ||
		len(sel.OrderingTerms) != 0 || sel.LimitExpr != nil || sel.Distinct.IsValid() ||
		sel.Compound != nil {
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
	up, ok := tr.stmts[0].(*rsql.UpdateStatement)
	if !ok || len(up.Assignments) != 1 || up.WhereExpr != nil || up.ReturningClause != nil {
		return bad
	}
	return nil
}

// ProbeInsertValue checks that expr is exactly one VALUES row item.
// (SQLite has no per-item DEFAULT keyword; it fails to parse, which is
// the correct dialect answer.)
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
	ins, ok := tr.stmts[0].(*rsql.InsertStatement)
	if !ok || ins.Select != nil || len(ins.ValueLists) != 1 || len(ins.ValueLists[0].Exprs) != 1 {
		return bad
	}
	return nil
}

// ---- Tree facade -----------------------------------------------------------

type tree struct {
	stmts []rsql.Statement
	// r2b maps a rune index (as rqlite reports positions) to a byte
	// offset in the parsed SQL. Sub-facades share the parent's table
	// because rqlite offsets stay absolute into the original SQL.
	r2b []int
}

func (t *tree) StmtCount() int { return len(t.stmts) }

func (t *tree) first() rsql.Statement {
	if len(t.stmts) == 0 {
		return nil
	}
	return t.stmts[0]
}

func (t *tree) Kind() dialect.StmtKind {
	switch t.first().(type) {
	case *rsql.SelectStatement:
		return dialect.StmtSelect
	case *rsql.UpdateStatement:
		return dialect.StmtUpdate
	case *rsql.InsertStatement:
		return dialect.StmtInsert
	case *rsql.DeleteStatement:
		return dialect.StmtDelete
	default:
		return dialect.StmtOther
	}
}

// NestedDML reports nothing: SQLite admits only SELECT bodies in a WITH
// clause (the parser's CTE node holds a select, never DML), so no
// data-modifying statement can nest inside another.
func (t *tree) NestedDML() []dialect.NestedDML { return nil }

func (t *tree) HasConflictUpdate() bool {
	switch s := t.first().(type) {
	case *rsql.InsertStatement:
		// The REPLACE conflict-resolution algorithm (INSERT OR REPLACE,
		// REPLACE INTO) DELETES every existing row that collides on a
		// UNIQUE/PRIMARY KEY constraint before inserting — a
		// cross-tenant key collision removes the other tenant's row
		// (F17). It applies to every constraint an ON CONFLICT clause
		// does not name, so it is row-modifying whatever that clause
		// says.
		if s.InsertOrReplace.IsValid() || s.Replace.IsValid() {
			return true
		}
		// ON CONFLICT … DO UPDATE modifies rows on a conflict; DO NOTHING
		// (DoUpdate position invalid) does not.
		// An INSERT may carry several clauses; any one can modify.
		for _, u := range s.UpsertClauses {
			if u != nil && u.DoUpdate.IsValid() {
				return true
			}
		}
		return false
	case *rsql.UpdateStatement:
		// UPDATE OR REPLACE deletes any OTHER row the updated values
		// collide with — a row the statement's (woven) WHERE never
		// selected. OR IGNORE/ABORT/FAIL/ROLLBACK touch no other row.
		return s.UpdateOrReplace.IsValid()
	}
	return false
}

// HasConflictDelete implements dialect.ConflictDeleter: the REPLACE
// algorithm resolves a UNIQUE/PRIMARY KEY collision by DELETING the
// existing row, so a policy covering `delete` governs it as well
// (design 14 §5, F17). ON CONFLICT … DO UPDATE rewrites but never
// deletes.
func (t *tree) HasConflictDelete() bool {
	switch s := t.first().(type) {
	case *rsql.InsertStatement:
		return s.InsertOrReplace.IsValid() || s.Replace.IsValid()
	case *rsql.UpdateStatement:
		return s.UpdateOrReplace.IsValid()
	}
	return false
}

// ValueTargets reports design 20's direct value positions: VALUES items
// paired with an explicit column list, and single-column UPDATE SET
// items. The upsert arm and RETURNING are never walked; a parenthesized
// column-list assignment (`SET (a) = (?)`) is a row-value form and is
// skipped.
func (t *tree) ValueTargets() []dialect.ValueTarget {
	var out []dialect.ValueTarget
	switch s := t.first().(type) {
	case *rsql.InsertStatement:
		if s.Select != nil || s.DefaultValues.IsValid() || len(s.Columns) == 0 {
			return nil
		}
		for _, row := range s.ValueLists {
			if row == nil || len(row.Exprs) != len(s.Columns) {
				continue
			}
			for i, e := range row.Exprs {
				if off, ok := bindOffset(e); ok {
					out = append(out, dialect.ValueTarget{Column: s.Columns[i].Name, Loc: t.b(off)})
				}
			}
		}
	case *rsql.UpdateStatement:
		for _, a := range s.Assignments {
			if a == nil || a.Lparen.IsValid() || len(a.Columns) != 1 {
				continue
			}
			if off, ok := bindOffset(a.Expr); ok {
				out = append(out, dialect.ValueTarget{Column: a.Columns[0].Name, Loc: t.b(off)})
			}
		}
	}
	return out
}

// bindOffset returns the rune offset of the bind parameter that e is,
// looking through parentheses and CAST only: a cast of NULL is NULL, so
// the wrapper does not change what a NULL bind writes.
func bindOffset(e rsql.Expr) (int, bool) {
	for {
		switch v := e.(type) {
		case *rsql.BindExpr:
			return v.NamePos.Offset, true
		case *rsql.ParenExpr:
			e = v.X
		case *rsql.CastExpr:
			e = v.X
		default:
			return 0, false
		}
	}
}

func (t *tree) sel() *rsql.SelectStatement {
	s, _ := t.first().(*rsql.SelectStatement)
	return s
}

func (t *tree) Relations() []dialect.RelRef {
	var out []dialect.RelRef
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		if s.Source != nil {
			collectSource(s.Source, dialect.JoinBase, false, &out)
		}
	case *rsql.UpdateStatement:
		if s.Table != nil {
			out = append(out, relFromQTN(s.Table, dialect.JoinBase, false))
			out[0].DMLTarget = true
		}
		// UPDATE … FROM src (SQLite 3.33+): the FROM sources are
		// ordinary FROM relations the scoping/weaving logic must see,
		// exactly like a SELECT's FROM.
		if s.Source != nil {
			collectSource(s.Source, dialect.JoinBase, false, &out)
		}
	case *rsql.DeleteStatement:
		if s.Table != nil {
			out = append(out, relFromQTN(s.Table, dialect.JoinBase, false))
			out[0].DMLTarget = true
		}
	case *rsql.InsertStatement:
		if s.Table != nil {
			out = append(out, dialect.RelRef{
				Table: s.Table.Name, Schema: insertSchema(s), Loc: s.Table.NamePos.Offset, Join: dialect.JoinBase,
			})
		}
	}
	for i := range out {
		out[i].Loc = t.b(out[i].Loc)
	}
	return out
}

func relFromQTN(q *rsql.QualifiedTableName, join dialect.JoinType, nullable bool) dialect.RelRef {
	alias := ""
	if q.Alias != nil {
		alias = q.Alias.Name
	}
	schema := ""
	if q.Schema != nil {
		schema = q.Schema.Name
	}
	return dialect.RelRef{
		Alias: alias, Table: q.Name.Name, Schema: schema, Loc: q.Name.NamePos.Offset,
		Join: join, NullableSide: nullable,
	}
}

func joinType(op *rsql.JoinOperator) dialect.JoinType {
	switch {
	case op == nil:
		return dialect.JoinOther
	case op.Left.IsValid():
		return dialect.JoinLeft
	case op.Cross.IsValid(), op.Comma.IsValid():
		return dialect.JoinCross
	default:
		// Plain JOIN / INNER JOIN / NATURAL JOIN.
		return dialect.JoinInner
	}
}

// collectSource flattens the FROM tree. nullable tracks null-extended
// outer-join sides (the right of LEFT; Parse refuses RIGHT/FULL JOIN).
func collectSource(src rsql.Source, join dialect.JoinType, nullable bool, out *[]dialect.RelRef) {
	switch v := src.(type) {
	case *rsql.JoinClause:
		jt := joinType(v.Operator)
		rightNullable := nullable || jt == dialect.JoinLeft
		collectSource(v.X, join, nullable, out)
		collectSource(v.Y, jt, rightNullable, out)
	case *rsql.QualifiedTableName:
		*out = append(*out, relFromQTN(v, join, nullable))
	case *rsql.ParenSource:
		if sub, ok := v.X.(*rsql.SelectStatement); ok {
			_ = sub // derived table: opaque, like the other dialects
			alias := ""
			if v.Alias != nil {
				alias = v.Alias.Name
			}
			*out = append(*out, dialect.RelRef{Alias: alias, Loc: -1, Join: join, NullableSide: nullable})
			return
		}
		first := len(*out)
		collectSource(v.X, join, nullable, out) // parenthesized join
		if v.Alias != nil {
			rels := (*out)[first:]
			for i := range rels {
				rels[i].JoinAliased = true
				rels[i].JoinAlias = v.Alias.Name
			}
			if isTable(v.X) {
				// Of several aliases the outermost counts: it can give the
				// name back that an inner one hid.
				rels[0].JoinAliasHidden = dialect.ASCIILower(cmp.Or(rels[0].Alias, rels[0].Table)) != dialect.ASCIILower(v.Alias.Name)
			}
		}
	case *rsql.QualifiedTableFunctionName:
		// A table-valued function (FROM json_each(…)) is an opaque
		// source, like a derived table: it is COUNTED so the weaver does
		// not undercount, but its own name is never a base table. A
		// designated table hiding inside a TVF argument surfaces through
		// DeepTables (which descends into the arguments) but not here, so
		// the weaver's Relations/DeepTables comparison flags it as hidden
		// and refuses it (SQLETCH125) rather than silently skipping it.
		alias := ""
		if v.Alias != nil {
			alias = v.Alias.Name
		}
		*out = append(*out, dialect.RelRef{Alias: alias, Loc: -1, Join: join, NullableSide: nullable})
	case *rsql.SelectStatement:
		*out = append(*out, dialect.RelRef{Loc: -1, Join: join, NullableSide: nullable})
	}
}

// isTable reports whether src is one table, in any number of parentheses.
// SQLite then gives the table the alias of the parentheses in place of its
// own name. Around a join the members' names stay visible beside the alias.
func isTable(src rsql.Source) bool {
	for {
		p, ok := src.(*rsql.ParenSource)
		if !ok {
			break
		}
		src = p.X
	}
	_, ok := src.(*rsql.QualifiedTableName)
	return ok
}

// subTree wraps a subquery (a derived-table body or a CTE body) in
// its own facade for recursive analysis. rqlite offsets stay absolute
// into the original sql, so the sub-facade shares the parent's
// rune→byte table and fragment-range checks keep working.
func subTree(sel *rsql.SelectStatement, r2b []int) *tree {
	return &tree{stmts: []rsql.Statement{sel}, r2b: r2b}
}

// HasSetOperation reports a compound select (UNION/INTERSECT/EXCEPT).
func (t *tree) HasSetOperation() bool {
	s := t.sel()
	return s != nil && s.Compound != nil
}

// SetOpBranches splits a compound SELECT into its cores in document
// order. rqlite chains compounds through SelectStatement.Compound and
// parses the compound's own WITH, ORDER BY, and LIMIT/OFFSET onto the
// FIRST core, so each branch facade is a shallow copy of its core with
// those set-level clauses and the chain link stripped — a subquery in
// them stays visible only through the statement's DeepTables. SQLite
// has no parenthesized compound operands, so the chain is flat.
// NestedCores is nil: nested-core weaving (design 14 §14) is enabled on
// PostgreSQL only, so a designated read in a CTE body or FROM subquery
// stays a hidden read the weaver refuses.
func (t *tree) NestedCores() []dialect.Tree { return nil }

func (t *tree) SetOpBranches() []dialect.Tree {
	s := t.sel()
	if s == nil || s.Compound == nil {
		return nil
	}
	var out []dialect.Tree
	for c := s; c != nil; c = c.Compound {
		core := *c
		core.WithClause = nil
		core.Compound = nil
		core.OrderingTerms = nil
		core.LimitExpr = nil
		core.OffsetExpr = nil
		out = append(out, subTree(&core, t.r2b))
	}
	return out
}

// HasUnresolvableProvenance: SQLite's column-origin attribution
// carries no database qualifier, so any schema-qualified reference
// anywhere in the statement (attached databases) can cross-resolve to
// a same-named main-database table.
func (t *tree) HasUnresolvableProvenance() bool {
	for _, tr := range t.DeepTables() {
		if tr.Schema != "" {
			return true
		}
	}
	return false
}

// DerivedRels collects FROM-reachable derived tables with
// sub-facades, tracking null-extension exactly like collectSource.
func (t *tree) DerivedRels() []dialect.SubRel {
	var out []dialect.SubRel
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		if s.Source != nil {
			collectDerivedSource(s.Source, false, t.r2b, &out)
		}
	case *rsql.UpdateStatement:
		// UPDATE … FROM sources can be derived tables too; expose them
		// so nullability recursion matches the SELECT path.
		if s.Source != nil {
			collectDerivedSource(s.Source, false, t.r2b, &out)
		}
	}
	return out
}

func (t *tree) MergedColumns() (using []string, natural bool) {
	return dialect.MergedNames(t.MergingJoins())
}

func (t *tree) MergingJoins() []dialect.MergingJoin {
	var out []dialect.MergingJoin
	// walk returns how many relations src has; the first one's index is from.
	var walk func(src rsql.Source, from int) int
	walk = func(src rsql.Source, from int) int {
		switch v := src.(type) {
		case *rsql.JoinClause:
			mj := dialect.MergingJoin{Natural: v.Operator != nil && v.Operator.Natural.IsValid()}
			if u, ok := v.Constraint.(*rsql.UsingConstraint); ok {
				for _, c := range u.Columns {
					mj.Using = append(mj.Using, c.Name)
				}
			}
			at, merges := len(out), mj.Natural || len(mj.Using) > 0
			if merges {
				out = append(out, mj)
			}
			left := walk(v.X, from)
			right := walk(v.Y, from+left)
			if merges {
				out[at].Left = dialect.RelRange{From: from, To: from + left}
				out[at].Right = dialect.RelRange{From: from + left, To: from + left + right}
			}
			return left + right
		case *rsql.ParenSource:
			if _, subquery := v.X.(*rsql.SelectStatement); !subquery {
				return walk(v.X, from) // a parenthesized join
			}
		}
		var rels []dialect.RelRef
		collectSource(src, dialect.JoinBase, false, &rels)
		return len(rels)
	}
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		walk(s.Source, 0)
	case *rsql.UpdateStatement:
		walk(s.Source, 1) // behind the written table
	}
	return out
}

func (t *tree) UnsettledQualifiers() []string {
	var out []string
	var walk func(rsql.Source)
	walk = func(src rsql.Source) {
		switch v := src.(type) {
		case *rsql.JoinClause:
			walk(v.X)
			walk(v.Y)
		case *rsql.QualifiedTableFunctionName:
			if v.Alias == nil {
				out = append(out, v.Name.Name)
			}
		case *rsql.ParenSource:
			if _, subquery := v.X.(*rsql.SelectStatement); subquery {
				return
			}
			if v.Alias != nil {
				out = append(out, v.Alias.Name)
				var rels []dialect.RelRef
				collectSource(v.X, dialect.JoinBase, false, &rels)
				for _, r := range rels {
					out = append(out, cmp.Or(r.Alias, r.Table))
				}
			}
			walk(v.X)
		}
	}
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		walk(s.Source)
	case *rsql.UpdateStatement:
		walk(s.Source)
	}
	return out
}

func collectDerivedSource(src rsql.Source, nullable bool, r2b []int, out *[]dialect.SubRel) {
	switch v := src.(type) {
	case *rsql.JoinClause:
		jt := joinType(v.Operator)
		rightNullable := nullable || jt == dialect.JoinLeft
		collectDerivedSource(v.X, nullable, r2b, out)
		collectDerivedSource(v.Y, rightNullable, r2b, out)
	case *rsql.ParenSource:
		if sub, ok := v.X.(*rsql.SelectStatement); ok {
			alias := ""
			if v.Alias != nil {
				alias = v.Alias.Name
			}
			*out = append(*out, dialect.SubRel{
				Alias: alias, NullableSide: nullable, Tree: subTree(sub, r2b),
			})
			return
		}
		collectDerivedSource(v.X, nullable, r2b, out)
	case *rsql.SelectStatement:
		*out = append(*out, dialect.SubRel{NullableSide: nullable, Tree: subTree(v, r2b)})
	}
}

// withClause returns the statement's top-level WITH clause. All four
// statement kinds carry one (rqlite's UpdateStatement/DeleteStatement/
// InsertStatement each have a WithClause, like SelectStatement), so a
// CTE on a DML statement is visible here rather than being silently
// dropped — the policy weaver compares CTEs()/DeepTables() against
// Relations() and must see every position a designated table can hide
// in (doc 14 §D6).
func (t *tree) withClause() *rsql.WithClause {
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		return s.WithClause
	case *rsql.UpdateStatement:
		return s.WithClause
	case *rsql.DeleteStatement:
		return s.WithClause
	case *rsql.InsertStatement:
		return s.WithClause
	}
	return nil
}

// CTEs returns the statement's WITH-list definitions. SQLite CTE
// bodies are always selects, so Tree is always non-nil.
func (t *tree) CTEs() []dialect.CTEDef {
	wc := t.withClause()
	if wc == nil {
		return nil
	}
	recursive := wc.Recursive.IsValid()
	var out []dialect.CTEDef
	for _, c := range wc.CTEs {
		def := dialect.CTEDef{Recursive: recursive}
		if c.TableName != nil {
			def.Name = c.TableName.Name
		}
		for _, col := range c.Columns {
			def.Columns = append(def.Columns, col.Name)
		}
		if c.Select != nil {
			def.Tree = subTree(c.Select, t.r2b)
		}
		out = append(out, def)
	}
	return out
}

// HasGroupingSets is always false: SQLite has no ROLLUP / CUBE /
// GROUPING SETS.
func (t *tree) HasGroupingSets() bool { return false }

// ---- deep table refs -------------------------------------------------------

// tableWalker hand-walks the same positions refWalker does, collecting
// every base-table name — subqueries and CTE bodies included, and
// CTE-name references with them (conservative, design 14 §11.1).
//
// ctes holds the folded names of the WITH entries in scope, from which it
// sets TableRef.Local. SQLite shows every entry of a WITH clause to the
// whole statement and to every other entry, with or without RECURSIVE.
// The target of an INSERT, UPDATE or DELETE never is one.
type tableWalker struct {
	out  []dialect.TableRef
	ctes []string
}

// read records a relation that the statement reads.
func (w *tableWalker) read(schema, name string, loc int) {
	w.out = append(w.out, dialect.TableRef{
		Name: name, Schema: schema, Loc: loc,
		Local: schema == "" && slices.Contains(w.ctes, dialect.ASCIILower(name)),
	})
}

func (t *tree) DeepTables() []dialect.TableRef {
	w := &tableWalker{}
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		w.walkSelect(s)
	case *rsql.UpdateStatement:
		w.walkWith(s.WithClause)
		if s.Table != nil {
			w.out = append(w.out, dialect.TableRef{Name: s.Table.Name.Name, Schema: qtnSchema(s.Table), Loc: s.Table.Name.NamePos.Offset})
		}
		w.walkSource(s.Source) // UPDATE … FROM sources
		for _, a := range s.Assignments {
			w.walkExpr(a.Expr)
		}
		w.walkExpr(s.WhereExpr)
		w.walkReturning(s.ReturningClause)
	case *rsql.DeleteStatement:
		w.walkWith(s.WithClause)
		if s.Table != nil {
			w.out = append(w.out, dialect.TableRef{Name: s.Table.Name.Name, Schema: qtnSchema(s.Table), Loc: s.Table.Name.NamePos.Offset})
		}
		w.walkExpr(s.WhereExpr)
		w.walkReturning(s.ReturningClause)
	case *rsql.InsertStatement:
		w.walkWith(s.WithClause)
		if s.Table != nil {
			w.out = append(w.out, dialect.TableRef{Name: s.Table.Name, Schema: insertSchema(s), Loc: s.Table.NamePos.Offset})
		}
		for _, vl := range s.ValueLists {
			for _, e := range vl.Exprs {
				w.walkExpr(e)
			}
		}
		w.walkSelect(s.Select)
		for _, u := range s.UpsertClauses {
			w.walkUpsert(u)
		}
		w.walkReturning(s.ReturningClause)
	}
	for i := range w.out {
		w.out[i].Loc = t.b(w.out[i].Loc)
	}
	return w.out
}

func (w *tableWalker) walkReturning(rc *rsql.ReturningClause) {
	if rc == nil {
		return
	}
	for _, c := range rc.Columns {
		if c != nil {
			w.walkExpr(c.Expr)
		}
	}
}

// walkUpsert descends the expression-bearing positions of an
// INSERT ... ON CONFLICT clause: the DO UPDATE SET assignment values,
// the DO UPDATE ... WHERE, and the ON CONFLICT (...) WHERE. A designated
// table reached only through a subquery/IN operand in any of them would
// otherwise be invisible to DeepTables and read unscoped (audit-14).
func (w *tableWalker) walkUpsert(u *rsql.UpsertClause) {
	if u == nil {
		return
	}
	w.walkExpr(u.WhereExpr)
	for _, a := range u.Assignments {
		if a != nil {
			w.walkExpr(a.Expr)
		}
	}
	w.walkExpr(u.UpdateWhereExpr)
}

// walkWith walks every CTE body of a WITH clause (on any statement
// kind). CTE names shadowing a designated table are surfaced by the
// body's own table refs; the weaver treats such names conservatively.
// The names stay in scope until the caller ends the statement.
func (w *tableWalker) walkWith(wc *rsql.WithClause) {
	if wc == nil {
		return
	}
	for _, cte := range wc.CTEs {
		if cte.TableName != nil {
			w.ctes = append(w.ctes, dialect.ASCIILower(cte.TableName.Name))
		}
	}
	for _, cte := range wc.CTEs {
		w.walkSelect(cte.Select)
	}
}

func (w *tableWalker) walkSelect(s *rsql.SelectStatement) {
	if s == nil {
		return
	}
	defer func(n int) { w.ctes = w.ctes[:n] }(len(w.ctes))
	w.walkWith(s.WithClause)
	// A SELECT in VALUES form (standalone, a derived-table body, a CTE
	// body, or a compound branch) carries its rows in ValueLists, which
	// can hold subqueries reading a designated table (audit-14).
	for _, vl := range s.ValueLists {
		for _, e := range vl.Exprs {
			w.walkExpr(e)
		}
	}
	for _, rc := range s.Columns {
		if rc != nil {
			w.walkExpr(rc.Expr)
		}
	}
	w.walkSource(s.Source)
	w.walkExpr(s.WhereExpr)
	for _, e := range s.GroupByExprs {
		w.walkExpr(e)
	}
	w.walkExpr(s.HavingExpr)
	for _, ot := range s.OrderingTerms {
		w.walkExpr(ot.X)
	}
	w.walkExpr(s.LimitExpr)
	w.walkExpr(s.OffsetExpr)
	for _, win := range s.Windows {
		if win != nil {
			w.walkWindowDef(win.Definition)
		}
	}
	if s.Compound != nil {
		w.walkSelect(s.Compound)
	}
}

// walkWindowDef descends the subquery-bearing expressions of a window
// definition (an inline OVER(...) or a named WINDOW). Only Partitions,
// OrderingTerms, and the frame bounds can hold expressions; the Base
// window name is a reference to another WINDOW definition, which is
// itself walked via SelectStatement.Windows.
func (w *tableWalker) walkWindowDef(d *rsql.WindowDefinition) {
	if d == nil {
		return
	}
	for _, p := range d.Partitions {
		w.walkExpr(p)
	}
	for _, ot := range d.OrderingTerms {
		if ot != nil {
			w.walkExpr(ot.X)
		}
	}
	if d.Frame != nil {
		w.walkExpr(d.Frame.X)
		w.walkExpr(d.Frame.Y)
	}
}

func (w *tableWalker) walkSource(src rsql.Source) {
	switch v := src.(type) {
	case nil:
	case *rsql.JoinClause:
		w.walkSource(v.X)
		w.walkSource(v.Y)
		if on, ok := v.Constraint.(*rsql.OnConstraint); ok {
			w.walkExpr(on.X)
		}
	case *rsql.QualifiedTableName:
		w.read(qtnSchema(v), v.Name.Name, v.Name.NamePos.Offset)
	case *rsql.ParenSource:
		if sub, ok := v.X.(*rsql.SelectStatement); ok {
			w.walkSelect(sub)
			return
		}
		w.walkSource(v.X)
	case *rsql.QualifiedTableFunctionName:
		// The name can be a virtual table's: `FROM docs('x')` reads docs
		// as `FROM docs WHERE docs MATCH 'x'` does. The arguments can hold
		// a subquery that reads a table. Both are in DeepTables and not in
		// Relations, so a designated one is a hidden occurrence the weaver
		// refuses (SQLETCH125).
		w.addCall(v.Schema, v.Name, true)
		for _, a := range v.Args {
			w.walkExpr(a)
		}
	case *rsql.SelectStatement:
		w.walkSelect(v)
	}
}

func (w *tableWalker) walkExpr(e rsql.Expr) {
	switch v := e.(type) {
	case nil:
	case *rsql.BinaryExpr:
		w.walkExpr(v.X)
		// `expr IN table-name` reads a base table: rqlite shapes the RHS
		// of IN/NOT IN as a bare *Ident (`x IN t`) or a *QualifiedRef
		// (`x IN schema.t`, Table=schema/Column=table). Those forms are
		// table READS the policy weaver must see; without this, a
		// designated table appearing ONLY as an IN operand is missing
		// from DeepTables and silently reads unscoped (finding H5). The
		// spelling with parentheses, `x IN t()` and `x IN t(args)`, is a
		// read too. The `IN (subquery)` / `IN (expr-list)` forms are NOT
		// new base-table refs and fall through to the ordinary walk.
		if v.Op == rsql.IN || v.Op == rsql.NOTIN {
			w.walkInRHS(v.Y)
		} else {
			w.walkExpr(v.Y)
		}
		w.walkExpr(v.EscapeExpr) // LIKE … ESCAPE (SELECT …)
	case *rsql.UnaryExpr:
		w.walkExpr(v.X)
	case *rsql.ParenExpr:
		w.walkExpr(v.X)
	case *rsql.ExprList:
		for _, x := range v.Exprs {
			w.walkExpr(x)
		}
	case *rsql.Call:
		for _, a := range v.Args {
			w.walkExpr(a)
		}
		if v.Filter != nil {
			w.walkExpr(v.Filter.X)
		}
		// A window function's OVER(...) can carry subqueries in its
		// PARTITION BY / ORDER BY / frame-bound expressions; without
		// descending them a designated table reached only there is
		// invisible to DeepTables and reads unscoped (audit-13, the H5
		// blind spot relocated to the window clause).
		if v.Over != nil {
			w.walkWindowDef(v.Over.Definition)
		}
	case *rsql.CaseExpr:
		w.walkExpr(v.Operand)
		for _, b := range v.Blocks {
			w.walkExpr(b.Condition)
			w.walkExpr(b.Body)
		}
		w.walkExpr(v.ElseExpr)
	case *rsql.CastExpr:
		w.walkExpr(v.X)
	case *rsql.CollateExpr:
		w.walkExpr(v.X)
	case *rsql.Null:
		w.walkExpr(v.X)
	case *rsql.Range:
		w.walkExpr(v.X)
		w.walkExpr(v.Y)
	case *rsql.Exists:
		w.walkSelect(v.Select)
	case rsql.SelectExpr:
		w.walkSelect(v.SelectStatement)
	}
	// Idents, BindExpr, literals, Raise: no table references.
}

// addCall records a name written with parentheses where a relation
// stands; call is dialect.TableRef.Call.
func (w *tableWalker) addCall(schema, name *rsql.Ident, call bool) {
	if name == nil {
		return
	}
	qualifier := ""
	if schema != nil {
		qualifier = schema.Name
	}
	w.read(qualifier, name.Name, name.NamePos.Offset)
	w.out[len(w.out)-1].Call = call
}

// walkInRHS records the base table an `expr IN table-name` operand reads.
// rqlite's parseInExpr shapes the RHS of IN/NOT IN as: a bare *Ident
// (`x IN t`), a *QualifiedRef with Table=schema and Column=table
// (`x IN schema.t`), an *ExprList (`x IN (…)` — list OR subquery), or a
// *Call (`x IN f(args)`). A *Call names a table too: SQLite ignores empty
// parentheses and reads `x IN t()` as `x IN t`, for tables, views and CTEs
// alike, and with arguments f is a table-valued function or a virtual
// table, whose rows are then read. The other forms are walked as ordinary
// expressions (the subquery's own FROM tables and a call's arguments
// still surface through walkExpr).
func (w *tableWalker) walkInRHS(y rsql.Expr) {
	switch r := y.(type) {
	case *rsql.Ident:
		w.read("", r.Name, r.NamePos.Offset)
	case *rsql.QualifiedRef:
		// schema.table: Table holds the schema, Column the table name.
		if !r.Star.IsValid() && r.Table != nil && r.Column != nil {
			w.read(r.Table.Name, r.Column.Name, r.Column.NamePos.Offset)
			return
		}
		w.walkExpr(y)
	case *rsql.Call:
		w.addCall(r.Schema, r.Name, len(r.Args) > 0)
		w.walkExpr(y)
	default:
		w.walkExpr(y)
	}
}

// ---- column refs -----------------------------------------------------------

// refWalker hand-walks expression positions only, so identifiers in
// name positions (table names, aliases, function names) never
// masquerade as column references.
type refWalker struct {
	out []dialect.ColRef
	// ctes are the names of the WITH bodies met, folded.
	ctes map[string]bool
	// detached is ColRef.Detached of the part being walked.
	detached bool
	// outputs are the output aliases that it can read, and onOutputs those
	// of an ON of the select being walked.
	outputs, onOutputs readable
	// onNullTest, when set, gets the location of each column that is the
	// whole operand of a null test (ColumnFlow.NullTests).
	onNullTest func(loc int)
}

// readable holds ColRef.ScopeOutputs (sub) and ColRef.Outputs (own).
type readable struct{ sub, own []string }

func (t *tree) ColumnRefs() []dialect.ColRef {
	w := &refWalker{ctes: map[string]bool{}}
	w.walkStatement(t.first())
	for i := range w.out {
		w.out[i].Loc = t.b(w.out[i].Loc)
		// An unqualified name can be a CTE's, wherever its WITH stands.
		for k := range w.out[i].Scope {
			if it := &w.out[i].Scope[k]; it.Schema == "" && w.ctes[dialect.ASCIILower(it.Table)] {
				it.Table = ""
			}
		}
	}
	return w.out
}

func (w *refWalker) walkStatement(stmt rsql.Statement) {
	switch s := stmt.(type) {
	case *rsql.SelectStatement:
		w.walkSelect(s, false, nil)
	case *rsql.UpdateStatement:
		w.walkWith(s.WithClause, false, nil)
		w.walkSource(s.Source, false, nil, nil) // UPDATE … FROM: resolve its columns
		for _, a := range s.Assignments {
			w.walkExpr(a.Expr, false, nil)
		}
		w.walkExpr(s.WhereExpr, false, nil)
		if s.ReturningClause != nil {
			for _, rc := range s.ReturningClause.Columns {
				w.walkResultColumn(rc, false, nil)
			}
		}
	case *rsql.DeleteStatement:
		w.walkWith(s.WithClause, false, nil)
		w.walkExpr(s.WhereExpr, false, nil)
		if s.ReturningClause != nil {
			for _, rc := range s.ReturningClause.Columns {
				w.walkResultColumn(rc, false, nil)
			}
		}
	case *rsql.InsertStatement:
		w.walkWith(s.WithClause, false, nil)
		for _, vl := range s.ValueLists {
			for _, e := range vl.Exprs {
				w.walkExpr(e, false, nil)
			}
		}
		if s.Select != nil {
			w.walkSelect(s.Select, true, nil)
		}
		for _, u := range s.UpsertClauses {
			w.walkUpsert(u, false, nil)
		}
		if s.ReturningClause != nil {
			for _, rc := range s.ReturningClause.Columns {
				w.walkResultColumn(rc, false, nil)
			}
		}
	}
}

// The scope parameter threaded through the walk is the set of effective
// FROM names of the ENCLOSING subquery scopes (dialect.ColRef.ScopeAliases):
// a subquery select adds its own FROM names for its body but passes the
// unextended enclosing scope to non-lateral derived tables (they cannot
// see sibling FROM items) and to compound (set-operation) branches (each
// branch has its own FROM) — under-collecting rather than over-collecting.
// The top-level statement's own FROM is never added.

// walkWith walks every CTE body of a WITH clause; CTE bodies are their
// own scope, so refs inside them carry InSubquery. A CTE body does not
// see the defining select's FROM, so it is entered with the enclosing
// scope only.
func (w *refWalker) walkWith(wc *rsql.WithClause, inSub bool, enclosing []dialect.ScopeItem) {
	if wc == nil {
		return
	}
	for _, cte := range wc.CTEs {
		if cte.TableName != nil {
			w.ctes[dialect.ASCIILower(cte.TableName.Name)] = true
		}
		w.walkFromBody(cte.Select, inSub, enclosing)
	}
}

// walkFromBody walks a WITH body or a derived table of a statement or
// subquery (inSub). In the statement's own it sees none of its relations.
func (w *refWalker) walkFromBody(s *rsql.SelectStatement, inSub bool, enclosing []dialect.ScopeItem) {
	detached := w.detached
	w.detached = detached || !inSub
	w.walkSelect(s, true, enclosing)
	w.detached = detached
}

// walkSelect walks one select. enclosing is the scope from strictly
// outer subqueries; the select's own FROM names are added to the scope
// its own clauses see (its columns/WHERE/…) when it is a subquery.
func (w *refWalker) walkSelect(s *rsql.SelectStatement, inSub bool, enclosing []dialect.ScopeItem) {
	if s == nil {
		return
	}
	scope := enclosing
	if inSub {
		var own []dialect.ScopeItem
		sourceItems(s.Source, nil, nil, &own)
		scope = slices.Concat(enclosing, own)
	}
	w.walkWith(s.WithClause, inSub, enclosing)
	// VALUES-form rows (see tableWalker.walkSelect) can carry subqueries
	// whose column refs must be resolved.
	for _, vl := range s.ValueLists {
		for _, e := range vl.Exprs {
			w.walkExpr(e, inSub, scope)
		}
	}
	for _, rc := range s.Columns {
		w.walkResultColumn(rc, inSub, scope)
	}
	// An ON and the clauses behind the FROM clause can read an output alias.
	outputs, onOutputs := w.outputs, w.onOutputs
	var aliases []string
	for _, rc := range s.Columns {
		if rc.Alias != nil {
			aliases = append(aliases, rc.Alias.Name)
		}
	}
	w.onOutputs = outputs
	if inSub {
		w.onOutputs.sub = slices.Concat(outputs.sub, aliases)
	} else {
		w.onOutputs.own = aliases
	}
	own := w.onOutputs
	w.walkSource(s.Source, inSub, scope, enclosing)
	w.outputs = own
	w.walkExpr(s.WhereExpr, inSub, scope)
	for _, e := range s.GroupByExprs {
		w.walkExpr(e, inSub, scope)
	}
	w.walkExpr(s.HavingExpr, inSub, scope)
	sorted := scope
	if s.Compound != nil { // its output columns: an item that can have any name
		sorted = slices.Concat(scope, []dialect.ScopeItem{{}})
	}
	for _, ot := range s.OrderingTerms {
		w.walkExpr(ot.X, inSub, sorted)
	}
	w.walkExpr(s.LimitExpr, inSub, scope)
	w.walkExpr(s.OffsetExpr, inSub, scope)
	w.outputs = outputs // a named window reads no output alias of its select
	for _, win := range s.Windows {
		if win != nil {
			w.walkWindowDef(win.Definition, inSub, scope)
		}
	}
	w.outputs, w.onOutputs = outputs, onOutputs
	if s.Compound != nil {
		w.walkSelect(s.Compound, inSub, enclosing)
	}
}

// walkUpsert mirrors tableWalker.walkUpsert for column-ref collection:
// refs in the ON CONFLICT DO UPDATE SET values / WHERE clauses must be
// resolved (R3) like any other expression.
func (w *refWalker) walkUpsert(u *rsql.UpsertClause, inSub bool, scope []dialect.ScopeItem) {
	if u == nil {
		return
	}
	w.walkExpr(u.WhereExpr, inSub, scope)
	for _, a := range u.Assignments {
		if a != nil {
			w.walkExpr(a.Expr, inSub, scope)
		}
	}
	w.walkExpr(u.UpdateWhereExpr, inSub, scope)
}

// walkWindowDef mirrors tableWalker.walkWindowDef for column-ref
// collection: refs inside a window's PARTITION BY / ORDER BY / frame
// bounds must be resolved (R3) like any other expression.
func (w *refWalker) walkWindowDef(d *rsql.WindowDefinition, inSub bool, scope []dialect.ScopeItem) {
	if d == nil {
		return
	}
	for _, p := range d.Partitions {
		w.walkExpr(p, inSub, scope)
	}
	for _, ot := range d.OrderingTerms {
		if ot != nil {
			w.walkExpr(ot.X, inSub, scope)
		}
	}
	if d.Frame != nil {
		w.walkExpr(d.Frame.X, inSub, scope)
		w.walkExpr(d.Frame.Y, inSub, scope)
	}
}

func (w *refWalker) walkResultColumn(rc *rsql.ResultColumn, inSub bool, scope []dialect.ScopeItem) {
	if rc == nil {
		return
	}
	if rc.Star.IsValid() {
		w.out = append(w.out, dialect.ColRef{Star: true, Loc: rc.Star.Offset, InSubquery: inSub})
		return
	}
	w.walkExpr(rc.Expr, inSub, scope)
}

// walkSource walks a FROM source. ON-constraint expressions reference
// the join's tables (this select's own scope), while a nested derived
// table is entered with the enclosing scope only (non-lateral: it does
// not see its sibling FROM items).
func (w *refWalker) walkSource(src rsql.Source, inSub bool, scope, enclosing []dialect.ScopeItem) {
	switch v := src.(type) {
	case nil:
	case *rsql.JoinClause:
		w.walkSource(v.X, inSub, scope, enclosing)
		w.walkSource(v.Y, inSub, scope, enclosing)
		if on, ok := v.Constraint.(*rsql.OnConstraint); ok {
			outputs := w.outputs
			w.outputs = w.onOutputs
			w.walkExpr(on.X, inSub, scope)
			w.outputs = outputs
		}
	case *rsql.ParenSource:
		if sub, ok := v.X.(*rsql.SelectStatement); ok {
			w.walkFromBody(sub, inSub, enclosing)
			return
		}
		w.walkSource(v.X, inSub, scope, enclosing)
	case *rsql.QualifiedTableFunctionName:
		// TVF arguments are ordinary expressions in the current FROM
		// scope (they may reference preceding FROM items, lateral-style),
		// so their column refs must be resolved like any other.
		for _, a := range v.Args {
			w.walkExpr(a, inSub, scope)
		}
	case *rsql.SelectStatement:
		w.walkFromBody(v, inSub, enclosing)
	}
}

func (w *refWalker) walkExpr(e rsql.Expr, inSub bool, scope []dialect.ScopeItem) {
	if w.onNullTest != nil {
		if x := nullTestOperand(e); bareColumn(x) != nil {
			w.onNullTest(exprPos(unparen(x)))
		}
	}
	switch v := e.(type) {
	case nil:
	case *rsql.Ident:
		cr := w.ref(v.NamePos.Offset, inSub, scope)
		cr.Fields = []string{v.Name}
		w.out = append(w.out, cr)
	case *rsql.QualifiedRef:
		cr := w.ref(exprPos(v), inSub, scope)
		if v.Schema != nil {
			cr.Fields = append(cr.Fields, v.Schema.Name)
		}
		if v.Table != nil {
			cr.Fields = append(cr.Fields, v.Table.Name)
		}
		if v.Star.IsValid() {
			cr.Star = true
		} else if v.Column != nil {
			cr.Fields = append(cr.Fields, v.Column.Name)
		}
		w.out = append(w.out, cr)
	case *rsql.BinaryExpr:
		w.walkExpr(v.X, inSub, scope)
		if !namesTable(v) {
			w.walkExpr(v.Y, inSub, scope)
		}
		w.walkExpr(v.EscapeExpr, inSub, scope)
	case *rsql.UnaryExpr:
		w.walkExpr(v.X, inSub, scope)
	case *rsql.ParenExpr:
		w.walkExpr(v.X, inSub, scope)
	case *rsql.ExprList:
		for _, x := range v.Exprs {
			w.walkExpr(x, inSub, scope)
		}
	case *rsql.Call:
		for _, a := range v.Args {
			w.walkExpr(a, inSub, scope)
		}
		if v.Filter != nil {
			w.walkExpr(v.Filter.X, inSub, scope)
		}
		if v.Over != nil {
			w.walkWindowDef(v.Over.Definition, inSub, scope)
		}
	case *rsql.CaseExpr:
		w.walkExpr(v.Operand, inSub, scope)
		for _, b := range v.Blocks {
			w.walkExpr(b.Condition, inSub, scope)
			w.walkExpr(b.Body, inSub, scope)
		}
		w.walkExpr(v.ElseExpr, inSub, scope)
	case *rsql.CastExpr:
		w.walkExpr(v.X, inSub, scope)
	case *rsql.CollateExpr:
		w.walkExpr(v.X, inSub, scope)
	case *rsql.Null:
		w.walkExpr(v.X, inSub, scope)
	case *rsql.Range:
		w.walkExpr(v.X, inSub, scope)
		w.walkExpr(v.Y, inSub, scope)
	case *rsql.Exists:
		w.walkSelect(v.Select, true, scope)
	case rsql.SelectExpr:
		w.walkSelect(v.SelectStatement, true, scope)
	}
	// BindExpr, literals, Raise: no column references.
}

// ref starts the reference at loc.
func (w *refWalker) ref(loc int, inSub bool, scope []dialect.ScopeItem) dialect.ColRef {
	return dialect.ColRef{
		Loc: loc, InSubquery: inSub, Detached: w.detached,
		Scope: scope, ScopeAliases: dialect.ScopeNames(scope), ScopeOutputs: w.outputs.sub,
		Outputs: w.outputs.own,
	}
}

// namesTable reports whether v is `x IN t`, whose right side names a table
// and no column.
func namesTable(v *rsql.BinaryExpr) bool {
	if v.Op != rsql.IN && v.Op != rsql.NOTIN {
		return false
	}
	switch v.Y.(type) {
	case *rsql.Ident, *rsql.QualifiedRef:
		return true
	}
	return false
}

// sourceItems collects the FROM items of a single select's own FROM
// source. Nested subquery/derived-table bodies are not descended (their
// names belong to deeper scopes).
//
// Parentheses can carry an alias. Around one item it replaces the item's
// name (alias is the outermost such). Around a join it is one more name for
// the columns of every item inside, and hides the alias of a join further
// in (group is the outermost such). So an item has at most two entries,
// however deep the parentheses nest.
func sourceItems(src rsql.Source, alias, group *rsql.Ident, out *[]dialect.ScopeItem) {
	add := func(name, own *rsql.Ident, it dialect.ScopeItem) {
		own = cmp.Or(alias, own)
		it.Aliased = own != nil
		if name = cmp.Or(own, name); name != nil {
			it.Name = name.Name
		}
		*out = append(*out, it)
		if group != nil {
			it.Name, it.Aliased = group.Name, true
			*out = append(*out, it)
		}
	}
	switch v := src.(type) {
	case nil:
	case *rsql.JoinClause:
		group = cmp.Or(group, alias)
		sourceItems(v.X, nil, group, out)
		sourceItems(v.Y, nil, group, out)
	case *rsql.QualifiedTableName:
		var it dialect.ScopeItem
		if v.Name != nil {
			it.Table = v.Name.Name
		}
		if v.Schema != nil {
			it.Schema = v.Schema.Name
		}
		add(v.Name, v.Alias, it)
	case *rsql.ParenSource:
		if _, ok := v.X.(*rsql.SelectStatement); ok {
			add(nil, v.Alias, dialect.ScopeItem{})
			return
		}
		sourceItems(v.X, cmp.Or(alias, v.Alias), group, out)
	case *rsql.QualifiedTableFunctionName:
		// A TVF introduces an effective FROM name (alias else function
		// name) that a qualified ref can target, so it belongs in the
		// scope set exactly like a table's own name.
		add(v.Name, v.Alias, dialect.ScopeItem{})
	default:
		add(nil, nil, dialect.ScopeItem{})
	}
}

func exprPos(e rsql.Expr) int {
	switch v := e.(type) {
	case *rsql.Ident:
		return v.NamePos.Offset
	case *rsql.QualifiedRef:
		if v.Schema != nil {
			return v.Schema.NamePos.Offset
		}
		if v.Table != nil {
			return v.Table.NamePos.Offset
		}
		return -1
	case *rsql.BinaryExpr:
		return exprPos(v.X)
	case *rsql.UnaryExpr:
		return v.OpPos.Offset
	case *rsql.ParenExpr:
		return v.Lparen.Offset
	case *rsql.Call:
		return v.Name.NamePos.Offset
	case *rsql.CaseExpr:
		return v.Case.Offset
	case *rsql.CastExpr:
		return v.Cast.Offset
	case *rsql.CollateExpr:
		return exprPos(v.X)
	case *rsql.Null:
		return exprPos(v.X)
	case *rsql.Range:
		return exprPos(v.X)
	case *rsql.Exists:
		if v.Not.IsValid() {
			return v.Not.Offset
		}
		return v.Exists.Offset
	case *rsql.BindExpr:
		return v.NamePos.Offset
	case *rsql.StringLit:
		return v.ValuePos.Offset
	case *rsql.NumberLit:
		return v.ValuePos.Offset
	case *rsql.BoolLit:
		return v.ValuePos.Offset
	case *rsql.NullLit:
		return v.Pos.Offset
	case *rsql.BlobLit:
		return v.ValuePos.Offset
	case *rsql.TimestampLit:
		return v.ValuePos.Offset
	default:
		return -1
	}
}

// isScalarSubquery reports whether a projection expression IS a scalar
// subquery `(SELECT …)` (possibly wrapped in redundant parens). SQLite
// attributes such a column's provenance THROUGH the subquery to the base
// column, which is unsound for nullability (the subquery yields NULL on
// zero matches); the analyzer must not narrow it. An expression that
// merely CONTAINS a subquery (`(SELECT …) + 0`, `coalesce((SELECT …),x)`)
// already loses SQLite's attribution, so only the bare form matters.
func isScalarSubquery(e rsql.Expr) bool {
	for {
		switch v := e.(type) {
		case *rsql.ParenExpr:
			e = v.X
		case rsql.SelectExpr:
			return true
		case *rsql.SelectExpr:
			return true
		default:
			return false
		}
	}
}

// bareColumn returns the column path of a column reference, looking through
// parentheses only: SQLite reports `(x.n)` like `x.n`.
func bareColumn(e rsql.Expr) []string {
	for {
		switch v := e.(type) {
		case *rsql.ParenExpr:
			e = v.X
		case *rsql.Ident:
			return []string{v.Name}
		case *rsql.QualifiedRef:
			return columnPath(v)
		default:
			return nil
		}
	}
}

// columnPath is nil for `x.*`.
func columnPath(v *rsql.QualifiedRef) []string {
	if v.Column == nil {
		return nil
	}
	var out []string
	for _, id := range []*rsql.Ident{v.Schema, v.Table, v.Column} {
		if id != nil {
			out = append(out, id.Name)
		}
	}
	return out
}

func (t *tree) TargetItems() []dialect.TargetItem {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	if len(sel.ValueLists) > 0 {
		return t.valuesItems(sel.ValueLists)
	}
	var out []dialect.TargetItem
	for _, rc := range sel.Columns {
		item := dialect.TargetItem{}
		if rc.Alias != nil {
			item.Name = rc.Alias.Name
		}
		switch {
		case rc.Star.IsValid():
			item.Star = true
			item.Loc = rc.Star.Offset
		default:
			item.Loc = exprPos(rc.Expr)
			switch e := rc.Expr.(type) {
			case *rsql.QualifiedRef:
				if e.Star.IsValid() {
					item.Star = true
					if e.Table != nil {
						item.Qualifier = e.Table.Name
					}
				}
			case *rsql.Call:
				// SQLite matches function names ASCII-only.
				item.FuncName = dialect.ASCIILower(e.Name.Name)
				// A plain aggregate over one bare column: no FILTER,
				// no OVER, not the star form.
				if e.Filter == nil && e.Over == nil && !e.Star.IsValid() && len(e.Args) == 1 {
					switch a := e.Args[0].(type) {
					case *rsql.Ident:
						item.AggArg = []string{a.Name}
					case *rsql.QualifiedRef:
						if !a.Star.IsValid() && a.Table != nil && a.Column != nil {
							item.AggArg = []string{a.Table.Name, a.Column.Name}
						}
					}
				}
			}
			item.Column = bareColumn(rc.Expr)
			item.Total = totalExpr(rc.Expr)
			item.Sublink = isScalarSubquery(rc.Expr)
		}
		out = append(out, item)
	}
	for i := range out {
		out[i].Loc = t.b(out[i].Loc)
	}
	return out
}

// ReturningItems implements dialect.ReturningRows: SQLite attributes a
// RETURNING item through a scalar subquery as it does a select item.
func (t *tree) ReturningItems() []dialect.ReturningItem {
	var rc *rsql.ReturningClause
	switch s := t.first().(type) {
	case *rsql.InsertStatement:
		rc = s.ReturningClause
	case *rsql.UpdateStatement:
		rc = s.ReturningClause
	case *rsql.DeleteStatement:
		rc = s.ReturningClause
	}
	if rc == nil {
		return nil
	}
	out := make([]dialect.ReturningItem, len(rc.Columns))
	for i, c := range rc.Columns {
		out[i] = dialect.ReturningItem{Star: c.Star.IsValid(), Sublink: isScalarSubquery(c.Expr)}
	}
	return out
}

// valuesItems returns one item per column of a VALUES body. A column is a
// scalar subquery when it is one in any row: SQLite attributes it through the
// subquery of some row, and the value of any row can be NULL.
func (t *tree) valuesItems(rows []*rsql.ExprList) []dialect.TargetItem {
	out := make([]dialect.TargetItem, len(rows[0].Exprs))
	for i, e := range rows[0].Exprs {
		out[i].Loc = t.b(exprPos(e))
	}
	for _, row := range rows {
		for i, e := range row.Exprs[:min(len(row.Exprs), len(out))] {
			out[i].Sublink = out[i].Sublink || isScalarSubquery(e)
		}
	}
	return out
}

func (t *tree) TopConjunctLocs() []int {
	var where rsql.Expr
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		where = s.WhereExpr
	case *rsql.UpdateStatement:
		where = s.WhereExpr
	case *rsql.DeleteStatement:
		where = s.WhereExpr
	}
	var locs []int
	flattenConjuncts(where, &locs)
	return t.bLocs(locs)
}

func (t *tree) HavingConjunctLocs() []int {
	sel, ok := t.first().(*rsql.SelectStatement)
	if !ok {
		return nil
	}
	var locs []int
	flattenConjuncts(sel.HavingExpr, &locs)
	return t.bLocs(locs)
}

// bLocs translates a slice of rqlite rune offsets to byte offsets
// in place and returns it.
func (t *tree) bLocs(locs []int) []int {
	for i := range locs {
		locs[i] = t.b(locs[i])
	}
	return locs
}

func (t *tree) HasGroupBy() bool {
	s := t.sel()
	return s != nil && len(s.GroupByExprs) > 0
}

// NotNullConjuncts finds depth-0 WHERE conjuncts of the exact form
// `col IS NOT NULL` (or SQLite's `col NOTNULL`).
func (t *tree) NotNullConjuncts() []dialect.ColRef {
	var where rsql.Expr
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		where = s.WhereExpr
	case *rsql.UpdateStatement:
		where = s.WhereExpr
	case *rsql.DeleteStatement:
		where = s.WhereExpr
	}
	var nodes []rsql.Expr
	flattenConjunctNodes(where, &nodes)
	var out []dialect.ColRef
	for _, c := range nodes {
		nt, ok := c.(*rsql.Null)
		if !ok || nt.Op != rsql.NOTNULL {
			continue
		}
		ref := dialect.ColRef{Loc: exprPos(c)}
		switch x := nt.X.(type) {
		case *rsql.Ident:
			ref.Fields = []string{x.Name}
		case *rsql.QualifiedRef:
			if x.Star.IsValid() || x.Table == nil || x.Column == nil {
				continue
			}
			ref.Fields = []string{x.Table.Name, x.Column.Name}
		default:
			continue
		}
		ref.Loc = t.b(ref.Loc)
		out = append(out, ref)
	}
	return out
}

// ColumnEqualities implements dialect.ColumnEqualities. An equality is one
// whole conjunct of the WHERE clause or of a join's ON clause.
func (t *tree) ColumnEqualities() []dialect.ColumnEquality {
	sel, ok := t.first().(*rsql.SelectStatement)
	if !ok || sel.Compound != nil || sel.Source == nil {
		return nil
	}
	var nodes []rsql.Expr
	flattenConjunctNodes(sel.WhereExpr, &nodes)
	if !innerJoinConjuncts(sel.Source, &nodes) {
		return nil
	}
	column := func(e rsql.Expr) (dialect.ColRef, bool) {
		q, ok := e.(*rsql.QualifiedRef)
		if !ok || q.Star.IsValid() || q.Schema != nil || q.Table == nil || q.Column == nil {
			return dialect.ColRef{}, false
		}
		return dialect.ColRef{Fields: []string{q.Table.Name, q.Column.Name}, Loc: t.b(exprPos(e))}, true
	}
	var out []dialect.ColumnEquality
	for _, n := range nodes {
		eq, ok := n.(*rsql.BinaryExpr)
		if !ok || eq.Op != rsql.EQ {
			continue
		}
		l, lok := column(eq.X)
		r, rok := column(eq.Y)
		if lok && rok {
			out = append(out, dialect.ColumnEquality{Left: l, Right: r})
		}
	}
	return out
}

// innerJoinConjuncts collects the ON conjuncts of a FROM tree. It fails on
// an outer join, whose ON clause filters no row of the preserved side.
func innerJoinConjuncts(src rsql.Source, out *[]rsql.Expr) bool {
	switch v := src.(type) {
	case *rsql.QualifiedTableName:
		return true
	case *rsql.ParenSource:
		return v.Alias == nil && innerJoinConjuncts(v.X, out)
	case *rsql.JoinClause:
		if jt := joinType(v.Operator); jt != dialect.JoinInner && jt != dialect.JoinCross {
			return false
		}
		switch on := v.Constraint.(type) {
		case nil, *rsql.UsingConstraint:
		case *rsql.OnConstraint:
			flattenConjunctNodes(on.X, out)
		default:
			return false
		}
		return innerJoinConjuncts(v.X, out) && innerJoinConjuncts(v.Y, out)
	}
	return false
}

func flattenConjunctNodes(e rsql.Expr, out *[]rsql.Expr) {
	switch v := e.(type) {
	case nil:
		return
	case *rsql.ParenExpr:
		flattenConjunctNodes(v.X, out)
	case *rsql.BinaryExpr:
		if v.Op == rsql.AND {
			flattenConjunctNodes(v.X, out)
			flattenConjunctNodes(v.Y, out)
			return
		}
		*out = append(*out, v)
	default:
		*out = append(*out, e)
	}
}

// totalExpr reports a data-independent never-NULL expression (see
// dialect.TargetItem.Total).
func totalExpr(e rsql.Expr) bool {
	switch v := e.(type) {
	case *rsql.StringLit, *rsql.NumberLit, *rsql.BoolLit, *rsql.BlobLit:
		return true
	case *rsql.Exists:
		return true
	case *rsql.Null: // IS NULL / NOTNULL tests yield 0/1
		return true
	case *rsql.ParenExpr:
		return totalExpr(v.X)
	case *rsql.CastExpr:
		// SQLite CAST coerces rather than fails; NULL only from a
		// NULL operand.
		return totalExpr(v.X)
	case *rsql.Call:
		if v.Name != nil && dialect.ASCIILower(v.Name.Name) == "coalesce" {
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

// flattenConjuncts mirrors the other facades: parens are transparent
// and nested ANDs flatten.
func flattenConjuncts(e rsql.Expr, out *[]int) {
	switch v := e.(type) {
	case nil:
		return
	case *rsql.ParenExpr:
		flattenConjuncts(v.X, out)
	case *rsql.BinaryExpr:
		if v.Op == rsql.AND {
			flattenConjuncts(v.X, out)
			flattenConjuncts(v.Y, out)
			return
		}
		*out = append(*out, exprPos(v))
	default:
		*out = append(*out, exprPos(e))
	}
}

func (t *tree) OrderByLocs() []int {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var locs []int
	for _, ot := range sel.OrderingTerms {
		e := ot.X
		if p, ok := e.(*rsql.ParenExpr); ok {
			e = p.X
		}
		locs = append(locs, exprPos(e))
	}
	return t.bLocs(locs)
}

func (t *tree) OrderByNameLocs() []int {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var locs []int
	for _, ot := range sel.OrderingTerms {
		locs = appendBareNameLoc(locs, ot.X, true)
	}
	return t.bLocs(locs)
}

func (t *tree) GroupByNameLocs() []int {
	sel := t.sel()
	if sel == nil {
		return nil
	}
	var locs []int
	for _, e := range sel.GroupByExprs {
		locs = appendBareNameLoc(locs, e, false)
	}
	return t.bLocs(locs)
}

// appendBareNameLoc appends e's location when e is one unqualified name,
// looking through parentheses and, with collate, through COLLATE: SQLite
// matches an ORDER BY item with an output column whatever its collation
// (`ORDER BY x COLLATE nocase`), and a GROUP BY item never.
func appendBareNameLoc(locs []int, e rsql.Expr, collate bool) []int {
	for {
		if p, ok := e.(*rsql.ParenExpr); ok {
			e = p.X
			continue
		}
		if c, ok := e.(*rsql.CollateExpr); ok && collate {
			e = c.X
			continue
		}
		break
	}
	if id, ok := e.(*rsql.Ident); ok {
		locs = append(locs, id.NamePos.Offset)
	}
	return locs
}

// HasDistinctOn: SQLite has no DISTINCT ON.
func (t *tree) HasDistinctOn() bool { return false }

// HasLockingClause: SQLite has no FOR UPDATE.
func (t *tree) HasLockingClause() bool { return false }

// HasFetchWithTies: SQLite has no FETCH FIRST … WITH TIES.
func (t *tree) HasFetchWithTies() bool { return false }

func qtnSchema(q *rsql.QualifiedTableName) string {
	if q.Schema != nil {
		return q.Schema.Name
	}
	return ""
}

// insertSchema returns the INSERT target's database qualifier (rqlite's
// InsertStatement carries Schema separately from the QualifiedTableName
// the UPDATE/DELETE targets use). Dropping it would make a db-qualified
// write (INSERT INTO temp.t … RETURNING) look unqualified, so
// HasUnresolvableProvenance would not fire and the RETURNING columns
// would narrow through a same-named main-database table (design 05 §2b).
func insertSchema(s *rsql.InsertStatement) string {
	if s.Schema != nil {
		return s.Schema.Name
	}
	return ""
}
