package sqlite

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	rsql "github.com/rqlite/sql"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/dialecttest"
)

// The walkers in frontend.go name rqlite's node kinds and fields by hand,
// so a kind or a field they do not name is skipped without an error: a
// policy-designated table read there is not woven, and a column reference
// there is not checked by R3. The tests in this file enumerate the node
// kinds and fields from the parser package itself and require each one to
// be registered below. A registration is not trusted either: "walked" must
// be shown by a statement whose table or column the walker reports from
// that field.

const rqlitePackage = "github.com/rqlite/sql"

// walkedStatements are the statement kinds the walkers accept. Every other
// kind is StmtOther (TestASTRegistry_OtherStatementKinds).
var walkedStatements = []string{"DeleteStatement", "InsertStatement", "SelectStatement", "UpdateStatement"}

type fieldStatus int

const (
	// statusWalked: a position case makes the walker report a name from
	// inside the field.
	statusWalked fieldStatus = iota
	// statusIgnored: the field holds nothing the walker has to report.
	statusIgnored
	// statusRefused: the engine rejects every statement that has what the
	// walker would have to report in the field, so none is ever generated.
	statusRefused
	// statusGap: the walker misses a name it would have to report. The
	// entry records the consequence and fails once the walker reports it.
	statusGap
)

type fieldRule struct {
	status fieldStatus
	why    string
	// sql and engineErr are the evidence of statusRefused: a statement
	// with `g.secret` in the field, and the engine's reason to reject it.
	sql, engineErr string
}

var walked = fieldRule{status: statusWalked}

func ignored(why string) fieldRule { return fieldRule{status: statusIgnored, why: why} }

func gap(why string) fieldRule { return fieldRule{status: statusGap, why: why} }

func refused(sql, engineErr, why string) fieldRule {
	return fieldRule{status: statusRefused, sql: sql, engineErr: engineErr, why: why}
}

// walkerRules says what tableWalker (DeepTables) and refWalker
// (ColumnRefs) do with one field.
type walkerRules struct{ deepTables, columnRefs fieldRule }

func both(r fieldRule) walkerRules { return walkerRules{deepTables: r, columnRefs: r} }

// astFieldRules accounts for every field that can hold a node, of every
// type a walked statement can contain.
var astFieldRules = map[string]walkerRules{
	"Assignment.Columns":    both(ignored("names the written table's own columns")),
	"Assignment.Expr":       both(walked),
	"BinaryExpr.EscapeExpr": both(walked),
	"BinaryExpr.X":          both(walked),
	"BinaryExpr.Y":          both(walked),
	"CTE.Columns":           both(ignored("names the CTE's output columns")),
	"CTE.Select":            both(walked),
	"CTE.TableName":         both(ignored("declares the CTE's name; CTEs() reports it")),
	"Call.Args":             both(walked),
	"Call.Filter":           both(walked),
	"Call.Name":             {deepTables: walked, columnRefs: ignored("a function name, or the table of `x IN t()` and `x IN t(args)`")},
	"Call.Over":             both(walked),
	"Call.Schema":           {deepTables: walked, columnRefs: ignored("a database name")},
	"CaseBlock.Body":        both(walked),
	"CaseBlock.Condition":   both(walked),
	"CaseExpr.Blocks":       both(walked),
	"CaseExpr.ElseExpr":     both(walked),
	"CaseExpr.Operand":      both(walked),
	"CastExpr.Type":         both(ignored("a type name")),
	"CastExpr.X":            both(walked),
	"CollateExpr.Collation": both(ignored("a collation name")),
	"CollateExpr.X":         both(walked),
	"CollationClause.Name":  both(ignored("a collation name")),
	"DeleteStatement.LimitExpr": both(refused("DELETE FROM g LIMIT g.secret",
		"near \"LIMIT\": syntax error",
		"the engine is built without UPDATE/DELETE LIMIT")),
	"DeleteStatement.OffsetExpr": both(refused("DELETE FROM g LIMIT 1 OFFSET g.secret",
		"near \"LIMIT\": syntax error",
		"the engine is built without UPDATE/DELETE LIMIT")),
	"DeleteStatement.OrderingTerms": both(refused("DELETE FROM g ORDER BY g.secret LIMIT 1",
		"near \"ORDER\": syntax error",
		"the engine is built without UPDATE/DELETE LIMIT")),
	"DeleteStatement.ReturningClause": both(walked),
	"DeleteStatement.Table":           {deepTables: walked, columnRefs: ignored("a table name")},
	"DeleteStatement.WhereExpr":       both(walked),
	"DeleteStatement.WithClause":      both(walked),
	"Exists.Select":                   both(walked),
	"ExprList.Exprs":                  both(walked),
	"FilterClause.X":                  both(walked),
	"FrameSpec.X":                     both(walked),
	"FrameSpec.Y":                     both(walked),
	"IndexedColumn.X": {deepTables: refused("INSERT INTO g (id) VALUES (1) ON CONFLICT (id, g.secret) DO NOTHING",
		"ON CONFLICT clause does not match any PRIMARY KEY or UNIQUE constraint",
		"a conflict target must equal an index of the target table, and an index cannot contain a subquery"), columnRefs: ignored("names the INSERT target's own index columns; an INSERT has no optional join a guard could cover")},
	"InsertStatement.Alias":             both(ignored("names the INSERT target, which is never an optional join")),
	"InsertStatement.Columns":           both(ignored("names the written table's own columns")),
	"InsertStatement.ReturningClause":   both(walked),
	"InsertStatement.Schema":            {deepTables: walked, columnRefs: ignored("a database name")},
	"InsertStatement.Select":            both(walked),
	"InsertStatement.Table":             {deepTables: walked, columnRefs: ignored("a table name")},
	"InsertStatement.UpsertClauses":     both(walked),
	"InsertStatement.ValueLists":        both(walked),
	"InsertStatement.WithClause":        both(walked),
	"JoinClause.Constraint":             both(walked),
	"JoinClause.Operator":               both(ignored("keyword positions only")),
	"JoinClause.X":                      both(walked),
	"JoinClause.Y":                      both(walked),
	"Null.X":                            both(walked),
	"OnConstraint.X":                    both(walked),
	"OrderingTerm.X":                    both(walked),
	"OverClause.Definition":             both(walked),
	"OverClause.Name":                   both(ignored("a window name; its definition is SelectStatement.Windows")),
	"ParenExpr.X":                       both(walked),
	"ParenSource.Alias":                 both(ignored("an alias; Relations and DerivedRels report it")),
	"ParenSource.X":                     both(walked),
	"QualifiedRef.Column":               both(walked),
	"QualifiedRef.Schema":               {deepTables: ignored("only a three-part column reference sets it; `x IN schema.table` puts the database in Table"), columnRefs: walked},
	"QualifiedRef.Table":                both(walked),
	"QualifiedTableFunctionName.Alias":  both(ignored("an alias; Relations reports it")),
	"QualifiedTableFunctionName.Args":   both(walked),
	"QualifiedTableFunctionName.Name":   {deepTables: walked, columnRefs: ignored("a function name, or a virtual table's")},
	"QualifiedTableFunctionName.Schema": {deepTables: walked, columnRefs: ignored("a database name")},
	"QualifiedTableName.Alias":          both(ignored("an alias; Relations reports it")),
	"QualifiedTableName.Index":          both(ignored("an index name")),
	"QualifiedTableName.Name":           {deepTables: walked, columnRefs: ignored("a table name")},
	"QualifiedTableName.Schema":         {deepTables: walked, columnRefs: ignored("a database name")},
	"Raise.Error":                       both(ignored("a string literal")),
	"Range.X":                           both(walked),
	"Range.Y":                           both(walked),
	"ResultColumn.Alias":                both(ignored("declares an output name")),
	"ResultColumn.Expr":                 both(walked),
	"ReturningClause.Columns":           both(walked),
	"SelectExpr.SelectStatement":        both(walked),
	"SelectStatement.Columns":           both(walked),
	"SelectStatement.Compound":          both(walked),
	"SelectStatement.GroupByExprs":      both(walked),
	"SelectStatement.HavingExpr":        both(walked),
	"SelectStatement.LimitExpr":         both(walked),
	"SelectStatement.OffsetExpr":        both(walked),
	"SelectStatement.OrderingTerms":     both(walked),
	"SelectStatement.Source":            both(walked),
	"SelectStatement.ValueLists":        both(walked),
	"SelectStatement.WhereExpr":         both(walked),
	"SelectStatement.Windows":           both(walked),
	"SelectStatement.WithClause":        both(walked),
	"Type.Name":                         both(ignored("a type name")),
	"Type.Precision":                    both(ignored("a number")),
	"Type.Scale":                        both(ignored("a number")),
	"UnaryExpr.X":                       both(walked),
	"UpdateStatement.Assignments":       both(walked),
	"UpdateStatement.ReturningClause":   both(walked),
	"UpdateStatement.Source":            both(walked),
	"UpdateStatement.Table":             {deepTables: walked, columnRefs: ignored("a table name")},
	"UpdateStatement.WhereExpr":         both(walked),
	"UpdateStatement.WithClause":        both(walked),
	"UpsertClause.Assignments":          both(walked),
	"UpsertClause.Columns": {deepTables: refused("INSERT INTO g (id) VALUES (1) ON CONFLICT (id, g.secret) DO NOTHING",
		"ON CONFLICT clause does not match any PRIMARY KEY or UNIQUE constraint",
		"a conflict target must equal an index of the target table, and an index cannot contain a subquery"), columnRefs: ignored("names the INSERT target's own index columns; an INSERT has no optional join a guard could cover")},
	"UpsertClause.UpdateWhereExpr":   both(walked),
	"UpsertClause.WhereExpr":         both(walked),
	"UsingConstraint.Columns":        {deepTables: ignored("names columns of the joined relations"), columnRefs: gap("join columns are column references, but ColumnRefs does not report them: R3 cannot see `JOIN c USING (k)` bind k to an optional join")},
	"Window.Definition":              both(walked),
	"Window.Name":                    both(ignored("declares a window name")),
	"WindowDefinition.Base":          both(ignored("a window name; its definition is SelectStatement.Windows")),
	"WindowDefinition.Frame":         both(walked),
	"WindowDefinition.OrderingTerms": both(walked),
	"WindowDefinition.Partitions":    both(walked),
	"WithClause.CTEs":                both(walked),
}

// tableNamePositions complete colRefPositions for tableWalker: the
// positions that name a table (or its database) without a subquery. Each
// reads `tenants` exactly once.
var tableNamePositions = []string{
	"SELECT 1 FROM tenants",
	"SELECT 1 FROM main.tenants",
	"SELECT 1 FROM (g JOIN tenants ON 1)",
	"SELECT 1 FROM g WHERE g.id IN tenants",
	"SELECT 1 FROM g WHERE g.id IN main.tenants",
	"SELECT 1 FROM g WHERE g.id IN tenants()",
	"SELECT 1 FROM g WHERE g.id IN main.tenants()",
	"SELECT 1 FROM g WHERE g.id IN main.tenants('x')",
	"SELECT 1 FROM tenants('x')",
	"SELECT 1 FROM main.tenants('x')",
	"INSERT INTO tenants (id) VALUES (1)",
	"INSERT INTO main.tenants (id) VALUES (1)",
	"UPDATE tenants SET id = 1",
	"DELETE FROM tenants",
}

// qualifiedColumnPosition completes colRefPositions for refWalker: a
// column reference with a database name, reported at that name.
const qualifiedColumnPosition = "SELECT main.g.secret FROM main.g"

// planted replaces the column sentinel of colRefPositions with a subquery
// that reads the table sentinel.
func planted(sql string) string {
	return strings.Replace(sql, "g.secret", "(SELECT s FROM tenants)", 1)
}

func parseTracked(t *testing.T, sql string) *tree {
	t.Helper()
	if strings.IndexFunc(sql, func(r rune) bool { return r >= 0x80 }) >= 0 {
		t.Fatalf("%q: position cases are ASCII, so that a byte offset is rqlite's rune offset", sql)
	}
	return parse(t, sql).(*tree)
}

// fieldsTo returns the "Type.Field" steps from the statement down to the
// identifier at offset off. It reads the AST by reflection, independently
// of the walkers under test. Identifiers beside it in the same node are
// included when parts names them: a name's qualifier is reported together
// with the name.
func fieldsTo(stmt rsql.Statement, off int, parts []string) map[string]bool {
	identType := reflect.TypeFor[*rsql.Ident]()
	out := map[string]bool{}
	var visit func(v reflect.Value, path []string)
	visit = func(v reflect.Value, path []string) {
		switch v.Kind() {
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				visit(v.Elem(), path)
			}
		case reflect.Slice:
			for i := range v.Len() {
				visit(v.Index(i), path)
			}
		case reflect.Struct:
			var named []string
			found := false
			for sf, f := range v.Fields() {
				step := v.Type().Name() + "." + sf.Name
				if f.Type() != identType {
					visit(f, append(slices.Clip(path), step))
					continue
				}
				if f.IsNil() {
					continue
				}
				id := f.Interface().(*rsql.Ident)
				if id.NamePos.Offset == off {
					found = true
					named = append(named, step)
				} else if slices.Contains(parts, id.Name) {
					named = append(named, step)
				}
			}
			// A bare identifier used as an expression sits behind an
			// interface or in a slice, so it is reached as a struct.
			if id, ok := v.Interface().(rsql.Ident); ok && id.NamePos.Offset == off {
				found = true
			}
			if found {
				for _, step := range append(slices.Clip(path), named...) {
					out[step] = true
				}
			}
		}
	}
	visit(reflect.ValueOf(stmt), nil)
	return out
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func reachableTypes(t *testing.T) (map[string]dialecttest.ASTType, []string) {
	t.Helper()
	all := dialecttest.ASTTypes(t, rqlitePackage, "Node")
	return all, dialecttest.Reachable(t, all, walkedStatements, nil)
}

func TestASTRegistry_EveryFieldIsRegistered(t *testing.T) {
	all, reachable := reachableTypes(t)
	var found []string
	for _, name := range reachable {
		for _, f := range all[name].ChildFields {
			found = append(found, name+"."+f.Name)
		}
	}
	dialecttest.CheckRegistry(t, "node-holding field", found, astFieldRules)
}

func TestASTRegistry_WalkersReachEveryField(t *testing.T) {
	deep, refs := map[string]bool{}, map[string]bool{}

	tableCases := slices.Clone(tableNamePositions)
	for _, tc := range colRefPositions {
		tableCases = append(tableCases, planted(tc.sql))
	}
	for _, sql := range tableCases {
		tr := parseTracked(t, sql)
		sentinel, seen := strings.Index(sql, "tenants"), false
		for _, ref := range tr.DeepTables() {
			var parts []string
			if ref.Schema != "" {
				parts = []string{ref.Schema}
			}
			maps.Copy(deep, fieldsTo(tr.first(), ref.Loc, parts))
			seen = seen || ref.Name == "tenants" && ref.Loc == sentinel
		}
		if !seen {
			t.Errorf("DeepTables does not report tenants in %q, reached through %v",
				sql, sortedKeys(fieldsTo(tr.first(), sentinel, nil)))
		}
	}
	for _, tc := range colRefPositions {
		tr := parseTracked(t, tc.sql)
		sentinel, seen := strings.Index(tc.sql, "g.secret"), false
		for _, ref := range tr.ColumnRefs() {
			maps.Copy(refs, fieldsTo(tr.first(), ref.Loc, ref.Fields))
			seen = seen || ref.Loc == sentinel
		}
		if !seen {
			t.Errorf("ColumnRefs does not report g.secret in %q, reached through %v",
				tc.sql, sortedKeys(fieldsTo(tr.first(), sentinel, nil)))
		}
	}

	qualified := parseTracked(t, qualifiedColumnPosition)
	for _, ref := range qualified.ColumnRefs() {
		maps.Copy(refs, fieldsTo(qualified.first(), ref.Loc, ref.Fields))
	}

	for _, field := range sortedKeys(astFieldRules) {
		rules := astFieldRules[field]
		checkFieldRule(t, "DeepTables", field, rules.deepTables, deep[field])
		checkFieldRule(t, "ColumnRefs", field, rules.columnRefs, refs[field])
	}
}

func checkFieldRule(t *testing.T, walker, field string, rule fieldRule, reported bool) {
	t.Helper()
	switch {
	case rule.status == statusWalked && !reported:
		t.Errorf("%s: %s is registered as walked, but no position case shows a name reported from it", walker, field)
	case rule.status != statusWalked && reported:
		t.Errorf("%s: a name was reported from %s, which is registered as not walked (%s)", walker, field, rule.why)
	case rule.status != statusWalked && rule.why == "":
		t.Errorf("%s: %s is not walked and gives no reason", walker, field)
	}
}

// A refused field is safe only while the engine refuses it. The engine is
// the one the oracle prepares every rendering with.
func TestASTRegistry_EngineRefusesUnwalkedFields(t *testing.T) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec("CREATE TABLE g (id INTEGER PRIMARY KEY, secret INTEGER); CREATE TABLE tenants (s INTEGER)"); err != nil {
		t.Fatal(err)
	}
	check := func(field string, rule fieldRule, sql, sentinel string) {
		if rule.status != statusRefused {
			return
		}
		at := strings.Index(sql, sentinel)
		if !fieldsTo(parseTracked(t, sql).first(), at, nil)[field] {
			t.Errorf("%s: %q does not put %s in the field", field, sql, sentinel)
		}
		stmt, _, err := conn.Prepare(sql)
		if err == nil {
			_ = stmt.Close()
			t.Errorf("%s: the engine accepts %q, so the walkers must cover the field", field, sql)
		} else if !strings.Contains(err.Error(), rule.engineErr) {
			t.Errorf("%s: %q is refused with %q, want %q", field, sql, err, rule.engineErr)
		}
	}
	for _, field := range sortedKeys(astFieldRules) {
		rules := astFieldRules[field]
		check(field, rules.deepTables, planted(rules.deepTables.sql), "tenants")
		check(field, rules.columnRefs, rules.columnRefs.sql, "g.secret")
	}
}

// otherStatements holds one statement of every kind the walkers do not
// accept. They report nothing for these, which is safe only because Kind
// is StmtOther and R1 refuses that before anything reads the walkers.
var otherStatements = map[string]string{
	"AlterTableStatement":         "ALTER TABLE t RENAME TO u",
	"AnalyzeStatement":            "ANALYZE t",
	"AttachStatement":             "ATTACH 'x.db' AS x",
	"BeginStatement":              "BEGIN",
	"CommitStatement":             "COMMIT",
	"CreateIndexStatement":        "CREATE INDEX i ON t (a)",
	"CreateTableStatement":        "CREATE TABLE t (a INTEGER)",
	"CreateTriggerStatement":      "CREATE TRIGGER r AFTER INSERT ON t BEGIN DELETE FROM u; END",
	"CreateViewStatement":         "CREATE VIEW v AS SELECT 1",
	"CreateVirtualTableStatement": "CREATE VIRTUAL TABLE t USING m(a)",
	"DetachStatement":             "DETACH x",
	"DropIndexStatement":          "DROP INDEX i",
	"DropTableStatement":          "DROP TABLE t",
	"DropTriggerStatement":        "DROP TRIGGER r",
	"DropViewStatement":           "DROP VIEW v",
	"ExplainStatement":            "EXPLAIN SELECT 1",
	"PragmaStatement":             "PRAGMA user_version",
	"ReindexStatement":            "REINDEX t",
	"ReleaseStatement":            "RELEASE s",
	"RollbackStatement":           "ROLLBACK",
	"SavepointStatement":          "SAVEPOINT s",
	"VacuumStatement":             "VACUUM",
}

func TestASTRegistry_OtherStatementKinds(t *testing.T) {
	all, _ := reachableTypes(t)
	kinds := slices.DeleteFunc(dialecttest.Implementers(all, "Statement"), func(name string) bool {
		// SelectExpr is an expression that embeds *SelectStatement and so
		// has its methods; the parser never returns it as a statement.
		return name == "SelectExpr" || slices.Contains(walkedStatements, name)
	})
	dialecttest.CheckRegistry(t, "statement kind", kinds, otherStatements)
	for _, name := range sortedKeys(otherStatements) {
		tr := parseTracked(t, otherStatements[name])
		if got := reflect.TypeOf(tr.first()).Elem().Name(); got != name {
			t.Errorf("%q parses as %s, want %s", otherStatements[name], got, name)
		}
		if got := tr.Kind(); got != dialect.StmtOther {
			t.Errorf("%s: Kind = %v, want StmtOther", name, got)
		}
	}
}

// sourceCase is what the FROM readers (collectSource, sourceNames,
// collectDerivedSource) must make of one source kind.
type sourceCase struct {
	from      string
	relations []string // Relations: table name, "" for an opaque source
	scope     []string // names a column inside the select can be qualified with
	derived   int      // DerivedRels count
	never     string   // why the parser never puts the kind in a FROM clause
}

var sourceKinds = map[string]sourceCase{
	"JoinClause":                 {from: "a JOIN b", relations: []string{"a", "b"}, scope: []string{"a", "b"}},
	"ParenSource":                {from: "(SELECT 1) AS d", relations: []string{""}, scope: []string{"d"}, derived: 1},
	"QualifiedTableFunctionName": {from: "json_each('[]') AS j", relations: []string{""}, scope: []string{"j"}},
	"QualifiedTableName":         {from: "a", relations: []string{"a"}, scope: []string{"a"}},
	"SelectExpr":                 {never: "an expression that embeds *SelectStatement and so has its methods"},
	"SelectStatement":            {never: "the parser wraps a FROM subquery in ParenSource"},
}

func TestASTRegistry_SourceKinds(t *testing.T) {
	all, _ := reachableTypes(t)
	dialecttest.CheckRegistry(t, "source kind", dialecttest.Implementers(all, "Source"), sourceKinds)
	for _, name := range sortedKeys(sourceKinds) {
		tc := sourceKinds[name]
		if tc.never != "" {
			continue
		}
		tr := parseTracked(t, "SELECT 1 FROM "+tc.from)
		if got := reflect.TypeOf(tr.sel().Source).Elem().Name(); got != name {
			t.Errorf("FROM %s parses as %s, want %s", tc.from, got, name)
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

// exprKind is one expression kind as exprPos sees it: want is the offset
// of the position within sql, or -1 for a kind without one.
type exprKind struct {
	sql  string
	want int
	why  string // why want is -1, or why the parser never yields the kind
	// inParens: the grammar yields the kind only inside a ParenExpr, which
	// conjunct flattening looks through.
	inParens bool
}

const refusedByR1 = "R1 counts no conjunct at -1 and refuses the construct (SQLETCH102)"

var exprKinds = map[string]exprKind{
	"BinaryExpr":   {sql: "x = 1"},
	"BindExpr":     {sql: "?"},
	"BlobLit":      {sql: "x'00'"},
	"BoolLit":      {sql: "TRUE"},
	"Call":         {sql: "f(x)"},
	"CaseExpr":     {sql: "CASE WHEN x THEN 1 END"},
	"CastExpr":     {sql: "CAST(x AS TEXT)"},
	"CollateExpr":  {sql: "x COLLATE NOCASE"},
	"Exists":       {sql: "EXISTS (SELECT 1)"},
	"ExprList":     {sql: "(x, 1)", want: -1, why: refusedByR1},
	"Ident":        {sql: "x"},
	"Null":         {sql: "x ISNULL"},
	"NullLit":      {sql: "NULL"},
	"NumberLit":    {sql: "1"},
	"ParenExpr":    {sql: "(x)"},
	"QualifiedRef": {sql: "u.x"},
	"Raise":        {sql: "RAISE(IGNORE)", want: -1, why: "the engine allows RAISE only in a trigger"},
	"Range":        {why: "only the right operand of BETWEEN, never an expression of its own"},
	"SelectExpr":   {sql: "(SELECT 1)", want: -1, why: refusedByR1, inParens: true},
	"StringLit":    {sql: "'x'"},
	"TimestampLit": {sql: "CURRENT_TIMESTAMP"},
	"UnaryExpr":    {sql: "-x"},
}

func TestASTRegistry_ExpressionKindsHavePositions(t *testing.T) {
	all, _ := reachableTypes(t)
	dialecttest.CheckRegistry(t, "expression kind", dialecttest.Implementers(all, "Expr"), exprKinds)
	const prefix = "SELECT 1 FROM u WHERE "
	for _, name := range sortedKeys(exprKinds) {
		tc := exprKinds[name]
		if tc.sql == "" || tc.want < 0 {
			if tc.why == "" {
				t.Errorf("%s has no position and gives no reason", name)
			}
			if tc.sql == "" {
				continue
			}
		}
		where := parseTracked(t, prefix+tc.sql).sel().WhereExpr
		if tc.inParens {
			where = where.(*rsql.ParenExpr).X
		}
		typ := reflect.TypeOf(where)
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Name() != name {
			t.Errorf("%q parses as %s, want %s", tc.sql, typ.Name(), name)
		}
		want := tc.want
		if want >= 0 {
			want += len(prefix)
		}
		if got := exprPos(where); got != want {
			t.Errorf("exprPos(%s %q) = %d, want %d", name, tc.sql, got, want)
		}
	}
}
