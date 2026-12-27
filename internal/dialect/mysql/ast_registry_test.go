package mysql

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/moznion/go-sqletch/internal/dialect/dialecttest"
)

// The MySQL facade mostly walks with TiDB's own Node.Accept, so a new
// expression kind needs no code here. Node kinds and fields matter in the
// places below, and only those are registered:
//
//   - Accept itself: a field its method does not visit is invisible to
//     DeepTables (policy weaving) and ColumnRefs (R3).
//   - *ast.ColumnName held outside a ColumnNameExpr: colRefVisitor matches
//     the expression, not the bare name.
//   - collectJoin and collectDerived, which switch on the FROM node kinds.
//   - locateRelations, which reads tokens because relation nodes have no
//     offsets: any syntax between two relations can lose the second one.
//   - the native oracle, which reads each statement's clauses by name: an
//     unread clause is accepted without being resolved.

const tidbASTPackage = "github.com/pingcap/tidb/pkg/parser/ast"

// facadeStatements are the statement kinds the facade reads. Every other
// kind is StmtOther by Kind's default case and is refused by R1.
var facadeStatements = []string{"DeleteStmt", "InsertStmt", "SelectStmt", "SetOprStmt", "UpdateStmt"}

// narrowedFields hold less than their Go type admits.
var narrowedFields = map[string][]string{
	"SetOprSelectList.Selects":    {"SelectStmt", "SetOprSelectList"}, // set operation operands
	"TableOptimizerHint.HintData": {},                                 // numbers, names and time ranges
}

// statementNodes has one value of every node type a facade statement can
// contain, so that reflection can build each of them.
var statementNodes = []ast.Node{
	&ast.AggregateFuncExpr{},
	&ast.AsOfClause{},
	&ast.Assignment{},
	&ast.BetweenExpr{},
	&ast.BinaryOperationExpr{},
	&ast.ByItem{},
	&ast.CaseExpr{},
	&ast.ColumnName{},
	&ast.ColumnNameExpr{},
	&ast.CommonTableExpression{},
	&ast.CompareSubqueryExpr{},
	&ast.DefaultExpr{},
	&ast.DeleteStmt{},
	&ast.DeleteTableList{},
	&ast.ExistsSubqueryExpr{},
	&ast.FTSQueryFieldExpr{},
	&ast.FieldList{},
	&ast.FrameBound{},
	&ast.FrameClause{},
	&ast.FuncCallExpr{},
	&ast.FuncCastExpr{},
	&ast.GetFormatSelectorExpr{},
	&ast.GroupByClause{},
	&ast.HavingClause{},
	&ast.InsertStmt{},
	&ast.IsNullExpr{},
	&ast.IsTruthExpr{},
	&ast.JSONSumCrc32Expr{},
	&ast.Join{},
	&ast.Limit{},
	&ast.MatchAgainst{},
	&ast.MaxValueExpr{},
	&ast.OnCondition{},
	&ast.OrderByClause{},
	&ast.ParenthesesExpr{},
	&ast.PartitionByClause{},
	&ast.PatternInExpr{},
	&ast.PatternLikeOrIlikeExpr{},
	&ast.PatternRegexpExpr{},
	&ast.PositionExpr{},
	&ast.RowExpr{},
	&ast.SelectField{},
	&ast.SelectIntoOption{},
	&ast.SelectStmt{},
	&ast.SetCollationExpr{},
	&ast.SetOprSelectList{},
	&ast.SetOprStmt{},
	&ast.SubqueryExpr{},
	&ast.TableName{},
	&ast.TableNameExpr{},
	&ast.TableOptimizerHint{},
	&ast.TableRefsClause{},
	&ast.TableSample{},
	&ast.TableSource{},
	&ast.TimeUnitExpr{},
	&ast.TrimDirectionExpr{},
	&ast.UnaryOperationExpr{},
	&ast.UpdateStmt{},
	&ast.ValuesExpr{},
	&ast.VariableExpr{},
	&ast.WhenClause{},
	&ast.WildCardField{},
	&ast.WindowFuncExpr{},
	&ast.WindowSpec{},
	&ast.WithClause{},
}

func statementTypes(t *testing.T) (map[string]dialecttest.ASTType, []string) {
	t.Helper()
	all := dialecttest.ASTTypes(t, tidbASTPackage, "Node")
	return all, dialecttest.Reachable(t, all, facadeStatements, narrowedFields)
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// ---- Accept ----------------------------------------------------------------

// acceptSkips are the node-holding fields TiDB's Accept does not visit,
// with the reason DeepTables loses no table read there. Column names are
// covered by columnNameFields.
var acceptSkips = map[string]string{
	"DefaultExpr.Name":                     "holds a column name (columnNameFields)",
	"DeleteStmt.TableHints":                hintsReadNothing,
	"InsertStmt.TableHints":                hintsReadNothing,
	"SelectField.WildCard":                 "holds a qualifier, not a table read; colRefVisitor and TargetItems read it from the SelectField",
	"SelectStmt.SelectIntoOpt":             "holds a file name",
	"SelectStmt.SelectStmtOpts.TableHints": hintsReadNothing,
	"UpdateStmt.TableHints":                hintsReadNothing,
}

const hintsReadNothing = "optimizer hints name tables the statement reads elsewhere"

var nodeInterface = reflect.TypeFor[ast.Node]()

// acceptProbe builds a node whose every child field holds a distinct
// marker node, and records which markers Accept enters.
type acceptProbe struct {
	root    ast.Node
	markers map[ast.Node]string
	// byValue finds markers of slices of node VALUES, whose Accept runs on
	// a copy with another address.
	byValue map[reflect.Type]string
	entered map[string]bool
}

func (p *acceptProbe) Enter(n ast.Node) (ast.Node, bool) {
	if n == p.root {
		return n, false
	}
	if path, ok := p.markers[n]; ok {
		p.entered[path] = true
	} else if path, ok := p.byValue[reflect.TypeOf(n)]; ok {
		p.entered[path] = true
	}
	return n, true
}

func (p *acceptProbe) Leave(n ast.Node) (ast.Node, bool) { return n, true }

// place puts a marker into v, a field or element that may hold a node.
func (p *acceptProbe) place(v reflect.Value, path string) {
	switch typ := v.Type(); typ.Kind() {
	case reflect.Interface:
		if !typ.Implements(nodeInterface) {
			return
		}
		for _, n := range statementNodes {
			if nt := reflect.TypeOf(n); nt.Implements(typ) {
				marker := reflect.New(nt.Elem())
				v.Set(marker)
				p.markers[marker.Interface().(ast.Node)] = path
				return
			}
		}
	case reflect.Pointer:
		if typ.Elem().Kind() != reflect.Struct || typ.Elem().PkgPath() != tidbASTPackage {
			return
		}
		v.Set(reflect.New(typ.Elem()))
		if typ.Implements(nodeInterface) {
			p.markers[v.Interface().(ast.Node)] = path
			return
		}
		p.fill(v.Elem(), path)
	case reflect.Struct:
		if typ.PkgPath() != tidbASTPackage {
			return
		}
		if reflect.PointerTo(typ).Implements(nodeInterface) {
			p.markers[v.Addr().Interface().(ast.Node)] = path
			p.byValue[reflect.PointerTo(typ)] = path
			return
		}
		p.fill(v, path)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(typ, 1, 1))
		p.place(v.Index(0), path)
	}
}

func (p *acceptProbe) fill(v reflect.Value, path string) {
	for sf, f := range v.Fields() {
		if sf.IsExported() {
			p.place(f, path+"."+sf.Name)
		}
	}
}

func TestASTRegistry_AcceptVisitsEveryField(t *testing.T) {
	all, reachable := statementTypes(t)

	registered := map[string]bool{}
	for _, n := range statementNodes {
		registered[reflect.TypeOf(n).Elem().Name()] = true
	}
	nodes := slices.DeleteFunc(slices.Clone(reachable), func(name string) bool {
		return !slices.Contains(all[name].Interfaces, "Node") // helpers are filled in place
	})
	dialecttest.CheckRegistry(t, "statement node", nodes, registered)

	skipped := map[string]bool{}
	for _, n := range statementNodes {
		typ := reflect.TypeOf(n).Elem()
		root := reflect.New(typ)
		p := &acceptProbe{
			root: root.Interface().(ast.Node), markers: map[ast.Node]string{},
			byValue: map[reflect.Type]string{}, entered: map[string]bool{},
		}
		p.fill(root.Elem(), typ.Name())
		p.root.Accept(p)

		paths := slices.Sorted(maps.Values(p.markers))
		for _, path := range paths {
			if !p.entered[path] {
				skipped[path] = true
			}
		}
		// The type information and the probe must agree on what a node can
		// be in, or the probe is silent about a field it could not fill.
		for _, f := range all[typ.Name()].ChildFields {
			field := typ.Name() + "." + f.Name
			if held, ok := narrowedFields[field]; ok && len(held) == 0 {
				continue
			}
			if !slices.ContainsFunc(paths, func(p string) bool { return p == field || strings.HasPrefix(p, field+".") }) {
				t.Errorf("no marker could be placed in %s", field)
			}
		}
	}
	dialecttest.CheckRegistry(t, "field Accept does not visit", sortedKeys(skipped), acceptSkips)
}

// ---- parsed statements -----------------------------------------------------

// hasField reports whether a node of type typ in the parsed statement has
// a non-zero field: whether a case's SQL exercises what it is filed under.
func hasField(t *testing.T, sql, field string) bool {
	t.Helper()
	typ, name, _ := strings.Cut(field, ".")
	var visit func(v reflect.Value) bool
	visit = func(v reflect.Value) bool {
		switch v.Kind() {
		case reflect.Pointer, reflect.Interface:
			return !v.IsNil() && visit(v.Elem())
		case reflect.Slice:
			for i := range v.Len() {
				if visit(v.Index(i)) {
					return true
				}
			}
		case reflect.Struct:
			if v.Type().PkgPath() != tidbASTPackage {
				return false
			}
			if v.Type().Name() == typ && !v.FieldByName(name).IsZero() {
				return true
			}
			for sf, f := range v.Fields() {
				if sf.IsExported() && visit(f) {
					return true
				}
			}
		}
		return false
	}
	return visit(reflect.ValueOf(parse(t, sql).(*tree).first()))
}

// ---- column names ----------------------------------------------------------

// columnNameField is a field that holds a bare *ast.ColumnName. sql puts
// `secret` in it.
type columnNameField struct {
	sql      string
	reported bool   // ColumnRefs reports the name
	why      string // why not reporting it is right, or what is lost
}

var columnNameFields = map[string]columnNameField{
	"Assignment.Column":   {sql: "UPDATE g SET secret = 1", why: "names the written table's own column"},
	"ColumnNameExpr.Name": {sql: "SELECT secret FROM g", reported: true},
	"DefaultExpr.Name": {
		sql: "SELECT DEFAULT(secret) FROM g",
		why: "gap: a column reference R3 does not see, and Accept does not visit it either",
	},
	"InsertStmt.Columns": {sql: "INSERT INTO g (secret) VALUES (1)", why: "names the written table's own columns"},
	"Join.Using": {
		sql: "SELECT 1 FROM u JOIN g USING (secret)",
		why: "gap: a column reference R3 does not see",
	},
	"MatchAgainst.ColumnNames": {
		sql: "SELECT 1 FROM g WHERE MATCH(secret) AGAINST ('x')",
		why: "gap: a column reference R3 does not see",
	},
}

func TestASTRegistry_ColumnNameFields(t *testing.T) {
	all, reachable := statementTypes(t)
	var found []string
	for _, name := range reachable {
		for _, f := range all[name].ChildFields {
			if slices.Equal(f.Holds, []string{"ColumnName"}) {
				found = append(found, name+"."+f.Name)
			}
		}
	}
	dialecttest.CheckRegistry(t, "field holding a bare column name", found, columnNameFields)
	for _, field := range sortedKeys(columnNameFields) {
		tc := columnNameFields[field]
		if !hasField(t, tc.sql, field) {
			t.Errorf("%s: %q does not set the field", field, tc.sql)
		}
		_, reported := findScope(parse(t, tc.sql).ColumnRefs(), "secret")
		if reported != tc.reported {
			t.Errorf("%s: ColumnRefs reports the name = %v, registered as %v", field, reported, tc.reported)
		}
		if !tc.reported && tc.why == "" {
			t.Errorf("%s: not reported and gives no reason", field)
		}
	}
}

// ---- FROM node kinds -------------------------------------------------------

// fromKind is what collectJoin, collectDerived and selectFromNames must
// make of one ast.ResultSetNode kind.
type fromKind struct {
	from      string
	relations []string // Relations: table name, "" for an opaque source
	scope     []string // names a column inside the select can be qualified with
	derived   int      // DerivedRels count
	never     string   // why the parser never puts the kind in a FROM clause
}

// A parenthesized join is a Join too, held directly by the outer Join. The
// readers' branches for a Join inside a TableSource are defensive: this
// grammar never builds one, so no statement can cover them.
var fromKinds = map[string]fromKind{
	"Join":         {from: "a JOIN b", relations: []string{"a", "b"}, scope: []string{"a", "b"}},
	"SelectStmt":   {from: "(SELECT 1) AS d", relations: []string{""}, scope: []string{"d"}, derived: 1},
	"SetOprStmt":   {from: "(SELECT 1 UNION SELECT 2) AS d", relations: []string{""}, scope: []string{"d"}, derived: 1},
	"SubqueryExpr": {never: "a FROM subquery is the query itself in TableSource.Source; SubqueryExpr is an expression"},
	"TableName":    {from: "a", relations: []string{"a"}, scope: []string{"a"}},
	"TableSource":  {from: "a AS x", relations: []string{"a"}, scope: []string{"x"}},
}

func TestASTRegistry_FromKinds(t *testing.T) {
	all, _ := statementTypes(t)
	dialecttest.CheckRegistry(t, "FROM node kind", dialecttest.Implementers(all, "ResultSetNode"), fromKinds)
	for _, name := range sortedKeys(fromKinds) {
		tc := fromKinds[name]
		if tc.never != "" {
			continue
		}
		tr := parse(t, "SELECT 1 FROM "+tc.from).(*tree)
		if got := fromNodeKinds(tr.sel().From.TableRefs); !slices.Contains(got, name) {
			t.Errorf("FROM %s has the node kinds %v, want %s among them", tc.from, got, name)
		}
		var rels []string
		for _, r := range tr.Relations() {
			rels = append(rels, r.Table)
		}
		if !slices.Equal(rels, tc.relations) {
			t.Errorf("%s: Relations = %q, want %q", name, rels, tc.relations)
		}
		if got := len(tr.DerivedRels()); got != tc.derived {
			t.Errorf("%s: %d DerivedRels, want %d", name, got, tc.derived)
		}
		ref, ok := findScope(parse(t, "SELECT (SELECT g.secret FROM "+tc.from+") FROM g").ColumnRefs(), "g", "secret")
		if !ok || !slices.Equal(ref.ScopeAliases, tc.scope) {
			t.Errorf("%s: ScopeAliases = %q, want %q", name, ref.ScopeAliases, tc.scope)
		}
	}
}

func fromNodeKinds(n ast.ResultSetNode) []string {
	if n == nil {
		return nil
	}
	kinds := []string{reflect.TypeOf(n).Elem().Name()}
	switch v := n.(type) {
	case *ast.Join:
		kinds = append(append(kinds, fromNodeKinds(v.Left)...), fromNodeKinds(v.Right)...)
	case *ast.TableSource:
		kinds = append(kinds, fromNodeKinds(v.Source)...)
	}
	return kinds
}

// ---- lexical relation recovery ---------------------------------------------

// locateCase is a statement whose last `later` is a relation behind the
// syntax a field stands for. locateRelations must find it there.
type locateCase struct {
	sql string
	// lost says what goes wrong when the relation is not located. Such a
	// case fails once it is.
	lost string
	// never says why no SQL sets the field.
	never string
}

// tableFactorFields has every exported field of the nodes that make up a
// FROM clause. All fields count, not only node-holding ones: the parser
// can drop a construct's tokens into any of them.
var tableFactorFields = map[string][]locateCase{
	"Join.ExplicitParens": {{sql: "SELECT 1 FROM (a JOIN b), later"}},
	"Join.Left":           {{sql: "SELECT 1 FROM (a, b) JOIN later"}},
	"Join.NaturalJoin":    {{sql: "SELECT 1 FROM a NATURAL JOIN later"}},
	"Join.On":             {{sql: "SELECT 1 FROM a JOIN b ON (a.later = b.later), later"}},
	"Join.Right":          {{sql: "SELECT 1 FROM a, later"}},
	"Join.StraightJoin":   {{sql: "SELECT 1 FROM a STRAIGHT_JOIN later"}},
	"Join.Tp":             {{sql: "SELECT 1 FROM a RIGHT OUTER JOIN later ON TRUE"}},
	"Join.Using":          {{sql: "SELECT 1 FROM a JOIN b USING (later) JOIN later"}},

	"TableName.AsOf": {{sql: "SELECT 1 FROM a AS OF TIMESTAMP (later), later"}},
	"TableName.IndexHints": {
		{sql: "SELECT 1 FROM a USE INDEX (later), later"},
		{sql: "SELECT 1 FROM a USE INDEX FOR JOIN (i), later"},
		{
			sql:  "SELECT 1 FROM a USE INDEX FOR JOIN (later), later",
			lost: "gap: JOIN makes the hint's paren a table group, so an index named like the relation is taken for it",
		},
		{
			sql:  "SELECT 1 FROM a USE INDEX FOR ORDER BY (i), later",
			lost: "gap: ORDER closes the FROM region; the scanner also reads it as a clause and refuses a construct after it (SQLETCH007)",
		},
		{
			sql:  "SELECT 1 FROM a USE INDEX FOR GROUP BY (i), later",
			lost: "gap: GROUP closes the FROM region, as ORDER does",
		},
	},
	"TableName.IsAlias":        {{never: "TiDB's planner sets it, the parser does not"}},
	"TableName.Name":           {{sql: "SELECT 1 FROM a JOIN later"}},
	"TableName.PartitionNames": {{sql: "SELECT 1 FROM a PARTITION (later), later"}},
	"TableName.Schema":         {{sql: "SELECT 1 FROM later.a, db.later"}},
	"TableName.TableSample":    {{sql: "SELECT 1 FROM a TABLESAMPLE SYSTEM (10 PERCENT), later"}},

	"TableSource.AsName":      {{sql: "SELECT 1 FROM a AS later, later"}, {sql: "SELECT 1 FROM a later, later"}},
	"TableSource.ColumnNames": {{sql: "SELECT 1 FROM a, LATERAL (SELECT 1) AS d (later), later"}},
	"TableSource.Lateral":     {{sql: "SELECT 1 FROM a, LATERAL (SELECT 1 FROM later) AS d, later"}},
	"TableSource.Source":      {{sql: "SELECT 1 FROM (SELECT 1 FROM later) AS d, later"}},
}

func TestASTRegistry_RelationsLocatedBehindEveryTableFactorField(t *testing.T) {
	all, _ := statementTypes(t)
	var found []string
	for _, name := range []string{"Join", "TableName", "TableSource"} {
		typ := all[name]
		for _, f := range typ.Fields {
			if f != "node" { // the embedded base: source text and offsets
				found = append(found, name+"."+f)
			}
		}
	}
	dialecttest.CheckRegistry(t, "table factor field", found, tableFactorFields)
	for _, field := range sortedKeys(tableFactorFields) {
		for _, tc := range tableFactorFields[field] {
			if tc.never != "" {
				continue
			}
			if !hasField(t, tc.sql, field) {
				t.Errorf("%s: %q does not set the field", field, tc.sql)
			}
			loc := -1
			for _, r := range parse(t, tc.sql).Relations() {
				if r.Table == "later" {
					loc = r.Loc
				}
			}
			want := strings.LastIndex(tc.sql, "later")
			switch {
			case tc.lost == "" && loc != want:
				t.Errorf("%s: later is located at %d in %q, want %d", field, loc, tc.sql, want)
			case tc.lost != "" && loc == want:
				t.Errorf("%s: later is located in %q, but is registered as lost (%s)", field, tc.sql, tc.lost)
			}
		}
	}
}

// ---- native oracle ---------------------------------------------------------

// nativeField is what the native oracle does with one clause.
type nativeField struct {
	// sql puts something the server cannot prepare in the field.
	sql string
	// refusal is part of the error Describe answers sql with. When it is
	// empty and sql is set, Describe accepts sql although the server
	// refuses it; why says so.
	refusal string
	why     string
	// serverErr is the error the server refuses such an accepted sql with
	// (TestASTRegistry_ServerRefusesNativeGaps).
	serverErr uint16
	// serverNear is where the server's parser stops. ER_PARSE_ERROR answers
	// any syntax error, so the number alone does not show that the clause
	// is what the server refuses.
	serverNear string
}

const (
	noReference  = "holds no name the server would resolve"
	literalLimit = "the grammar admits only literals and placeholders"
	noReturning  = "gap: MySQL has no RETURNING (ER_PARSE_ERROR), the TiDB grammar has"
)

var nativeFields = map[string]nativeField{
	"DeleteStmt.Limit":      {why: literalLimit},
	"DeleteStmt.Order":      {sql: "DELETE FROM users ORDER BY nosuch LIMIT 1", refusal: `"nosuch"`},
	"DeleteStmt.Returning":  {sql: "DELETE FROM users RETURNING id", why: noReturning, serverErr: gomysql.ER_PARSE_ERROR, serverNear: "id"},
	"DeleteStmt.TableHints": {why: noReference},
	"DeleteStmt.TableRefs":  {sql: "DELETE FROM nosuch", refusal: `"nosuch"`},
	"DeleteStmt.Tables":     {sql: "DELETE nosuch FROM users JOIN orgs ON TRUE", refusal: `"nosuch"`},
	"DeleteStmt.Where":      {sql: "DELETE FROM users WHERE nosuch = 1", refusal: `"nosuch"`},
	"DeleteStmt.With":       {sql: "WITH c AS (SELECT nosuch) DELETE FROM users", refusal: "WITH"},

	"InsertStmt.Columns":     {sql: "INSERT INTO users (nosuch) VALUES (1)", refusal: `"nosuch"`},
	"InsertStmt.Lists":       {sql: "INSERT INTO users (email) VALUES (nosuch)", refusal: `"nosuch"`},
	"InsertStmt.OnDuplicate": {sql: "INSERT INTO users (email) VALUES ('x') ON DUPLICATE KEY UPDATE email = nosuch", refusal: `"nosuch"`},
	"InsertStmt.Returning":   {sql: "INSERT INTO users (email) VALUES ('x') RETURNING id", why: noReturning, serverErr: gomysql.ER_PARSE_ERROR, serverNear: "RETURNING id"},
	"InsertStmt.Select":      {sql: "INSERT INTO users (email) SELECT nosuch", refusal: "INSERT ... SELECT"},
	"InsertStmt.Table":       {sql: "INSERT INTO nosuch (email) VALUES ('x')", refusal: `"nosuch"`},
	"InsertStmt.TableHints":  {why: noReference},

	"SelectStmt.Fields":         {sql: "SELECT nosuch FROM users", refusal: `"nosuch"`},
	"SelectStmt.From":           {sql: "SELECT id FROM nosuch", refusal: `"nosuch"`},
	"SelectStmt.GroupBy":        {sql: "SELECT id FROM users GROUP BY nosuch", refusal: `"nosuch"`},
	"SelectStmt.Having":         {sql: "SELECT id FROM users HAVING nosuch = 1", refusal: `"nosuch"`},
	"SelectStmt.Limit":          {why: literalLimit},
	"SelectStmt.Lists":          {sql: "VALUES ROW(nosuch)", refusal: "* with no tables"},
	"SelectStmt.LockInfo":       {sql: "SELECT id FROM users FOR UPDATE OF nosuch", why: "gap: the server refuses an unknown table (ER_UNRESOLVED_TABLE_LOCK)", serverErr: 3568},
	"SelectStmt.OrderBy":        {sql: "SELECT id FROM users ORDER BY nosuch", refusal: `"nosuch"`},
	"SelectStmt.SelectIntoOpt":  {sql: "SELECT id FROM users INTO OUTFILE 'x'", refusal: "INTO"},
	"SelectStmt.SelectStmtOpts": {why: noReference},
	"SelectStmt.TableHints":     {why: noReference},
	"SelectStmt.Where":          {sql: "SELECT id FROM users WHERE nosuch = 1", refusal: `"nosuch"`},
	"SelectStmt.WindowSpecs":    {sql: "SELECT id FROM users WINDOW w AS (ORDER BY nosuch)", refusal: "WINDOW"},
	"SelectStmt.With":           {sql: "WITH c AS (SELECT nosuch) SELECT id FROM users", refusal: "WITH"},

	"UpdateStmt.Limit":      {why: literalLimit},
	"UpdateStmt.List":       {sql: "UPDATE users SET email = nosuch", refusal: `"nosuch"`},
	"UpdateStmt.Order":      {sql: "UPDATE users SET email = 'x' ORDER BY nosuch LIMIT 1", refusal: `"nosuch"`},
	"UpdateStmt.Returning":  {sql: "UPDATE users SET email = 'x' RETURNING id", why: noReturning, serverErr: gomysql.ER_PARSE_ERROR, serverNear: "RETURNING id"},
	"UpdateStmt.TableHints": {why: noReference},
	"UpdateStmt.TableRefs":  {sql: "UPDATE nosuch SET email = 'x'", refusal: `"nosuch"`},
	"UpdateStmt.Where":      {sql: "UPDATE users SET email = 'x' WHERE nosuch = 1", refusal: `"nosuch"`},
	"UpdateStmt.With":       {sql: "WITH c AS (SELECT nosuch) UPDATE users SET email = 'x'", refusal: "WITH"},

	"Join.Left":             {sql: "SELECT users.id FROM nosuch JOIN users", refusal: `"nosuch"`},
	"Join.On":               {sql: "SELECT users.id FROM users JOIN orgs ON nosuch = 1", refusal: `"nosuch"`},
	"Join.Right":            {sql: "SELECT users.id FROM users JOIN nosuch", refusal: `"nosuch"`},
	"Join.Using":            {sql: "SELECT users.id FROM users JOIN orgs USING (nosuch)", refusal: "USING"},
	"TableName.AsOf":        {sql: "SELECT id FROM users AS OF TIMESTAMP nosuch", why: "gap: TiDB syntax MySQL does not have (ER_PARSE_ERROR)", serverErr: gomysql.ER_PARSE_ERROR, serverNear: "OF TIMESTAMP nosuch"},
	"TableName.TableSample": {sql: "SELECT id FROM users TABLESAMPLE SYSTEM (10 PERCENT)", why: "gap: MySQL's TABLESAMPLE takes no PERCENT (ER_PARSE_ERROR)", serverErr: gomysql.ER_PARSE_ERROR, serverNear: "PERCENT)"},
	"TableSource.Source":    {sql: "SELECT 1 AS one FROM (SELECT nosuch) AS d", refusal: "derived table"},

	"DefaultExpr.Name":         {sql: "SELECT id FROM users WHERE DEFAULT(nosuch) = 1", why: "gap: the server refuses an unknown column (ER_BAD_FIELD_ERROR)", serverErr: gomysql.ER_BAD_FIELD_ERROR},
	"MatchAgainst.ColumnNames": {sql: "SELECT id FROM users WHERE MATCH(nosuch) AGAINST ('x')", why: "gap: the server refuses an unknown column (ER_BAD_FIELD_ERROR)", serverErr: gomysql.ER_BAD_FIELD_ERROR},
}

func TestASTRegistry_NativeOracleReadsEveryClause(t *testing.T) {
	all, _ := statementTypes(t)
	var found []string
	for _, name := range []string{
		"DeleteStmt", "InsertStmt", "SelectStmt", "UpdateStmt", // SetOprStmt is refused whole
		"Join", "TableName", "TableSource",
		"DefaultExpr", "MatchAgainst", // refVisitor matches ColumnNameExpr only
	} {
		for _, f := range all[name].ChildFields {
			if field := name + "." + f.Name; field != "MatchAgainst.Against" { // an ordinary expression
				found = append(found, field)
			}
		}
	}
	dialecttest.CheckRegistry(t, "native oracle clause", found, nativeFields)
	oracle := nativeOracle(t)
	for _, field := range sortedKeys(nativeFields) {
		tc := nativeFields[field]
		if tc.refusal == "" && tc.why == "" {
			t.Errorf("%s: not refused and gives no reason", field)
		}
		if accepted := tc.sql != "" && tc.refusal == ""; accepted != (tc.serverErr != 0) {
			t.Errorf("%s: serverErr belongs to exactly the entries whose sql Describe accepts", field)
		}
		if (tc.serverErr == gomysql.ER_PARSE_ERROR) != (tc.serverNear != "") {
			t.Errorf("%s: serverNear belongs to exactly the ER_PARSE_ERROR entries", field)
		}
		if tc.sql == "" {
			continue
		}
		if !hasField(t, tc.sql, field) {
			t.Errorf("%s: %q does not set the field", field, tc.sql)
		}
		_, err := oracle.Describe(context.Background(), tc.sql)
		switch {
		case tc.refusal == "" && err != nil:
			t.Errorf("%s: %q is refused (%v), but is registered as accepted (%s)", field, tc.sql, err, tc.why)
		case tc.refusal != "" && err == nil:
			t.Errorf("%s: Describe accepts %q", field, tc.sql)
		case tc.refusal != "" && !strings.Contains(err.Error(), tc.refusal):
			t.Errorf("%s: %q is refused with %q, want it to name %s", field, tc.sql, err, tc.refusal)
		}
	}
}
