package mysql

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

const nativeTestDDL = `
CREATE TABLE users (
    id        BIGINT AUTO_INCREMENT PRIMARY KEY,
    email     VARCHAR(255) NOT NULL,
    org_id    BIGINT,
    mood      ENUM('ok','meh') NOT NULL
);
CREATE TABLE orgs (
    id   BIGINT PRIMARY KEY,
    name VARCHAR(64) NOT NULL
);
CREATE TABLE dupes (
    email VARCHAR(255) NOT NULL
);
CREATE TABLE zones (
    ` + "`right`" + ` BIGINT NOT NULL
);
CREATE TABLE wirey (
    y  YEAR,
    b  BIT(5),
    tt TINYTEXT,
    mb MEDIUMBLOB
);
`

func nativeOracle(t *testing.T) *NativeOracle {
	t.Helper()
	o, err := NewNativeOracle([]cache.SchemaFile{{Path: "s.sql", Content: []byte(nativeTestDDL)}}, "8.4")
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func describe(t *testing.T, sql string) (dialect.Desc, error) {
	t.Helper()
	return nativeOracle(t).Describe(context.Background(), sql)
}

func TestNativeDescribeDirectColumns(t *testing.T) {
	desc, err := describe(t, `SELECT u.id, u.email AS mail, org_id FROM users AS u WHERE u.id = ? LIMIT ?`)
	if err != nil {
		t.Fatal(err)
	}
	if len(desc.Params) != 2 {
		t.Fatalf("want 2 zero param slots, got %d", len(desc.Params))
	}
	for _, p := range desc.Params {
		if p.OID != 0 || p.Name != "" {
			t.Fatalf("param slots must stay zero (annotation-filled downstream): %+v", p)
		}
	}
	want := []dialect.ColumnDesc{
		{Name: "id", Type: dialect.TypeRef{OID: typeLonglong, Name: "bigint"}, SrcRel: 3, SrcAtt: 1},
		{Name: "mail", Type: dialect.TypeRef{OID: typeVarString, Name: "varchar"}, SrcRel: 3, SrcAtt: 2},
		{Name: "org_id", Type: dialect.TypeRef{OID: typeLonglong, Name: "bigint"}, SrcRel: 3, SrcAtt: 3},
	}
	if len(desc.Columns) != len(want) {
		t.Fatalf("want %d columns, got %+v", len(want), desc.Columns)
	}
	for i, w := range want {
		if desc.Columns[i] != w {
			t.Errorf("column %d: got %+v, want %+v", i, desc.Columns[i], w)
		}
	}
}

func TestNativeDescribeStarExpansion(t *testing.T) {
	desc, err := describe(t, `SELECT o.*, u.id FROM users AS u JOIN orgs AS o ON o.id = u.org_id`)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(desc.Columns))
	for _, c := range desc.Columns {
		names = append(names, c.Name)
	}
	if got := strings.Join(names, ","); got != "id,name,id" {
		t.Fatalf("star must expand in catalog att order: %s", got)
	}
	if desc.Columns[0].SrcRel != desc.Columns[1].SrcRel {
		t.Fatal("o.* columns must share the orgs source relation")
	}
}

// TestNativeDescribeWireNormalization pins the protocol quirks the
// differential gate discovered: TEXT/BLOB flavors collapse to the
// BLOB wire code, and YEAR/BIT carry the UNSIGNED flag.
func TestNativeDescribeWireNormalization(t *testing.T) {
	desc, err := describe(t, "SELECT w.y, w.b, w.tt, w.mb FROM wirey AS w")
	if err != nil {
		t.Fatal(err)
	}
	want := []dialect.TypeRef{
		{OID: typeYear | FlagUnsigned, Name: "year unsigned"},
		{OID: typeBit | FlagUnsigned, Name: "bit unsigned"},
		{OID: typeBlob, Name: "text"},
		{OID: typeBlob | FlagBinary, Name: "blob"},
	}
	for i, w := range want {
		if desc.Columns[i].Type != w {
			t.Errorf("column %d: got %+v, want %+v", i, desc.Columns[i].Type, w)
		}
	}
}

func TestNativeDescribeExpressionColumns(t *testing.T) {
	// Hinted and aliased: accepted, type from the annotation.
	sql := "-- @column total: bigint\nSELECT count(*) AS total FROM users"
	desc, err := describe(t, sql)
	if err != nil {
		t.Fatal(err)
	}
	if len(desc.Columns) != 1 || desc.Columns[0] != (dialect.ColumnDesc{
		Name: "total", Type: dialect.TypeRef{OID: typeLonglong, Name: "bigint"},
	}) {
		t.Fatalf("hinted expression column: %+v", desc.Columns)
	}
}

func TestNativeDescribeDML(t *testing.T) {
	for _, sql := range []string{
		"INSERT INTO users (email, org_id) VALUES (?, ?)",
		"INSERT INTO users SET email = ?",
		"INSERT INTO users (email) VALUES (?) ON DUPLICATE KEY UPDATE email = ?",
		"UPDATE users AS u SET u.email = ? WHERE u.id = ?",
		"DELETE FROM users WHERE id = ?",
	} {
		desc, err := describe(t, sql)
		if err != nil {
			t.Errorf("%s: %v", sql, err)
			continue
		}
		if len(desc.Columns) != 0 {
			t.Errorf("%s: DML must describe no columns", sql)
		}
	}
}

func TestNativeDescribeEngineParityRejections(t *testing.T) {
	// These are rejections the real engine would also make: they must
	// surface as OracleError (SQLETCH202-class), not as refusals.
	for _, tt := range []struct{ name, sql, want string }{
		{"unknown table", "SELECT id FROM missing", "doesn't exist"},
		{"unknown column", "SELECT nope FROM users", "unknown column"},
		{"unknown qualified", "SELECT u.nope FROM users AS u", "unknown column"},
		{"unknown qualifier", "SELECT x.id FROM users AS u", "unknown table"},
		{"table name hidden by alias", "SELECT users.id FROM users AS u", "unknown table"},
		{"ambiguous", "SELECT email FROM users, dupes", "ambiguous"},
		{"where unknown", "SELECT u.id FROM users AS u WHERE ghost = ?", "unknown column"},
		{"insert arity", "INSERT INTO users (email, org_id) VALUES (?)", "doesn't match"},
		{"insert unknown col", "INSERT INTO users (ghost) VALUES (?)", "unknown column"},
		{"unparsable", "SELECT FROM WHERE", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var oe *dialect.OracleError
			if !errors.As(err, &oe) {
				t.Fatalf("want *dialect.OracleError, got %T: %v", err, err)
			}
			if !strings.Contains(oe.Msg, tt.want) {
				t.Errorf("message %q should mention %q", oe.Msg, tt.want)
			}
		})
	}
}

func TestNativeDescribeSubsetRefusals(t *testing.T) {
	// These are deliberate subset exclusions: they must surface as
	// NativeUnsupportedError (SQLETCH214), never as engine errors and
	// never as guesses.
	for _, tt := range []struct{ name, sql, want string }{
		{"derived table", "SELECT x.id FROM (SELECT id FROM users) AS x", "derived table"},
		{"scalar subquery", "SELECT (SELECT max(id) FROM users) AS m FROM users", "subquery"},
		{"exists subquery", "SELECT u.id FROM users AS u WHERE EXISTS (SELECT 1 FROM orgs)", "EXISTS"},
		{"in subquery", "SELECT u.id FROM users AS u WHERE u.org_id IN (SELECT id FROM orgs)", "subquery"},
		{"unaliased expression", "SELECT count(*) FROM users", "AS alias"},
		{"unhinted expression", "SELECT count(*) AS total FROM users", "@column"},
		{"enum projection", "SELECT mood FROM users", "ENUM/SET"},
		{"enum via star", "SELECT * FROM users", "ENUM/SET"},
		{"other statement", "SHOW TABLES", "SELECT/INSERT/UPDATE/DELETE"},
		{"insert select", "INSERT INTO users (email) SELECT name FROM orgs", "INSERT ... SELECT"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError, got %T: %v", err, err)
			}
			if !strings.Contains(ne.Error()+ne.Construct+ne.Hint, tt.want) {
				t.Errorf("refusal %q/%q should mention %q", ne.Construct, ne.Hint, tt.want)
			}
		})
	}
}

// The parser exchanges the operands of a parenthesized RIGHT JOIN that starts
// the right side of a longer join. A star lists the columns in the written
// order all the same, as the server does (TestNativeDifferential).
func TestNativeDescribeStarOverTurnedRightJoin(t *testing.T) {
	for _, tc := range []struct{ from, want string }{
		{"wirey CROSS JOIN (orgs RIGHT JOIN dupes ON 1 = 1) LEFT JOIN orgs AS o ON 1 = 1", "y b tt mb id name email id name"},
		{"dupes AS d CROSS JOIN ((orgs right/**/JOIN dupes ON 1 = 1)) LEFT JOIN orgs AS o ON 1 = 1", "email id name email id name"},
		{"dupes AS d CROSS JOIN (orgs RIGHT OUTER JOIN dupes ON 1 = 1) RIGHT JOIN zones AS o ON 1 = 1", "email id name email right"},
		// RIGHT as a function and as a column is no join.
		{"dupes AS d CROSS JOIN (orgs RIGHT JOIN dupes ON RIGHT('ab', 1) = 'b') LEFT JOIN zones ON zones.right = 1", "email id name email right"},
		{"dupes AS d CROSS JOIN (orgs LEFT JOIN dupes ON RIGHT('ab', 1) = 'b') LEFT JOIN orgs AS o ON 1 = 1", "email id name email id name"},
		{"dupes AS d CROSS JOIN (orgs RIGHT JOIN dupes ON 1 = 1)", "email id name email"},
		{"(orgs RIGHT JOIN dupes ON 1 = 1) LEFT JOIN orgs AS o ON 1 = 1", "id name email id name"},
	} {
		desc, err := describe(t, "SELECT * FROM "+tc.from)
		if err != nil {
			t.Errorf("%s: %v", tc.from, err)
			continue
		}
		var got []string
		for _, c := range desc.Columns {
			got = append(got, c.Name)
		}
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s: columns %q, want %q", tc.from, g, tc.want)
		}
	}
}

func TestNativeDescribeRefusesWithClause(t *testing.T) {
	// A WITH (CTE) clause is outside the native subset. It must be
	// REFUSED as a NativeUnsupportedError (SQLETCH214), never silently
	// ignored: the describers used to skip s.With entirely, so a query
	// whose CTE the main statement does not reference (or whose CTE body
	// is broken) verified offline and then failed at execution on a
	// real server — exactly what fail-closed refusal exists to prevent.
	for _, tt := range []struct{ name, sql string }{
		// Unused CTE: the pre-fix sail-through — the main query is
		// wholly valid, so describe returned a clean Desc (err=nil).
		{"select unused cte", "WITH x AS (SELECT id FROM users) SELECT o.id FROM orgs o"},
		// CTE body references a nonexistent table/column: pre-fix this
		// was neither validated nor refused when unreferenced.
		{"select unused broken cte", "WITH x AS (SELECT bogus FROM nonexistent) SELECT o.id FROM orgs o"},
		// Referenced CTE: pre-fix failed with the wrong message
		// ("table x doesn't exist"), an OracleError not a 214.
		{"select referenced cte", "WITH x AS (SELECT id FROM users) SELECT x.id FROM x"},
		{"recursive cte", "WITH RECURSIVE x AS (SELECT 1 AS n) SELECT o.id FROM orgs o"},
		{"update with cte", "WITH x AS (SELECT id FROM users) UPDATE orgs SET name = 'a'"},
		{"delete with cte", "WITH x AS (SELECT id FROM users) DELETE FROM orgs"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError for %q, got %T: %v", tt.sql, err, err)
			}
			if !strings.Contains(ne.Error()+ne.Construct+ne.Hint, "WITH") {
				t.Errorf("refusal %q/%q should mention WITH", ne.Construct, ne.Hint)
			}
		})
	}
}

func TestNativeDescribeRefusesSchemaQualifiedFrom(t *testing.T) {
	// The native backend models a SINGLE DDL-built database with no DSN;
	// a cross-database FROM reference (`otherdb.users`) is unmodelable.
	// Pre-fix scopeFrom looked up `r.Table` ignoring `r.Schema`, so
	// `SELECT id FROM otherdb.users` silently resolved to the LOCAL
	// `users` and typed `id` from the wrong table (err=nil). It must be
	// REFUSED as a NativeUnsupportedError (SQLETCH214), matching the
	// existing schema-qualified column/star refusals — never a guess.
	for _, tt := range []struct{ name, sql string }{
		{"schema-qualified from table", "SELECT id FROM otherdb.users"},
		{"schema-qualified from with alias", "SELECT u.id FROM otherdb.users u"},
		{"schema-qualified comma join", "SELECT o.id FROM orgs o, otherdb.users u"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError for %q, got %T: %v", tt.sql, err, err)
			}
			if !strings.Contains(ne.Error()+ne.Construct+ne.Hint, "schema-qualified") {
				t.Errorf("refusal %q/%q should mention schema-qualified", ne.Construct, ne.Hint)
			}
		})
	}
}

func TestNativeDescribeRefusesNamedWindow(t *testing.T) {
	// A statement-level named WINDOW clause is the same sail-through
	// class as WITH: its body lives only in SelectStmt.WindowSpecs, so a
	// broken or unused named window used to pass describe with err=nil.
	// It must be REFUSED (SQLETCH214). An inline OVER(...) in the select
	// list is walked normally and stays out of this refusal.
	for _, tt := range []struct{ name, sql string }{
		// Unused named window whose body references a ghost column:
		// pre-fix this returned a clean Desc.
		{"unused named window", "SELECT o.id FROM orgs o WINDOW w AS (ORDER BY ghost)"},
		{"named window referenced by name", "SELECT COUNT(*) OVER w AS c FROM orgs o WINDOW w AS (ORDER BY o.id)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError for %q, got %T: %v", tt.sql, err, err)
			}
			if !strings.Contains(ne.Error()+ne.Construct+ne.Hint, "WINDOW") {
				t.Errorf("refusal %q/%q should mention WINDOW", ne.Construct, ne.Hint)
			}
		})
	}
}

func TestNativeDescribeInertInSubquery(t *testing.T) {
	// The dialect's own arity-0 @in emission must pass: it is pinned
	// skeleton text (dialect.InEmptySQL), not an authored subquery.
	sql := "SELECT u.id FROM users AS u WHERE u.email IN (SELECT NULL FROM DUAL WHERE FALSE)"
	if _, err := describe(t, sql); err != nil {
		t.Fatalf("arity-0 @in emission must be accepted: %v", err)
	}
	// It must be recognized verbatim from dialect.InEmptySQL, so a drift
	// between the matcher and the emission cannot pass silently.
	sql = "SELECT u.id FROM users AS u WHERE u.email " + (Profile{}).InEmptySQL()
	if _, err := describe(t, sql); err != nil {
		t.Fatalf("dialect.InEmptySQL emission must be accepted: %v", err)
	}
}

// TestNativeDescribeMultiColumnSubqueryRefused is the fail-closed
// regression: a multi-column constant subquery is ER_OPERAND_COLUMNS
// (1241) at PREPARE on a real server, so the native oracle must refuse
// it (SQLETCH214) rather than statically bless a shape the engine
// rejects. Before the fix inertSubquery accepted these (err=nil).
func TestNativeDescribeMultiColumnSubqueryRefused(t *testing.T) {
	for _, tt := range []struct{ name, sql string }{
		{"in list", "SELECT id FROM users WHERE id IN (SELECT 1, 2)"},
		{"equality", "SELECT id FROM users WHERE id = (SELECT 1, 2)"},
		{"projected", "-- @column x: bigint\nSELECT (SELECT 1, 2) AS x FROM users"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError, got %T: %v", err, err)
			}
			if !strings.Contains(ne.Error()+ne.Construct+ne.Hint, "subquery") {
				t.Errorf("refusal %q/%q should mention subquery", ne.Construct, ne.Hint)
			}
		})
	}
}

// TestNativeDescribeUserConstSubqueryRefused pins the doc-15-faithful
// choice: only the backend's own arity-0 emission is inert. Even a
// single-column user constant subquery — server-acceptable, but not
// something the v1 subset types — is refused, never silently skipped.
func TestNativeDescribeUserConstSubqueryRefused(t *testing.T) {
	for _, tt := range []struct{ name, sql string }{
		{"single-column const in", "SELECT id FROM users WHERE id IN (SELECT 1)"},
		{"single-column const eq", "SELECT id FROM users WHERE id = (SELECT 1)"},
		{"null but where true", "SELECT id FROM users WHERE id IN (SELECT NULL FROM DUAL WHERE TRUE)"},
		{"null but limited", "SELECT id FROM users WHERE id IN (SELECT NULL FROM DUAL WHERE FALSE LIMIT 1)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError, got %T: %v", err, err)
			}
		})
	}
}

// TestNativeDescribeNonInertDualSubqueryRefused pins the fail-closed
// boundary of the inert @in matcher. The pinned TiDB parser parses
// every bare/unquoted `FROM DUAL` spelling to a nil From, so a non-nil
// From carrying a "dual" relation arises only from a REAL table
// reference — backquoted (`dual`) or schema-qualified (somedb.dual) —
// which a real server rejects at PREPARE with ER_NO_SUCH_TABLE.
// Accepting those was fail-open (err=nil for a shape the engine
// refuses); they must be SQLETCH214 refusals. A `?` projection is a
// user bind parameter smuggled into a dead subquery — not the
// emission either, and likewise refused.
func TestNativeDescribeNonInertDualSubqueryRefused(t *testing.T) {
	for _, tt := range []struct{ name, sql string }{
		{"schema-qualified dual", "SELECT id FROM users WHERE id IN (SELECT NULL FROM somedb.dual WHERE FALSE)"},
		{"backquoted dual", "SELECT id FROM users WHERE id IN (SELECT NULL FROM `dual` WHERE FALSE)"},
		{"param marker projection", "SELECT id FROM users WHERE id IN (SELECT ? FROM DUAL WHERE FALSE)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError (SQLETCH214), got %T: %v", err, err)
			}
			if !strings.Contains(ne.Error()+ne.Construct+ne.Hint, "subquery") {
				t.Errorf("refusal %q/%q should mention subquery", ne.Construct, ne.Hint)
			}
		})
	}
}

// TestNativeDescribeFromlessInSubqueryRefused is the M7(a) regression:
// only the dialect's own arity-0 @in emission (dialect.InEmptySQL, which
// carries FROM DUAL) is inert. The pinned TiDB parser drops FROM DUAL to
// a nil From — so a genuinely FROM-less `SELECT NULL WHERE FALSE` parses
// to the SAME nil-From shape yet is REJECTED by a real MySQL 8.0 server
// (ER_NO_TABLES_USED: a SELECT with a WHERE and no FROM). Accepting it
// was fail-open — native passed what the server refuses. It must be a
// SQLETCH214 refusal; the genuine emission must still be accepted.
func TestNativeDescribeFromlessInSubqueryRefused(t *testing.T) {
	fromless := []struct{ name, sql string }{
		{"fromless null where false", "SELECT id FROM users WHERE id IN (SELECT NULL WHERE FALSE)"},
		{"fromless null where true", "SELECT id FROM users WHERE id IN (SELECT NULL WHERE TRUE)"},
	}
	for _, tt := range fromless {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError (SQLETCH214), got %T: %v", err, err)
			}
			if !strings.Contains(ne.Error()+ne.Construct+ne.Hint, "subquery") {
				t.Errorf("refusal %q/%q should mention subquery", ne.Construct, ne.Hint)
			}
		})
	}
	// The genuine arity-0 @in emission (with FROM DUAL) must still pass.
	sql := "SELECT u.id FROM users AS u WHERE u.email " + (Profile{}).InEmptySQL()
	if _, err := describe(t, sql); err != nil {
		t.Fatalf("dialect.InEmptySQL emission must still be accepted: %v", err)
	}
}

// TestNativeDescribeIntoOutfileRefused is the M7(b) regression:
// describeSelect never checked SelectIntoOpt, so `SELECT id FROM t1 INTO
// OUTFILE '…'` described with one result column while a real server's
// COM_STMT_PREPARE reports ZERO result columns (rows go to the file) — a
// divergence. It must be refused (SQLETCH214). A normal SELECT with no
// INTO clause still describes.
func TestNativeDescribeIntoOutfileRefused(t *testing.T) {
	for _, tt := range []struct{ name, sql string }{
		{"into outfile", "SELECT id FROM users INTO OUTFILE '/tmp/x'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError (SQLETCH214), got %T: %v", err, err)
			}
		})
	}
	// Control: a normal SELECT still describes.
	if _, err := describe(t, "SELECT id FROM users"); err != nil {
		t.Fatalf("plain SELECT must still describe: %v", err)
	}
}

func TestNativeDescribeAliasVisibility(t *testing.T) {
	// Output aliases are visible to GROUP BY / HAVING / ORDER BY,
	// like MySQL's own resolution.
	sql := "-- @column total: bigint\n" +
		"SELECT org_id AS grp, count(*) AS total FROM users GROUP BY grp HAVING total > ? ORDER BY total DESC"
	if _, err := describe(t, sql); err != nil {
		t.Fatalf("alias resolution in GROUP BY/HAVING/ORDER BY: %v", err)
	}
	// But not in WHERE (the server rejects it there too).
	sql = "-- @column total: bigint\nSELECT count(*) AS total FROM users WHERE total > ?"
	var oe *dialect.OracleError
	if _, err := describe(t, sql); !errors.As(err, &oe) {
		t.Fatalf("aliases must not resolve in WHERE, got %v", err)
	}
}

func TestNativeDescribeQuestionCountsIgnoreStringsAndComments(t *testing.T) {
	desc, err := describe(t, "SELECT u.id FROM users AS u WHERE u.email = '?' -- ? in comment\n  AND u.id = ?")
	if err != nil {
		t.Fatal(err)
	}
	if len(desc.Params) != 1 {
		t.Fatalf("placeholders in strings/comments must not count: got %d", len(desc.Params))
	}
}

func TestCountPlaceholdersFailsClosedOnExecutableComment(t *testing.T) {
	// PR #84 Fix C makes the lexer refuse `/*! … */` (the server strips the
	// markers and executes the content, so a placeholder inside it is
	// invisible to sqletch). countPlaceholders must PROPAGATE that lex
	// error, never return the partial count accumulated before it — a
	// short count would size fewer param slots than the server binds.
	sql := "SELECT id FROM users WHERE a = ? AND b = /*! ? */ 1"
	n, err := countPlaceholders(sql)
	if err == nil {
		t.Fatalf("countPlaceholders swallowed the executable-comment lex error and returned a partial count %d; want an error", n)
	}
	var le *dialect.LexError
	if !errors.As(err, &le) {
		t.Fatalf("countPlaceholders error = %T (%v), want *dialect.LexError", err, err)
	}
	if !strings.Contains(le.Msg, "executable comment") {
		t.Errorf("lex error should mention the executable comment, got %q", le.Msg)
	}
}

func TestNativeDescribeFailsClosedOnExecutableComment(t *testing.T) {
	// Defense-in-depth sibling of the countPlaceholders backstop: a `/*! …
	// */` that somehow reaches the oracle (parseSQL strips it and describes
	// fine) must make Describe REFUSE, not silently emit too few param
	// slots. Here the server binds two '?', but only one is lexer-visible.
	sql := "SELECT u.id FROM users AS u WHERE u.id = ? /*! AND u.org_id = ? */"
	_, err := describe(t, sql)
	if err == nil {
		t.Fatal("Describe must fail closed on an executable comment, got nil error")
	}
	var ue *dialect.NativeUnsupportedError
	if !errors.As(err, &ue) {
		t.Fatalf("Describe error = %T (%v), want *dialect.NativeUnsupportedError", err, err)
	}
	if !strings.Contains(ue.Construct, "executable comment") {
		t.Errorf("refusal should name the executable comment, got %q", ue.Construct)
	}
}

func TestNativeDescribeJoinOnConditionsResolve(t *testing.T) {
	// H1: scopeFrom flattens the FROM tree but drops the join
	// conditions, so a JOIN ON referencing a nonexistent column used to
	// describe with err=nil while the server rejects it
	// (ER_BAD_FIELD_ERROR). The ON expression must resolve against the
	// scope. This covers SELECT, UPDATE, and (multi-table) DELETE FROM
	// trees.
	for _, tt := range []struct{ name, sql, want string }{
		{"select on lhs ghost",
			"SELECT o.id FROM orgs o JOIN users u ON o.ghost = u.org_id", "unknown column"},
		{"select on rhs ghost",
			"SELECT o.id FROM orgs o JOIN users u ON o.id = u.ghost", "unknown column"},
		{"select on unknown qualifier",
			"SELECT o.id FROM orgs o JOIN users u ON x.id = u.org_id", "unknown table"},
		{"update multi-table on ghost",
			"UPDATE orgs o JOIN users u ON o.ghost = u.org_id SET o.name = ?", "unknown column"},
		{"delete multi-table on ghost",
			"DELETE o FROM orgs o JOIN users u ON o.id = u.ghost", "unknown column"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var oe *dialect.OracleError
			if !errors.As(err, &oe) {
				t.Fatalf("want *dialect.OracleError, got %T: %v", err, err)
			}
			if !strings.Contains(oe.Msg, tt.want) {
				t.Errorf("message %q should mention %q", oe.Msg, tt.want)
			}
		})
	}
}

func TestNativeDescribeJoinOnConditionsValid(t *testing.T) {
	// The valid counterpart must still pass unchanged (byte-identity):
	// a well-formed ON condition resolves.
	for _, sql := range []string{
		"SELECT o.id FROM orgs o JOIN users u ON o.id = u.org_id",
		"UPDATE orgs o JOIN users u ON o.id = u.org_id SET o.name = ?",
		"DELETE o FROM orgs o JOIN users u ON o.id = u.org_id",
	} {
		if _, err := describe(t, sql); err != nil {
			t.Errorf("valid ON condition must pass: %s: %v", sql, err)
		}
	}
}

func TestNativeDescribeRefusesNaturalAndUsingJoins(t *testing.T) {
	// H2: MySQL COALESCEs the common columns of a NATURAL/USING join
	// into a single output column (appearing once, from the first
	// table). The native star expander concatenates all columns of all
	// tables, so `SELECT * FROM t1 JOIN t2 USING (id)` produced a wrong
	// struct shape (a duplicated `id`) and broke byte-identity with the
	// server backend. Refuse these joins (SQLETCH214) rather than guess.
	for _, tt := range []struct{ name, sql string }{
		{"star using", "SELECT * FROM orgs o JOIN users u USING (id)"},
		{"star natural", "SELECT * FROM orgs o NATURAL JOIN users u"},
		{"projected using", "SELECT o.id FROM orgs o JOIN users u USING (id)"},
		{"projected natural", "SELECT o.name FROM orgs o NATURAL JOIN users u"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var ne *dialect.NativeUnsupportedError
			if !errors.As(err, &ne) {
				t.Fatalf("want *dialect.NativeUnsupportedError, got %T: %v", err, err)
			}
			if !strings.Contains(ne.Error()+ne.Construct+ne.Hint, "USING") {
				t.Errorf("refusal %q/%q should mention NATURAL/USING", ne.Construct, ne.Hint)
			}
		})
	}
}

func TestNativeDescribeRejectsDuplicateEffectiveNames(t *testing.T) {
	// H3: two FROM items sharing an effective qualifier (alias-else-
	// table) leave a qualified reference without a single referent.
	// MySQL rejects the statement outright (ER_NONUNIQ_TABLE); scopeFrom
	// used to accept it. Comparison is case-insensitive.
	for _, tt := range []struct{ name, sql string }{
		{"same table twice", "SELECT id FROM orgs, orgs"},
		{"duplicate alias", "SELECT a.name FROM orgs AS a, users AS a"},
		{"duplicate alias case-insensitive", "SELECT id FROM orgs AS a, users AS A"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := describe(t, tt.sql)
			var oe *dialect.OracleError
			if !errors.As(err, &oe) {
				t.Fatalf("want *dialect.OracleError, got %T: %v", err, err)
			}
			if !strings.Contains(oe.Msg, "not unique") {
				t.Errorf("message %q should mention %q", oe.Msg, "not unique")
			}
		})
	}
}

func TestNativeDescribeMultiTableDeleteTargets(t *testing.T) {
	// H4: a multi-table DELETE names its delete targets in s.Tables,
	// which describeDelete used to ignore — `DELETE ghost FROM ...`
	// described with err=nil while the server rejects the unknown
	// target. Each target must reference a FROM table or alias.
	t.Run("unknown target", func(t *testing.T) {
		_, err := describe(t, "DELETE ghost FROM orgs o JOIN users u ON o.id = u.org_id")
		var oe *dialect.OracleError
		if !errors.As(err, &oe) {
			t.Fatalf("want *dialect.OracleError, got %T: %v", err, err)
		}
		if !strings.Contains(oe.Msg, "MULTI DELETE") {
			t.Errorf("message %q should mention MULTI DELETE", oe.Msg)
		}
	})
	t.Run("valid alias target", func(t *testing.T) {
		if _, err := describe(t, "DELETE o FROM orgs o JOIN users u ON o.id = u.org_id"); err != nil {
			t.Fatalf("valid delete target must pass: %v", err)
		}
	})
}

func TestNativeServerVersionIsThePin(t *testing.T) {
	v, err := nativeOracle(t).ServerVersion(context.Background())
	if err != nil || v != "8.4" {
		t.Fatalf("ServerVersion must return the pin verbatim, got %q, %v", v, err)
	}
}

// The native oracle accepts only what the server runs under EVERY
// lower_case_table_names (identfold.go; server ground truth in
// TestMySQLIdentFoldSemanticsMatchServer). A qualifier matches its
// relation exactly — `U.id` against alias `u` fails on the devdb server
// (lower_case_table_names=0) — while column names compare through the
// server's own identifier fold, not Go's: `EMAIL` is `email`, but a
// column `Ƀ` would not be `ƀ`.
func TestNativeDescribeIdentifierCase(t *testing.T) {
	o, err := NewNativeOracle([]cache.SchemaFile{{Path: "s.sql", Content: []byte(nativeTestDDL +
		"CREATE TABLE fold_t (`Ƀ` INT, `É` INT);\n")}}, "8.4")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tt := range []struct{ name, sql string }{
		{"alias qualifier case mismatch", "SELECT U.id FROM users AS u"},
		{"table qualifier case mismatch", "SELECT USERS.id FROM users"},
		{"star qualifier case mismatch", "SELECT U.* FROM users AS u"},
		{"column merged only by Go's fold", "SELECT ƀ FROM fold_t"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if desc, err := o.Describe(ctx, tt.sql); err == nil {
				t.Fatalf("described %q although the devdb server refuses it: %+v", tt.sql, desc.Columns)
			}
		})
	}
	for _, sql := range []string{
		"SELECT u.EMAIL FROM users AS u",
		"SELECT u.id FROM users AS u ORDER BY u.ID",
		"SELECT u.email AS Mail FROM users AS u ORDER BY mail",
		"SELECT é, Ƀ FROM fold_t",
	} {
		if _, err := o.Describe(ctx, sql); err != nil {
			t.Errorf("%q: %v", sql, err)
		}
	}
}

// nativeCalls are statements whose function calls the server judges at
// prepare. accepted says with what answer; TestNativeCallsMatchServer
// asks the server for the same one.
var nativeCalls = []struct {
	sql      string
	accepted bool
	want     string // in the refusal
}{
	{"SELECT id FROM users WHERE nosuchfn() = 1", false, `"nosuchfn"`},
	{"SELECT id FROM users WHERE `nosuchfn`(id) = 1", false, `"nosuchfn"`},
	{"SELECT id FROM users WHERE LİNESTRING(id) = 1", false, "LİNESTRING"},
	{"SELECT id FROM users WHERE otherdb.lower(email) = 'x'", false, `"otherdb.lower"`},
	{"SELECT id FROM users WHERE lower() = 'x'", false, "parameter count"},
	{"SELECT id FROM users WHERE LOWER(email, email) = 'x'", false, "parameter count"},
	{"SELECT id FROM users WHERE left(email) = 'x'", false, "parameter count"},
	{"SELECT id FROM users WHERE json_object('a') IS NULL", false, "parameter count"},
	{"SELECT id FROM users WHERE json_object(" + strings.Repeat("'a', ", 18) + "'a') IS NULL", false, "parameter count"},
	{"SELECT id FROM users WHERE insert(email) = 'x'", false, "parameter count"},
	{"SELECT id FROM users WHERE insert_func(email, 1, 2, 'x') = 'x'", false, `"insert_func"`},
	{"SELECT id FROM users WHERE json_memberof(id, '[1]') = 1", false, `"json_memberof"`},
	{"SELECT id FROM users WHERE `now`() IS NOT NULL", false, `"now"`},
	{"SELECT id FROM users WHERE now () IS NOT NULL", false, ""},
	{"SELECT id FROM users WHERE now/**/() IS NOT NULL", false, ""},
	{"SELECT id FROM users WHERE `left`(email, 1) = 'x'", false, `"left"`},
	{"SELECT id FROM users WHERE `char`(65) = 'x'", false, `"char"`},
	{"SELECT id FROM users WHERE `convert`(email) = 'x'", false, `"convert"`},
	{"SELECT id FROM users GROUP BY id HAVING count (id) > 1", false, `"count"`},
	{"SELECT id FROM users GROUP BY id HAVING `count`(id) > 1", false, `"count"`},
	{"SELECT id FROM users GROUP BY id HAVING count(st_collect(point(id, id))) > 0", false, "group function"},
	{"SELECT id FROM users GROUP BY id HAVING st_collect(point(count(*), 1)) IS NULL", false, "group function"},
	{"SELECT id FROM users GROUP BY id HAVING json_arrayagg (id) IS NULL", false, `"json_arrayagg"`},
	{"SELECT id FROM users GROUP BY id HAVING json_objectagg/* c */(id, id) IS NULL", false, `"json_objectagg"`},
	{"SELECT id FROM users ORDER BY group_concat(id) OVER ()", false, ""},
	{"SELECT id FROM users ORDER BY sum(DISTINCT id) OVER ()", false, ""},
	{"SELECT id FROM users ORDER BY avg(DISTINCT id) OVER ()", false, ""},
	{"SELECT id FROM users GROUP BY id ORDER BY sum(row_number() OVER ())", false, "window function"},
	{"SELECT id FROM users ORDER BY lag(row_number() OVER ()) OVER ()", false, "window function"},
	{"SELECT id FROM users ORDER BY sum(1 + max(id) OVER ()) OVER ()", false, "window function"},
	{"SELECT id FROM users ORDER BY rank() OVER (ORDER BY row_number() OVER ())", false, "window function"},
	{"SELECT id FROM users GROUP BY id HAVING stddev_pop(DISTINCT id) > 1", false, "DISTINCT"},
	{"SELECT id FROM users GROUP BY id HAVING var_pop(DISTINCT id) > 1", false, "DISTINCT"},
	{"SELECT id FROM users GROUP BY id HAVING bit_or(DISTINCT id) > 1", false, ""},
	{"SELECT id FROM users ORDER BY sum_int(id) OVER ()", false, `"sum_int"`},
	{"SELECT id FROM users ORDER BY json_arrayagg (id) OVER ()", false, `"json_arrayagg"`},
	{"SELECT id FROM users GROUP BY id WITH ROLLUP HAVING grouping(" + strings.Repeat("id, ", 64) + "id) = 1", false, "parameter count"},
	{"SELECT id FROM users GROUP BY id HAVING sum(count(*)) > 1", false, "group function"},
	{"SELECT id FROM users GROUP BY id HAVING sum(1 + lower(max(id))) > 1", false, "group function"},
	{"SELECT id FROM users GROUP BY id HAVING approx_count_distinct(id) > 1", false, `"approx_count_distinct"`},
	{"UPDATE users SET otherdb.users.email = 'x'", false, "schema-qualified"},
	{"INSERT INTO users (otherdb.users.email) VALUES ('x')", false, "schema-qualified"},
	{"INSERT INTO users (email) VALUES ('x') ON DUPLICATE KEY UPDATE otherdb.users.email = 'x'", false, "schema-qualified"},

	{"SELECT id FROM users WHERE json_object(" + strings.Repeat("'a', ", 19) + "'a') IS NULL", true, ""},
	{"SELECT id FROM users WHERE concat(" + strings.Repeat("'a', ", 30) + "'a') = email", true, ""},
	{"SELECT id FROM users WHERE trim(BOTH 'x' FROM email) = 'x' OR trim(LEADING FROM email) = 'x' OR trim('x' FROM email) = 'x'", true, ""},
	{"SELECT id FROM users WHERE adddate('2020-01-01', 1) < now() OR adddate('2020-01-01', INTERVAL 1 DAY) < now(6)", true, ""},
	{"SELECT id FROM users WHERE subdate('2020-01-01', 1) < CURRENT_TIMESTAMP OR '2020-01-01' + INTERVAL 1 DAY < CURRENT_TIMESTAMP(3)", true, ""},
	{"SELECT id FROM users WHERE date_add('2020-01-01', INTERVAL 1 DAY) < sysdate(6) OR date_sub('2020-01-01', INTERVAL 1 DAY) < utc_timestamp(6)", true, ""},
	{"SELECT id FROM users WHERE timestampdiff(DAY, '2020-01-01', now()) > 1 OR timestampadd(DAY, 1, '2020-01-01') < CURRENT_DATE", true, ""},
	{"SELECT id FROM users WHERE extract(YEAR FROM now()) > 1 OR curtime(3) > '00:00' OR CURRENT_TIME > '00:00' OR utc_time > '00:00' OR utc_date > '2020-01-01'", true, ""},
	{"SELECT id FROM users WHERE substring(email FROM 1 FOR 2) = 'x' OR substring(email, 1) = 'x' OR substr(email, 1, 2) = 'x' OR mid(email, 1, 2) = 'x'", true, ""},
	{"SELECT id FROM users WHERE position('x' IN email) = 1 OR convert(email USING utf8mb4) = 'x' OR convert(email, CHAR) = 'x' OR char(65, 66 USING utf8mb4) = 'x' OR char(65) = 'x'", true, ""},
	{"SELECT id FROM users WHERE weight_string(email) = 'x' OR weight_string(email AS CHAR(3)) = 'x' OR get_format(DATE, 'USA') = 'x'", true, ""},
	{"SELECT id FROM users WHERE DATE '2020-01-01' < now() OR TIME '10:00:00' < now() OR TIMESTAMP '2020-01-01 00:00:00' < now() OR {d '2020-01-01'} < now()", true, ""},
	{"SELECT id FROM users WHERE INTERVAL(id, 1, 2, 3) = 1 OR mod(id, 2) = 1 OR if(id, 1, 2) = 1 OR replace(email, 'a', 'b') = 'x' OR insert(email, 1, 2, 'x') = 'x'", true, ""},
	{"SELECT id FROM users WHERE id MEMBER OF ('[1]') OR json_extract('{}', '$.a') = 1 OR json_value('{}', '$.a') = 1 OR user() = 'x' OR CURRENT_USER = 'x' OR database() = 'x'", true, ""},
	{"SELECT id FROM users GROUP BY id HAVING count(DISTINCT id) > 1 AND group_concat(email ORDER BY id SEPARATOR ',') = 'x' AND std(id) > 0 AND var_pop(id) > 0 AND bit_or(id) > 0 AND json_arrayagg(id) IS NULL", true, ""},
	{"SELECT id FROM users GROUP BY id HAVING max(id) > 1 AND min(lower(email)) = 'x' AND lower(max(email)) = 'x'", true, ""},
	{"SELECT id FROM users WHERE `lower`(email) = 'x' OR lower (email) = 'x' OR lower /* c */ (email) = 'x' OR left (email, 1) = 'x' OR char (65) = 'x'", true, ""},
	{"SELECT id FROM users GROUP BY id HAVING st_collect(point(id, id)) IS NULL AND count(id) > 1", true, ""},
	{"SELECT id FROM users GROUP BY id WITH ROLLUP HAVING grouping(" + strings.Repeat("id, ", 63) + "id) = 1", true, ""},
	{"SELECT id FROM users ORDER BY row_number() OVER (), rank () OVER (ORDER BY id), lag(id, 1) OVER (ORDER BY id), ntile(2) OVER (ORDER BY id), nth_value(id, 1) OVER (ORDER BY id)", true, ""},
	{"SELECT id FROM users ORDER BY cume_dist() OVER (), dense_rank() OVER (), percent_rank() OVER (), first_value(id) OVER (), last_value(id) OVER (), lead(id) OVER ()", true, ""},
	{"SELECT id FROM users ORDER BY json_arrayagg(id) OVER (), max(id) OVER (), var_pop(id) OVER (), bit_or(id) OVER (), stddev(id) OVER (), max(DISTINCT id) OVER ()", true, ""},
	{"SELECT id FROM users GROUP BY id HAVING sum(DISTINCT id) > 1 AND avg(DISTINCT id) > 1 AND min(DISTINCT id) > 1 AND max(DISTINCT id) > 1 AND count(DISTINCT id, email) > 1 AND group_concat(DISTINCT email) = 'x'", true, ""},
	{"SELECT id FROM users ORDER BY row_number() OVER () + lower(rank() OVER ())", true, ""},
	{"SELECT id FROM users GROUP BY id ORDER BY rank() OVER (ORDER BY sum(id))", true, ""},
	{"SELECT id FROM users GROUP BY id ORDER BY sum(count(*)) OVER ()", true, ""},
	{"INSERT INTO users (email) VALUES (uuid()) ON DUPLICATE KEY UPDATE email = values(email)", true, ""},
}

func TestNativeDescribeCalls(t *testing.T) {
	for _, tc := range nativeCalls {
		_, err := describe(t, tc.sql)
		if tc.accepted {
			if err != nil {
				t.Errorf("%s: %v, want it accepted", tc.sql, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want a refusal with %s", tc.sql, err, tc.want)
		}
	}
}
