package nullability

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// Catalog fixture: users (id/email NOT NULL, org_id nullable),
// orgs (id/name NOT NULL).
func cat() *cache.Catalog {
	return &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{
		{Schema: "public", Name: "users", OID: 100, Cols: []cache.Column{
			{Name: "id", Att: 1, NotNull: true},
			{Name: "email", Att: 2, NotNull: true},
			{Name: "org_id", Att: 3, NotNull: false},
		}},
		{Schema: "public", Name: "orgs", OID: 200, Cols: []cache.Column{
			{Name: "id", Att: 1, NotNull: true},
			{Name: "name", Att: 2, NotNull: true},
		}},
	}}
}

// analyze compiles a template through scan+render+parse and runs
// Analyze with a fabricated Desc.
func analyze(t *testing.T, src string, desc dialect.Desc, overrides map[string]Verdict) []bool {
	t.Helper()
	f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	return Analyze(postgres.Profile{}, tree, rs[0], desc, cat(), overrides)
}

func col(name string, rel uint32, att int16) dialect.ColumnDesc {
	return dialect.ColumnDesc{Name: name, SrcRel: rel, SrcAtt: att}
}

func TestAnalyze_SkeletonBasics(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, u.email, u.org_id FROM users AS u;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("email", 100, 2), col("org_id", 100, 3),
	}}, nil)
	want := []bool{false, false, true} // NOT NULL, NOT NULL, nullable
	assertNullable(t, got, want)
}

func TestAnalyze_SkeletonLeftJoinNullExtends(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, o.name FROM users AS u LEFT JOIN orgs AS o ON o.id = u.org_id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2),
	}}, nil)
	// orgs.name is catalog-NOT NULL but null-extended by the LEFT JOIN.
	assertNullable(t, got, []bool{false, true})
}

func TestAnalyze_SkeletonRightJoinNullExtendsLeftSide(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, o.name FROM users AS u RIGHT JOIN orgs AS o ON o.id = u.org_id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2),
	}}, nil)
	// RIGHT JOIN null-extends the LEFT operand (users).
	assertNullable(t, got, []bool{true, false})
}

func TestAnalyze_SkeletonInnerJoinKeepsNotNull(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, o.name FROM users AS u JOIN orgs AS o ON o.id = u.org_id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false, false})
}

// Review counterexample F1a: a guarded IS NOT NULL predicate must not
// narrow — org_id stays nullable even though the maximal shape filters
// nulls out.
func TestAnalyze_GuardedPredicateNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, u.org_id FROM users AS u
WHERE TRUE
@if-present(only_org)
  AND u.org_id IS NOT NULL AND u.org_id = :only_org
@endif
;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("org_id", 100, 3),
	}}, nil)
	assertNullable(t, got, []bool{false, true})
}

// Review counterexample F1b: a guarded INNER join over the nullable FK
// must not imply the FK is non-null — the join-off shape returns NULLs.
func TestAnalyze_GuardedInnerJoinNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, u.org_id FROM users AS u
@if-present(org_name)
JOIN orgs AS o ON o.id = u.org_id AND o.name = :org_name
@endif
WHERE TRUE;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("org_id", 100, 3),
	}}, nil)
	assertNullable(t, got, []bool{false, true})
}

func TestAnalyze_ExpressionWhitelist(t *testing.T) {
	src := `-- name: Q :many
SELECT count(*) AS n, now() AS at, upper(u.email) AS e FROM users AS u;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		{Name: "n"}, {Name: "at"}, {Name: "e"},
	}}, nil)
	// count/now are total; upper(...) stays conservatively nullable.
	assertNullable(t, got, []bool{false, false, true})
}

// H2-pg: a schema-qualified user function that merely SHARES a builtin's
// spelling must not inherit the builtin's totality / strict-aggregate
// treatment. `myschema.count(x)` names a user function and can return
// NULL, so its result column stays nullable — only an unqualified call
// or a pg_catalog-qualified one is the real builtin.
func TestAnalyze_QualifiedFunctionNotBuiltin(t *testing.T) {
	// User-schema-qualified: all must stay nullable (no totality proof).
	nullableCases := []string{
		"SELECT myschema.count(u.id) AS n FROM users AS u;",
		"SELECT myschema.now() AS at FROM users AS u;",
		"SELECT myschema.sum(u.id) AS s FROM users AS u GROUP BY u.id;",
	}
	for _, body := range nullableCases {
		src := "-- name: Q :many\n" + body + "\n"
		got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
			{Name: "c0"},
		}}, nil)
		assertNullable(t, got, []bool{true})
	}
	// Unqualified and pg_catalog-qualified are the genuine builtins and
	// stay non-nullable.
	nonNullCases := []string{
		"SELECT count(u.id) AS n FROM users AS u;",
		"SELECT pg_catalog.count(u.id) AS n FROM users AS u;",
	}
	for _, body := range nonNullCases {
		src := "-- name: Q :many\n" + body + "\n"
		got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
			{Name: "c0"},
		}}, nil)
		assertNullable(t, got, []bool{false})
	}
}

// H1: UPDATE … RETURNING must NOT narrow a skeleton `col IS NOT NULL`
// column. The WHERE tests the OLD row, RETURNING yields the NEW row, so
// `UPDATE users SET org_id = NULL WHERE org_id IS NOT NULL RETURNING
// org_id` returns NULL even though every OLD row passed the filter.
// (Permanent must-stay-nullable case.)
func TestAnalyze_UpdateReturningNeverNarrowsIsNotNull(t *testing.T) {
	src := `-- name: Q :one
UPDATE users SET org_id = NULL WHERE org_id IS NOT NULL RETURNING org_id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("org_id", 100, 3),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

func TestAnalyze_Overrides(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, upper(u.email) AS e FROM users AS u;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), {Name: "e"},
	}}, map[string]Verdict{"id": {Nullable: true, Reason: "r1"}, "e": {Nullable: false, Reason: "r2"}})
	assertNullable(t, got, []bool{true, false})
}

// A skeleton instance of a table must not inherit a guarded instance's
// exclusion: the skeleton LEFT JOIN still null-extends even though the
// same table also appears in a guarded join.
func TestAnalyze_SelfJoinSkeletonGoverns(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, o.name FROM users AS u
LEFT JOIN orgs AS o ON o.id = u.org_id
@if-present(x)
JOIN orgs AS o2 ON o2.id = u.org_id AND o2.name = :x
@endif
WHERE TRUE;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false, true})
}

// ---- provenance-trust soundness vectors ------------------------------------
//
// Each fabricated Desc below mirrors wire behavior PROVEN against a
// real engine by the devdb suite (TestNullabilitySoundnessAdversarial
// and its MySQL/SQLite variants): PostgreSQL's resorigtbl resolves
// column origins THROUGH derived tables and CTEs to base-table OIDs,
// SQLite does the same through views and compound selects, and
// grouping sets null out grouping columns outright. These are the
// must-stay-nullable regressions for those counterexamples.

// Derived table on the null-extended side: the wire protocol
// attributes s.name to orgs (OID 200) even though orgs never appears
// directly in FROM. Recursive analysis (design 05 §2b) tracks orgs
// THROUGH the derived table as null-extended — and, unlike the old
// wholesale kill-switch, keeps narrowing the direct users columns.
func TestAnalyze_DerivedTableProvenanceNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, s.name FROM users AS u
LEFT JOIN (SELECT o.id, o.name FROM orgs AS o) AS s ON s.id = u.org_id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false, true})
}

// The recursion's precision positive: an INNER-joined derived table
// over a NOT NULL column narrows — the sub-level has no null
// extension and neither does the enclosing side.
func TestAnalyze_DerivedTableInnerJoinNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, s.name FROM users AS u
JOIN (SELECT o.id, o.name FROM orgs AS o) AS s ON s.id = u.org_id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false, false})
}

// Null extension INSIDE the derived body compounds outward: orgs on
// the null-extended side of the sub-level LEFT JOIN stays nullable
// even though the outer join is INNER.
func TestAnalyze_DerivedTableInnerBodyLeftJoin(t *testing.T) {
	src := `-- name: Q :many
SELECT s.name FROM users AS u
JOIN (SELECT u2.id, o.name FROM users AS u2 LEFT JOIN orgs AS o ON o.id = u2.org_id) AS s
  ON s.id = u.id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// Two levels of derived tables narrow when every level is clean.
func TestAnalyze_NestedDerivedNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT s.name FROM (SELECT inner2.name FROM (SELECT o.name FROM orgs AS o) AS inner2) AS s;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false})
}

// A set operation INSIDE a derived table poisons every table it
// mentions: SQLite attributes compound output to the FIRST branch's
// table, so even a direct instance of that table must stop narrowing.
func TestAnalyze_SetOpInDerivedPoisons(t *testing.T) {
	src := `-- name: Q :many
SELECT o1.name FROM orgs AS o1
JOIN (SELECT o.id FROM orgs AS o UNION ALL SELECT u.org_id FROM users AS u) AS s
  ON s.id = o1.id
WHERE o1.name IS NOT NULL;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("name", 200, 2),
	}}, nil)
	// Poisoned beats both catalog NOT NULL and the IS NOT NULL filter
	// (the filter's single-instance requirement rejects poisoned OIDs).
	assertNullable(t, got, []bool{true})
}

// A recursive CTE poisons the tables its body mentions.
func TestAnalyze_RecursiveCTEPoisons(t *testing.T) {
	src := `-- name: Q :many
WITH RECURSIVE r AS (
  SELECT o.id, o.name FROM orgs AS o
  UNION ALL
  SELECT r.id, r.name FROM r WHERE r.id < 10
)
SELECT r.name FROM r;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// A CTE shadowing a real table must resolve to the CTE: the catalog
// table named "users" is NOT granted presence by `FROM users` when a
// CTE of that name is in scope.
func TestAnalyze_CTEShadowingResolvesToCTE(t *testing.T) {
	src := `-- name: Q :many
WITH users AS (SELECT o.id, o.name FROM orgs AS o)
SELECT u.id FROM users AS u;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		// The engine would attribute through the CTE to orgs.id; a
		// hypothetical users-attributed column must stay nullable.
		col("id", 100, 1),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// Forward CTE-name reference (H5): inside the body of an EARLIER CTE,
// a name matching a LATER CTE binds to the base relation, not to the
// forward CTE — PostgreSQL/MySQL resolve a non-recursive body against
// preceding definitions only. Here `a`'s body LEFT JOINs `orgs`, which
// (because the CTE `orgs` is defined afterwards) is the base table on a
// null-extended side; a schema-qualified `public.orgs` supplies a
// second, clean instance. Analyzing the forward reference as the later
// CTE would hide the null extension and leave orgs a single clean
// instance, unsoundly narrowing org_name. Positional scoping records
// both instances, so org_name stays nullable.
func TestAnalyze_ForwardCTEReferenceNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
WITH a AS (
  SELECT o.name AS org_name
  FROM users AS u LEFT JOIN orgs AS o ON o.id = u.org_id
),
orgs AS (SELECT 1 AS one)
SELECT a.org_name FROM a, public.orgs AS po WHERE po.id = 1;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		// The engine attributes a.org_name through CTE `a` to the base
		// table orgs.name (NOT NULL); it can still be NULL for a member
		// with no org.
		col("org_name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// The backward CTE reference (the ordinary case) must still narrow: `b`
// legitimately references the earlier `a`, whose clean INNER-joined
// body attributes org name non-null. Positional scoping keeps earlier
// definitions visible, so precision is preserved.
func TestAnalyze_BackwardCTEReferenceStillNarrows(t *testing.T) {
	src := `-- name: Q :many
WITH a AS (SELECT o.id, o.name FROM orgs AS o),
     b AS (SELECT u.id, a.name AS org_name FROM users AS u JOIN a ON a.id = u.org_id)
SELECT b.org_name FROM b;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("org_name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false})
}

// The forward reference reached from a DEEPER level: `a` is referenced
// from inside a derived table, one level below its definition, and its
// body LEFT JOINs `orgs` — a name a LATER same-level CTE shadows. The
// body's scope is a property of where `a` was DEFINED (top level: orgs
// is still the base table), not of the deeper site the reference sits
// in. The old code reconstructed the body scope from the referencing
// level, whose environment already carried the forward CTE `orgs`, so
// the body bound `orgs` to the empty CTE, dropped the LEFT JOIN null
// extension, and left orgs a single clean instance via `public.orgs` —
// unsoundly narrowing org_name. Binding the definition to its own
// positional body env keeps orgs the null-extended base table.
func TestAnalyze_DeeperForwardCTEReferenceNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
WITH a AS (
  SELECT o.name AS org_name
  FROM users AS u LEFT JOIN orgs AS o ON o.id = u.org_id
),
orgs AS (SELECT 1 AS one)
SELECT p.org_name
FROM (SELECT a.org_name FROM a) AS p, public.orgs AS po
WHERE po.id = 1;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("org_name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// A data-modifying CTE (nil sub-tree) must POISON every base table its
// DML body mentions. PostgreSQL attributes a wCTE column through
// GetCTETargetList — the RETURNING list — to a base table's OID, and
// that table can sit on a null-extended join side inside the DML: here
// `orgs o2` is the null-extended LEFT operand of a RIGHT JOIN, so
// `RETURNING o2.name` can be NULL. The engine reports oname's SrcRel as
// orgs (200). Granting the nil-Tree CTE nothing is not enough — the
// clean outer `orgs o` instance would vouch for OID 200 and narrow both
// columns. Poisoning orgs keeps them nullable (a proven NULL-into-value
// counterexample before the fix; the outer o.name turns into a
// conservative false positive, which only costs a pointer).
func TestAnalyze_DataModifyingCTEPoisonsBody(t *testing.T) {
	src := `-- name: Q :many
WITH m AS (
  DELETE FROM users AS u2 USING orgs AS o2 RIGHT JOIN users AS u3 ON o2.id = u3.org_id
  WHERE u2.id = u3.id RETURNING o2.name AS oname
)
SELECT o.name, m.oname FROM orgs AS o, m;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		// The engine attributes both to orgs.name (OID 200, att 2); the
		// wCTE column can be NULL because o2 is null-extended inside the DML.
		col("name", 200, 2), col("oname", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{true, true})
}

// A view marked in the catalog (as all three oracle snapshots now do:
// PG relkind v/m, MySQL information_schema.tables.table_type='VIEW',
// SQLite) poisons narrowing for the whole statement: the view attributes
// its result columns through to a base table (orgs.name, NOT NULL), and
// a sibling base-table instance would otherwise vouch for that column
// even though the view's invisible body may null-extend it. The
// kill-switch must fire regardless of dialect, keying only on IsView.
func TestAnalyze_ViewInCatalogNeverNarrows(t *testing.T) {
	viewCat := &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{
		{Schema: "public", Name: "orgs", OID: 200, Cols: []cache.Column{
			{Name: "id", Att: 1, NotNull: true},
			{Name: "name", Att: 2, NotNull: true},
		}},
		{Schema: "public", Name: "members_orgs", OID: 400, IsView: true,
			Cols: []cache.Column{{Name: "org_name", Att: 1, NotNull: true}}},
	}}
	src := `-- name: Q :many
SELECT v.org_name, o2.name
FROM members_orgs AS v JOIN orgs AS o2 ON o2.id = 1;
`
	f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	// v.org_name attributes through the view to orgs.name; o2.name is the
	// direct base-table column. Both must stay nullable: the view poisons
	// the statement wholesale.
	got := Analyze(postgres.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{
		col("org_name", 200, 2), col("name", 200, 2),
	}}, viewCat, nil)
	assertNullable(t, got, []bool{true, true})
}

// The dual-instance trap: the same table is both directly present
// (not null-extended) and wrapped in a null-extended derived table.
// Presence alone would narrow the derived column; the opaque
// kill-switch must win.
func TestAnalyze_DualInstanceDerivedNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT o1.name, s.name FROM orgs AS o1
LEFT JOIN (SELECT o.id, o.name FROM orgs AS o) AS s ON s.id = o1.id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("name", 200, 2), col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{true, true})
}

// CTE on the null-extended side (same wire attribution as the derived
// table, proven by the devdb cte_on_null_side case): the recursion
// compounds the reference's null extension into the body's tables
// while keeping direct users columns narrowed.
func TestAnalyze_CTEProvenanceNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
WITH s AS (SELECT o.id, o.name FROM orgs AS o)
SELECT u.id, s.name FROM users AS u LEFT JOIN s ON s.id = u.org_id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false, true})
}

// The CTE precision positive: an INNER-joined clean CTE body narrows.
func TestAnalyze_CTEInnerJoinNarrows(t *testing.T) {
	src := `-- name: Q :many
WITH s AS (SELECT o.id, o.name FROM orgs AS o)
SELECT u.id, s.name FROM users AS u JOIN s ON s.id = u.org_id;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false, false})
}

// The IS NOT NULL filter's single-instance requirement counts
// instances ACROSS levels: a second instance inside a derived table
// shares the (SrcRel, SrcAtt) key and blocks the narrowing.
func TestAnalyze_IsNotNullCrossLevelInstanceBlocks(t *testing.T) {
	src := `-- name: Q :many
SELECT s.org_id FROM users AS u
JOIN (SELECT u2.id, u2.org_id FROM users AS u2) AS s ON s.id = u.id
WHERE u.org_id IS NOT NULL;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("org_id", 100, 3),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// A set operation disables narrowing wholesale (SQLite attributes
// compound output to the FIRST branch; PostgreSQL reports no origin —
// both must stay nullable).
func TestAnalyze_SetOperationNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id FROM users AS u UNION ALL SELECT u2.org_id FROM users AS u2;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// The first branch's total expressions say nothing about the other
// branches' rows. Parsed with the SQLite frontend on purpose: it reports
// the first branch's target items for a compound SELECT, while the
// PostgreSQL one reports none and would pass without the set-operation
// rule.
func TestAnalyze_SetOperationNullsTotalExpressions(t *testing.T) {
	src := `-- name: Q :many
SELECT count(*) AS n, 1 AS lit, coalesce(u.org_id, 0) AS org FROM users AS u
UNION ALL
SELECT u2.org_id, u2.org_id, u2.org_id FROM users AS u2;
`
	f, diags := template.NewScanner(sqlite.Profile{}).ScanFile("t.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	rs, err := ast.Renderings(sqlite.Profile{}, f.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	tree, err := sqlite.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tree.TargetItems()); n != 3 {
		t.Fatalf("TargetItems = %d, want the first branch's 3 (the test is vacuous otherwise)", n)
	}
	got := Analyze(sqlite.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{
		{Name: "n"}, {Name: "lit"}, {Name: "org"},
	}}, cat(), nil)
	assertNullable(t, got, []bool{true, true, true})
}

// Grouping sets null out grouping columns in super-aggregate rows;
// catalog NOT NULL must not narrow them. count(*) stays total.
func TestAnalyze_GroupingSetsNeverNarrow(t *testing.T) {
	for _, groupBy := range []string{
		"GROUP BY ROLLUP(u.email)",
		"GROUP BY CUBE(u.email)",
		"GROUP BY GROUPING SETS ((u.email), ())",
	} {
		src := "-- name: Q :many\nSELECT u.email, count(*) AS n FROM users AS u\n" +
			groupBy + ";\n"
		got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
			col("email", 100, 2), {Name: "n"},
		}}, nil)
		assertNullable(t, got, []bool{true, false})
	}
}

// A grouping expression is nulled in super-aggregate rows however total
// it is; count cannot be a grouping expression and stays non-null.
func TestAnalyze_GroupingSetsNullTotalExpressions(t *testing.T) {
	src := `-- name: Q :many
SELECT coalesce(u.org_id, 0) AS org, now() AS at, count(*) AS n
FROM users AS u
GROUP BY ROLLUP(coalesce(u.org_id, 0), now());
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		{Name: "org"}, {Name: "at"}, {Name: "n"},
	}}, nil)
	assertNullable(t, got, []bool{true, true, false})
}

// An explicitly schema-qualified relation must resolve against that
// schema exactly: aux.orgs shares its name with public-preferred orgs,
// and its null-extended instance must not narrow (the devdb
// schema_qualified_name_collision counterexample), while a source OID
// the FROM list cannot account for stays nullable in general.
func TestAnalyze_SchemaQualifiedCollision(t *testing.T) {
	auxCat := cat()
	auxCat.Tables = append(auxCat.Tables, cache.Table{
		Schema: "aux", Name: "orgs", OID: 900, Cols: []cache.Column{
			{Name: "id", Att: 1, NotNull: true},
			{Name: "name", Att: 2, NotNull: true},
		}})
	src := `-- name: Q :many
SELECT u.id, o.name FROM users AS u LEFT JOIN aux.orgs AS o ON o.id = u.org_id;
`
	f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	got := Analyze(postgres.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 900, 2), // the wire reports aux.orgs' true identity
	}}, auxCat, nil)
	assertNullable(t, got, []bool{false, true})
}

// A source OID that no skeleton FROM relation accounts for fails safe
// to nullable — the general form of every provenance counterexample.
func TestAnalyze_UnaccountedSourceStaysNullable(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id FROM users AS u;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 200, 1), // attributed to orgs, which is not in FROM
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// Star expansion breaks the index alignment between target items and
// described columns; the expression whitelist must not fire then
// (a count(*) target could otherwise vouch for a different column).
func TestAnalyze_StarMisalignmentDisablesWhitelist(t *testing.T) {
	src := `-- name: Q :many
SELECT u.*, count(*) AS n FROM users AS u GROUP BY u.id, u.email, u.org_id;
`
	// users has 3 columns; desc has 4. Index 3 (count) has no target
	// at its index... and index alignment cannot be established at
	// all, so even the genuine count column stays nullable.
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("email", 100, 2), col("org_id", 100, 3), {Name: "n"},
	}}, nil)
	assertNullable(t, got, []bool{false, false, true, true})
}

// ---- precision pack (design 05 §3a) ----------------------------------------

// A skeleton depth-0 `IS NOT NULL` conjunct narrows past both catalog
// nullability and outer-join null-extension: WHERE runs after joins
// and the conjunct is present in every shape.
func TestAnalyze_SkeletonIsNotNullNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT u.org_id, o.name FROM users AS u
LEFT JOIN orgs AS o ON o.id = u.org_id
WHERE u.org_id IS NOT NULL AND o.name IS NOT NULL;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("org_id", 100, 3), col("name", 200, 2),
	}}, nil)
	assertNullable(t, got, []bool{false, false})
}

// The (SrcRel, SrcAtt) key cannot tell two instances of one table
// apart: with a self join, filtering ONE instance must not narrow —
// the described column could come from the other.
func TestAnalyze_IsNotNullSelfJoinNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT u2.org_id FROM users AS u1
JOIN users AS u2 ON u2.id = u1.id
WHERE u1.org_id IS NOT NULL;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("org_id", 100, 3),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// An OR-nested IS NOT NULL is not a depth-0 conjunct and must not
// narrow.
func TestAnalyze_IsNotNullInsideOrNeverNarrows(t *testing.T) {
	src := `-- name: Q :many
SELECT u.org_id FROM users AS u
WHERE u.org_id IS NOT NULL OR u.email = 'x';
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("org_id", 100, 3),
	}}, nil)
	assertNullable(t, got, []bool{true})
}

// Total expressions: data-independent never-NULL forms narrow; a
// coalesce whose fallback is a column does not (F-doc counterexample:
// NULL when all args are null).
func TestAnalyze_TotalExpressions(t *testing.T) {
	src := `-- name: Q :many
SELECT
  1 AS one,
  EXISTS (SELECT 1 FROM orgs AS o WHERE o.id = u.org_id) AS has_org,
  u.org_id IS NOT NULL AS tested,
  coalesce(u.nickname, 'anon') AS nick,
  coalesce(u.nickname, u.bio) AS both_cols,
  NULL AS n
FROM users AS u;
`
	got := analyze(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		{Name: "one"}, {Name: "has_org"}, {Name: "tested"},
		{Name: "nick"}, {Name: "both_cols"}, {Name: "n"},
	}}, nil)
	assertNullable(t, got, []bool{false, false, false, false, true, true})
}

// Strict aggregates narrow only under a plain GROUP BY over a
// provably non-null argument; every escape (no GROUP BY, nullable
// argument, FILTER clause, window form) stays nullable.
func TestAnalyze_StrictAggregates(t *testing.T) {
	grouped := `-- name: Q :many
SELECT u.status, sum(u.id) AS s, max(u.org_id) AS m,
       sum(u.id) FILTER (WHERE u.id > 3) AS sf,
       sum(u.id) OVER () AS sw
FROM users AS u GROUP BY u.status, u.id;
`
	got := analyze(t, grouped, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("status", 100, 2), {Name: "s"}, {Name: "m"}, {Name: "sf"}, {Name: "sw"},
	}}, nil)
	// sum(id): non-null column + GROUP BY -> non-null.
	// max(org_id): nullable argument -> nullable.
	// FILTER can empty the aggregated input -> nullable.
	// window form -> nullable.
	assertNullable(t, got, []bool{false, false, true, true, true})

	ungrouped := `-- name: Q :many
SELECT sum(u.id) AS s FROM users AS u;
`
	got = analyze(t, ungrouped, dialect.Desc{Columns: []dialect.ColumnDesc{{Name: "s"}}}, nil)
	// Empty input yields one NULL row without GROUP BY.
	assertNullable(t, got, []bool{true})
}

// SQLite returns NULL for the sum of +Inf and -Inf, which the declared type of
// a column does not rule out, so only min and max are strict there. PostgreSQL
// returns NaN, and MySQL stores no infinity.
func TestAnalyze_SumsOfInfinities(t *testing.T) {
	desc := dialect.Desc{Columns: []dialect.ColumnDesc{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"}}}
	const sql = "SELECT sum(u.id), avg(u.id), min(u.id), max(u.id), coalesce(sum(u.id), 0) FROM users AS u GROUP BY u.id"
	for _, tc := range []struct {
		profile dialect.LexerProfile
		fe      dialect.Frontend
		want    []bool
	}{
		{postgres.Profile{}, postgres.Frontend{}, []bool{false, false, false, false, false}},
		{mysql.Profile{}, mysql.Frontend{}, []bool{false, false, false, false, false}},
		{sqlite.Profile{}, sqlite.Frontend{}, []bool{true, true, false, false, false}},
	} {
		tree, err := tc.fe.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		got := Analyze(tc.profile, tree, ast.Rendering{SQL: sql}, desc, cat(), nil)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%T: nullable = %v, want %v", tc.profile, got, tc.want)
		}
	}
}

// A plain-inheritance parent's NOT NULL is not enforced on children
// (PG 16: a child can DROP the inherited constraint), so scans that
// include children must not narrow; FROM ONLY excludes them and may.
func TestAnalyze_InheritanceParentNeverNarrows(t *testing.T) {
	inhCat := cat()
	inhCat.Tables = append(inhCat.Tables, cache.Table{
		Schema: "public", Name: "parent", OID: 300, HasChildren: true,
		Cols: []cache.Column{{Name: "x", Att: 1, NotNull: true}},
	})
	run := func(src string) []bool {
		t.Helper()
		f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
		if len(diags) != 0 {
			t.Fatalf("scan: %+v", diags)
		}
		rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
		if err != nil {
			t.Fatal(err)
		}
		tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
		if err != nil {
			t.Fatal(err)
		}
		return Analyze(postgres.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{
			col("x", 300, 1),
		}}, inhCat, nil)
	}
	assertNullable(t, run("-- name: Q :many\nSELECT p.x FROM parent AS p;\n"), []bool{true})
	assertNullable(t, run("-- name: Q :many\nSELECT p.x FROM ONLY parent AS p;\n"), []bool{false})
	// The skeleton IS NOT NULL filter runs after the scan and beats
	// the inheritance hazard.
	assertNullable(t,
		run("-- name: Q :many\nSELECT p.x FROM parent AS p WHERE p.x IS NOT NULL;\n"),
		[]bool{false})
}

// A foreign table's NOT NULL is the author's assertion, never enforced by
// PostgreSQL, and a read of a partitioned table returns the rows of its
// foreign partitions. The catalog holds no table for a foreign table, so
// a descendant the catalog does not know switches narrowing off, at any
// depth; FROM ONLY excludes the descendants.
func TestAnalyze_ForeignPartitionNeverNarrows(t *testing.T) {
	pub := func(name string) cache.RelName { return cache.RelName{Schema: "public", Name: name} }
	tbl := func(name string, oid uint32) cache.Table {
		return cache.Table{Schema: "public", Name: name, OID: oid,
			Cols: []cache.Column{{Name: "x", Att: 1, NotNull: true}}}
	}
	fpCat := cat()
	fpCat.Tables = append(fpCat.Tables,
		tbl("pp", 300), tbl("pp_sub", 301), tbl("pp_local", 302), // pp_sub_remote is foreign
		tbl("clean", 310), tbl("clean_1", 311))
	fpCat.SetInherits(map[cache.RelName][]cache.RelName{
		pub("pp_sub"):        {pub("pp")},
		pub("pp_local"):      {pub("pp")},
		pub("pp_sub_remote"): {pub("pp_sub")},
		pub("clean_1"):       {pub("clean")},
	})
	verdicts := func(src string, oid uint32) []Verdict {
		t.Helper()
		f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
		if len(diags) != 0 {
			t.Fatalf("scan: %+v", diags)
		}
		rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
		if err != nil {
			t.Fatal(err)
		}
		tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
		if err != nil {
			t.Fatal(err)
		}
		return AnalyzeVerdicts(postgres.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{
			col("x", oid, 1),
		}}, fpCat, nil)
	}
	run := func(src string, oid uint32) []bool {
		t.Helper()
		var out []bool
		for _, v := range verdicts(src, oid) {
			out = append(out, v.Nullable)
		}
		return out
	}
	// The reason names the missing record only when it is missing.
	const parent = "-- name: Q :many\nSELECT p.x FROM pp AS p;\n"
	if r := verdicts(parent, 300)[0].Reason; !strings.Contains(r, "foreign-table partition") || strings.Contains(r, "sqletch generate") {
		t.Errorf("reason with the record present: %q", r)
	}
	defer func() {
		if r := verdicts(parent, 300)[0].Reason; !strings.Contains(r, "no inheritance record") || !strings.Contains(r, "sqletch generate") {
			t.Errorf("reason without the record: %q", r)
		}
	}()
	for _, tc := range []struct {
		src  string
		oid  uint32
		want bool
	}{
		{"SELECT p.x FROM pp AS p;", 300, true},
		{"SELECT p.x FROM pp_sub AS p;", 301, true},
		{"SELECT max(p.x) AS x FROM pp AS p GROUP BY p.x;", 0, true},
		{"SELECT p.x FROM pp AS p WHERE p.x IS NOT NULL;", 300, false},
		{"SELECT p.x FROM ONLY pp AS p;", 300, false},
		// Partitions the catalog knows enforce the constraint.
		{"SELECT p.x FROM pp_local AS p;", 302, false},
		{"SELECT p.x FROM clean AS p;", 310, false},
		{"SELECT max(p.x) AS x FROM clean AS p GROUP BY p.x;", 0, false},
	} {
		assertNullable(t, run("-- name: Q :many\n"+tc.src+"\n", tc.oid), []bool{tc.want})
	}

	// A catalog without the inheritance record says nothing about
	// descendants: on a dialect whose tables inherit, none of its tables
	// narrows, whichever entry point is asked (FROM ONLY and a skeleton
	// IS NOT NULL read no unknown descendant's NULL).
	fpCat.Inherits, fpCat.Inheritance = nil, 0
	for _, tc := range []struct {
		src  string
		oid  uint32
		want bool
	}{
		{"SELECT p.x FROM pp AS p;", 300, true},
		{"SELECT p.x FROM clean AS p;", 310, true},
		{"SELECT max(p.x) AS x FROM clean AS p GROUP BY p.x;", 0, true},
		{"SELECT p.x FROM pp AS p WHERE p.x IS NOT NULL;", 300, false},
		{"SELECT p.x FROM ONLY pp AS p;", 300, false},
	} {
		assertNullable(t, run("-- name: Q :many\n"+tc.src+"\n", tc.oid), []bool{tc.want})
	}
}

// Reasons are part of the explain contract: each verdict names the
// gate that produced it, so a conservative verdict is auditable.
func TestAnalyzeVerdicts_Reasons(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id, o.name, u.org_id, upper(u.email) AS e, count(*) AS n
FROM users AS u LEFT JOIN orgs AS o ON o.id = u.org_id;
`
	f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	got := AnalyzeVerdicts(postgres.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1), col("name", 200, 2), col("org_id", 100, 3),
		{Name: "e"}, {Name: "n"},
	}}, cat(), map[string]Verdict{"e": {Nullable: false, Reason: "forced by -- @nullable"}})
	want := []Verdict{
		{Nullable: false, Reason: "users.id is NOT NULL in the catalog"},
		{Nullable: true, Reason: "orgs.name is null-extended by an outer join"},
		{Nullable: true, Reason: "users.org_id is nullable in the catalog"},
		{Nullable: false, Reason: "forced by -- @nullable"},
		{Nullable: false, Reason: "total function count()"},
	}
	if len(got) != len(want) {
		t.Fatalf("verdicts = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("column %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestAnalyzeVerdicts_UntrustedReasons(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id FROM users AS u UNION ALL SELECT u2.org_id FROM users AS u2;
`
	got := analyzeVerdictsOf(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("id", 100, 1),
	}})
	wantReason := "narrowing disabled: statement is a set operation"
	if !got[0].Nullable || got[0].Reason != wantReason {
		t.Errorf("verdict = %+v, want nullable with reason %q", got[0], wantReason)
	}

	src = `-- name: Q :many
SELECT u.email, count(*) AS n FROM users AS u GROUP BY ROLLUP(u.email);
`
	got = analyzeVerdictsOf(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("email", 100, 2), {Name: "n"},
	}})
	wantReason = "narrowing disabled: ROLLUP/CUBE/GROUPING SETS nulls grouping columns"
	if !got[0].Nullable || got[0].Reason != wantReason {
		t.Errorf("verdict = %+v, want nullable with reason %q", got[0], wantReason)
	}
	if got[1].Nullable {
		t.Errorf("count(*) = %+v, must stay total under grouping sets", got[1])
	}

	src = `-- name: Q :many
SELECT o1.name FROM orgs AS o1
JOIN (SELECT o.id FROM orgs AS o UNION ALL SELECT u.org_id FROM users AS u) AS s ON s.id = o1.id;
`
	got = analyzeVerdictsOf(t, src, dialect.Desc{Columns: []dialect.ColumnDesc{
		col("name", 200, 2),
	}})
	wantReason = "orgs.name is exposed through a hazardous subquery (set operation, grouping sets, an aggregate without GROUP BY, a recursive or data-modifying CTE, a CTE read before its definition or redefined where it is read, a null-extended LATERAL body that returns it, or on SQLite a selected scalar subquery)"
	if !got[0].Nullable || got[0].Reason != wantReason {
		t.Errorf("verdict = %+v, want nullable with reason %q", got[0], wantReason)
	}
}

func analyzeVerdictsOf(t *testing.T, src string, desc dialect.Desc) []Verdict {
	t.Helper()
	f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	return AnalyzeVerdicts(postgres.Profile{}, tree, rs[0], desc, cat(), nil)
}

func assertNullable(t *testing.T, got, want []bool) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("column %d nullable = %v, want %v", i, got[i], want[i])
		}
	}
}

// A foreign table is not in Catalog.Tables. An unqualified name that a
// foreign table carries in any schema may be that table (the search path
// decides), so the catalog table of the same name grants nothing; the
// schema-qualified name of the catalog table is that table.
func TestAnalyze_ForeignTableNameGrantsNothing(t *testing.T) {
	c := &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{
		{Schema: "aux", Name: "ft", OID: 500, Cols: []cache.Column{{Name: "id", Att: 1, NotNull: true}, {Name: "k", Att: 2, NotNull: true}}},
		{Schema: "public", Name: "plain", OID: 501, Cols: []cache.Column{{Name: "id", Att: 1, NotNull: true}}},
	}}
	run := func(src string, oid uint32) []bool {
		t.Helper()
		f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte("-- name: Q :many\n"+src+"\n"))
		if len(diags) != 0 {
			t.Fatalf("scan: %+v", diags)
		}
		rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
		if err != nil {
			t.Fatal(err)
		}
		tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
		if err != nil {
			t.Fatal(err)
		}
		return Analyze(postgres.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{col("m", oid, 1)}}, c, nil)
	}
	const agg = "SELECT max(f.id) AS m FROM ft AS f GROUP BY f.k;"
	assertNullable(t, run(agg, 0), []bool{false}) // no foreign table recorded
	c.SetForeignTables([]cache.RelName{{Schema: "public", Name: "ft"}})
	for _, tc := range []struct {
		src  string
		oid  uint32
		want bool
	}{
		{agg, 0, true},
		{"SELECT max(id) AS m FROM ft GROUP BY k;", 0, true},
		{"SELECT f.id AS m FROM ft AS f;", 500, true}, // a source the name does not certainly denote
		{"SELECT max(f.id) AS m FROM aux.ft AS f GROUP BY f.k;", 0, false},
		{"SELECT f.id AS m FROM aux.ft AS f;", 500, false},
		{"SELECT max(p.id) AS m FROM plain AS p GROUP BY p.id;", 0, false},
	} {
		assertNullable(t, run(tc.src, tc.oid), []bool{tc.want})
	}
}
