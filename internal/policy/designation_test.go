package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

func designationCatalog(names ...string) *cache.Catalog {
	cat := &cache.Catalog{}
	for i, n := range names {
		cat.Tables = append(cat.Tables, cache.Table{Schema: "public", Name: n, OID: uint32(100 + i)})
	}
	return cat
}

func designating(name string, tables ...string) Policy {
	return Policy{Name: name, Tables: tables, Predicate: "{}.tenant_id = :tenant_id", ParamName: "tenant_id", ParamType: "bigint"}
}

// noQueries is a run whose queries name no relation.
func noQueries() map[string]bool { return map[string]bool{} }

func unknownDesignations(profile dialect.LexerProfile, cat *cache.Catalog, pols ...Policy) []diagnostics.Diagnostic {
	return UnknownDesignations(pols, NewCatalogRelations(profile, cat), noQueries, "sqletch.yaml")
}

// The snapshot does not hold every relation a query can read (a
// PostgreSQL foreign table, a MySQL table of another database). A name
// that a query of the run reads or writes, anywhere in the statement,
// is known; a name nothing reads stays refused in the same run.
func TestUnknownDesignations_NameAQueryNamesIsKnown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile dialect.LexerProfile
		fe      dialect.Frontend
		sql     string
	}{
		{"postgres read", postgres.Profile{}, postgres.Frontend{}, "SELECT o.id FROM remote_orders AS o WHERE o.note = $1"},
		{"postgres schema-qualified", postgres.Profile{}, postgres.Frontend{}, "SELECT o.id FROM ext.remote_orders AS o"},
		{"postgres subquery", postgres.Profile{}, postgres.Frontend{}, "SELECT u.id FROM users AS u WHERE u.id IN (SELECT o.id FROM remote_orders AS o)"},
		{"postgres update", postgres.Profile{}, postgres.Frontend{}, "UPDATE remote_orders SET note = $1 WHERE id = $2"},
		{"postgres insert", postgres.Profile{}, postgres.Frontend{}, "INSERT INTO remote_orders (id) VALUES ($1)"},
		{"postgres delete", postgres.Profile{}, postgres.Frontend{}, "DELETE FROM remote_orders WHERE id = $1"},
		{"mysql other database", mysql.Profile{}, mysql.Frontend{}, "SELECT o.id FROM otherdb.remote_orders AS o WHERE o.note = ?"},
		{"mysql case variant", mysql.Profile{}, mysql.Frontend{}, "SELECT o.id FROM otherdb.Remote_Orders AS o"},
		{"mysql update", mysql.Profile{}, mysql.Frontend{}, "UPDATE otherdb.remote_orders SET note = ? WHERE id = ?"},
		{"sqlite read", sqlite.Profile{}, sqlite.Frontend{}, "SELECT o.id FROM remote_orders AS o WHERE o.note = ?"},
		{"sqlite delete", sqlite.Profile{}, sqlite.Frontend{}, "DELETE FROM remote_orders WHERE id = ?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := tc.fe.Parse(tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			queried := func() map[string]bool {
				calls++
				keys := map[string]bool{}
				AddQueriedRelations(keys, tc.profile, tree)
				return keys
			}
			diags := UnknownDesignations(
				[]Policy{designating("tenant_scope", "remote_orders", "remote_order"), designating("other", "nope")},
				NewCatalogRelations(tc.profile, designationCatalog("users")), queried, "sqletch.yaml")
			if len(diags) != 2 || !strings.Contains(diags[0].Message, `"remote_order"`) || !strings.Contains(diags[1].Message, `"nope"`) {
				t.Fatalf("want SQLETCH136 for remote_order and nope only, got %+v", diags)
			}
			if calls != 1 {
				t.Errorf("the queries were read %d times, want once", calls)
			}
		})
	}
}

// A name that a query reads only as a CTE of its own is no relation of
// the database: it does not make a designated name known. The body of
// such a CTE can read the table the name was meant for.
func TestUnknownDesignations_CTENameIsNotAQueriedRelation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile dialect.LexerProfile
		fe      dialect.Frontend
		sql     string
		known   bool
	}{
		{"postgres CTE", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) SELECT o.id FROM remote_orders AS o", false},
		{"postgres CTE read in a subquery", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) SELECT u.id FROM users AS u WHERE u.id IN (SELECT o.id FROM remote_orders AS o)", false},
		{"postgres CTE of a CTE body", postgres.Profile{}, postgres.Frontend{}, "WITH a AS (WITH remote_orders AS (SELECT id FROM users) SELECT id FROM remote_orders) SELECT a.id FROM a", false},
		{"postgres CTE of a FROM subquery", postgres.Profile{}, postgres.Frontend{}, "SELECT d.id FROM (WITH remote_orders AS (SELECT id FROM users) SELECT id FROM remote_orders) AS d", false},
		{"postgres data-modifying statement", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) DELETE FROM users WHERE id IN (SELECT id FROM remote_orders)", false},
		{"mysql CTE", mysql.Profile{}, mysql.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) SELECT o.id FROM remote_orders AS o", false},
		{"mysql CTE, case variant", mysql.Profile{}, mysql.Frontend{}, "WITH Remote_Orders AS (SELECT id FROM users) SELECT o.id FROM Remote_Orders AS o", false},
		{"sqlite CTE", sqlite.Profile{}, sqlite.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) SELECT o.id FROM remote_orders AS o", false},
		{"postgres CTE of a WHERE subquery", postgres.Profile{}, postgres.Frontend{}, "SELECT u.id FROM users AS u WHERE u.id IN (WITH remote_orders AS (SELECT id FROM users) SELECT id FROM remote_orders)", false},
		{"postgres CTE of a set-operation branch", postgres.Profile{}, postgres.Frontend{}, "SELECT id FROM users UNION ALL (WITH remote_orders AS (SELECT id FROM users) SELECT id FROM remote_orders)", false},
		{"postgres CTE below a recursive CTE", postgres.Profile{}, postgres.Frontend{}, "WITH RECURSIVE r AS (SELECT id FROM users UNION ALL SELECT r.id FROM r WHERE r.id < 0), remote_orders AS (SELECT id FROM r) SELECT o.id FROM remote_orders AS o", false},
		{"sqlite CTE of a set-operation statement", sqlite.Profile{}, sqlite.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) SELECT id FROM users UNION ALL SELECT id FROM remote_orders", false},
		{"mysql CTE of a CTE body", mysql.Profile{}, mysql.Frontend{}, "WITH a AS (WITH remote_orders AS (SELECT id FROM users) SELECT id FROM remote_orders) SELECT a.id FROM a", false},
		{"mysql CTE of a FROM subquery", mysql.Profile{}, mysql.Frontend{}, "SELECT d.id FROM (WITH remote_orders AS (SELECT id FROM users) SELECT id FROM remote_orders) AS d", false},
		{"postgres CTE of a SELECT-list subquery", postgres.Profile{}, postgres.Frontend{}, "SELECT (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders) AS id", false},
		{"postgres CTE of an ORDER BY subquery", postgres.Profile{}, postgres.Frontend{}, "SELECT u.id FROM users AS u ORDER BY (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders)", false},
		{"postgres CTE of a join condition", postgres.Profile{}, postgres.Frontend{}, "SELECT u.id FROM users AS u JOIN users AS v ON v.id = (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders)", false},
		{"postgres CTE of an UPDATE's SET", postgres.Profile{}, postgres.Frontend{}, "UPDATE users SET id = (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders)", false},
		{"postgres CTE of a data-modifying CTE", postgres.Profile{}, postgres.Frontend{}, "WITH d AS (WITH remote_orders AS (SELECT 1 AS id) DELETE FROM users WHERE id IN (SELECT id FROM remote_orders) RETURNING id) SELECT id FROM d", false},
		{"mysql CTE of a SELECT-list subquery", mysql.Profile{}, mysql.Frontend{}, "SELECT (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders) AS id", false},
		{"mysql CTE of a WHERE subquery", mysql.Profile{}, mysql.Frontend{}, "SELECT u.id FROM users AS u WHERE u.id IN (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders)", false},
		{"sqlite CTE of a CTE body", sqlite.Profile{}, sqlite.Frontend{}, "WITH a AS (WITH remote_orders AS (SELECT id FROM users) SELECT id FROM remote_orders) SELECT a.id FROM a", false},
		{"sqlite CTE of an UPDATE", sqlite.Profile{}, sqlite.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) UPDATE users SET id = 1 WHERE id IN (SELECT id FROM remote_orders)", false},
		{"postgres qualified beside a SELECT-list CTE", postgres.Profile{}, postgres.Frontend{}, "SELECT (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders) AS id FROM ext.remote_orders AS o", true},
		// A CTE hides the table only where it is in scope.
		{"postgres CTE body reads the table of its name", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM remote_orders WHERE id > 1) SELECT id FROM remote_orders", true},
		{"mysql CTE body reads the table of its name", mysql.Profile{}, mysql.Frontend{}, "WITH remote_orders AS (SELECT id FROM remote_orders WHERE id > 1) SELECT id FROM remote_orders", true},
		{"postgres recursive CTE reads itself", postgres.Profile{}, postgres.Frontend{}, "WITH RECURSIVE remote_orders AS (SELECT 1 AS id UNION ALL SELECT id + 1 FROM remote_orders WHERE id < 9) SELECT id FROM remote_orders", false},
		{"postgres table beside a subquery's CTE", postgres.Profile{}, postgres.Frontend{}, "SELECT o.id FROM remote_orders AS o WHERE o.id IN (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders)", true},
		{"mysql table beside a subquery's CTE", mysql.Profile{}, mysql.Frontend{}, "SELECT o.id FROM remote_orders AS o WHERE o.id IN (WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders)", true},
		// The target of a write is never a CTE.
		{"postgres INSERT beside a CTE", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) INSERT INTO remote_orders (id) SELECT id FROM remote_orders", true},
		{"postgres UPDATE beside a CTE", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) UPDATE remote_orders SET id = 1", true},
		{"postgres DELETE beside a CTE", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) DELETE FROM remote_orders", true},
		{"postgres MERGE beside a CTE", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) MERGE INTO remote_orders AS o USING users AS u ON u.id = o.id WHEN MATCHED THEN DELETE", true},
		{"postgres nested write beside a CTE", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users), d AS (DELETE FROM remote_orders RETURNING id) SELECT id FROM d", true},
		{"sqlite INSERT beside a CTE", sqlite.Profile{}, sqlite.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) INSERT INTO remote_orders (id) SELECT id FROM remote_orders", true},
		{"sqlite UPDATE beside a CTE", sqlite.Profile{}, sqlite.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) UPDATE remote_orders SET id = 1", true},
		{"sqlite DELETE beside a CTE", sqlite.Profile{}, sqlite.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) DELETE FROM remote_orders", true},
		// An alias that names a FROM item again is no relation.
		{"postgres FOR UPDATE OF", postgres.Profile{}, postgres.Frontend{}, "SELECT remote_orders.id FROM users AS remote_orders FOR UPDATE OF remote_orders", false},
		{"mysql FOR UPDATE OF", mysql.Profile{}, mysql.Frontend{}, "SELECT remote_orders.id FROM users AS remote_orders FOR UPDATE OF remote_orders", false},
		{"mysql multi-table DELETE", mysql.Profile{}, mysql.Frontend{}, "DELETE remote_orders FROM users AS remote_orders JOIN items AS i ON i.id = remote_orders.id", false},
		{"postgres FOR UPDATE OF the table", postgres.Profile{}, postgres.Frontend{}, "SELECT remote_orders.id FROM remote_orders FOR UPDATE OF remote_orders", true},
		{"mysql multi-table DELETE of the table", mysql.Profile{}, mysql.Frontend{}, "DELETE remote_orders FROM remote_orders JOIN items AS i ON i.id = remote_orders.id", true},
		// A qualified name is never a CTE.
		{"postgres qualified beside a CTE", postgres.Profile{}, postgres.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) SELECT o.id FROM ext.remote_orders AS o", true},
		{"mysql qualified beside a CTE", mysql.Profile{}, mysql.Frontend{}, "WITH remote_orders AS (SELECT id FROM users) SELECT o.id FROM otherdb.remote_orders AS o", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := tc.fe.Parse(tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			queried := func() map[string]bool {
				keys := map[string]bool{}
				AddQueriedRelations(keys, tc.profile, tree)
				return keys
			}
			diags := UnknownDesignations([]Policy{designating("tenant_scope", "remote_orders")},
				NewCatalogRelations(tc.profile, designationCatalog("users")), queried, "sqletch.yaml")
			if known := len(diags) == 0; known != tc.known {
				t.Fatalf("known = %v, want %v: %+v", known, tc.known, diags)
			}
		})
	}
}

// The CTE of a SELECT-list subquery is no core the weaver scopes, and
// still a CTE: its name stays out of the queried keys, and a
// schema-qualified reference beside it counts.
func TestAddQueriedRelations_SelectListCTE(t *testing.T) {
	const sub = "(WITH remote_orders AS (SELECT 1 AS id) SELECT id FROM remote_orders)"
	for sql, want := range map[string]bool{
		"SELECT " + sub + " AS id":                             false,
		"SELECT " + sub + " AS id FROM ext.remote_orders AS o": true,
	} {
		tree, err := postgres.Frontend{}.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]bool{}
		AddQueriedRelations(keys, postgres.Profile{}, tree)
		if keys["remote_orders"] != want {
			t.Errorf("%s\nkeys = %v, want remote_orders: %v", sql, keys, want)
		}
	}
}

// The walk over a deeply nested statement asks each level once: forty
// levels took longer than any test may run when every level was walked
// again from each level around it.
func TestAddQueriedRelations_DeepNestingIsLinear(t *testing.T) {
	for _, wrap := range []func(string) string{
		func(q string) string { return "WITH c AS (" + q + ") SELECT id FROM c" },
		func(q string) string { return "SELECT d.id FROM (" + q + ") AS d" },
		func(q string) string { return "SELECT u.id FROM users AS u WHERE u.id IN (" + q + ")" },
	} {
		sql := "WITH remote_orders AS (SELECT id FROM users) SELECT id FROM remote_orders"
		for range 40 {
			sql = wrap(sql)
		}
		tree, err := postgres.Frontend{}.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]bool{}
		AddQueriedRelations(keys, postgres.Profile{}, tree)
		if keys["remote_orders"] || !keys["users"] {
			t.Errorf("keys = %v, want users and not the CTE name\n%s", keys, sql[:80])
		}
	}
}

// PostgreSQL compares a quoted name exactly: a query naming "Orders"
// does not make the designated name orders known.
func TestUnknownDesignations_QueriedNamesUseTheDialectsComparison(t *testing.T) {
	tree, err := postgres.Frontend{}.Parse(`SELECT o.id FROM "Remote_Orders" AS o`)
	if err != nil {
		t.Fatal(err)
	}
	queried := func() map[string]bool {
		keys := map[string]bool{}
		AddQueriedRelations(keys, postgres.Profile{}, tree)
		return keys
	}
	diags := UnknownDesignations([]Policy{designating("tenant_scope", "remote_orders")},
		NewCatalogRelations(postgres.Profile{}, designationCatalog("users")), queried, "sqletch.yaml")
	if len(diags) != 1 {
		t.Fatalf("want SQLETCH136, got %+v", diags)
	}
}

// The queries are read only when the snapshot lacks a designated name,
// and when they cannot all be seen (nil) nothing is judged: a name is
// never reported on partial knowledge.
func TestUnknownDesignations_QueriesReadOnlyWhenNeeded(t *testing.T) {
	rel := NewCatalogRelations(postgres.Profile{}, designationCatalog("orders"))
	called := false
	queried := func() map[string]bool { called = true; return nil }
	if diags := UnknownDesignations([]Policy{designating("tenant_scope", "orders")}, rel, queried, "sqletch.yaml"); len(diags) != 0 || called {
		t.Fatalf("every name is in the snapshot: diags %+v, queries read: %v", diags, called)
	}
	if diags := UnknownDesignations([]Policy{designating("tenant_scope", "order")}, rel, queried, "sqletch.yaml"); len(diags) != 0 || !called {
		t.Fatalf("queries not all known: diags %+v, queries read: %v", diags, called)
	}
	if diags := UnknownDesignations([]Policy{designating("tenant_scope", "order")}, rel, nil, "sqletch.yaml"); len(diags) != 0 {
		t.Fatalf("no view of the queries: %+v", diags)
	}
}

// A policy designates tables by name and the weaver has no catalog: a
// name no relation of the schema carries scopes nothing, silently. It
// is SQLETCH136 at the config path, once per (policy, table).
func TestUnknownDesignations_TypoIsRefused(t *testing.T) {
	cat := designationCatalog("orders", "order_items", "users")
	diags := unknownDesignations(postgres.Profile{}, cat, designating("tenant_scope", "order", "order_items"))
	if len(diags) != 1 {
		t.Fatalf("want exactly one diagnostic, got %+v", diags)
	}
	d := diags[0]
	if d.Code != diagnostics.CodePolicyUnknownTable || d.Severity != diagnostics.Error {
		t.Errorf("want an SQLETCH136 error, got %s (%v)", d.Code, d.Severity)
	}
	if d.Span != (diagnostics.Span{File: "sqletch.yaml"}) {
		t.Errorf("the diagnostic belongs to the config file, got span %+v", d.Span)
	}
	for _, want := range []string{`"tenant_scope"`, `"order"`} {
		if !strings.Contains(d.Message, want) {
			t.Errorf("message lacks %s: %q", want, d.Message)
		}
	}
	if !strings.Contains(d.Hint, `"orders"`) {
		t.Errorf("hint should list the near match: %q", d.Hint)
	}
	if strings.Contains(d.Hint, `"users"`) {
		t.Errorf("hint lists a name that is not near: %q", d.Hint)
	}
}

func TestUnknownDesignations_KnownRelationsPass(t *testing.T) {
	cat := designationCatalog("orders", "orders_v", "orders_mv")
	cat.Tables[1].IsView = true
	cat.Tables[2].IsView = true
	// A foreign table is no entry of Tables; the inheritance record
	// names it as a partition.
	cat.SetInherits(map[cache.RelName][]cache.RelName{
		{Schema: "public", Name: "orders_remote"}: {{Schema: "public", Name: "orders"}},
	})
	if diags := unknownDesignations(postgres.Profile{}, cat,
		designating("tenant_scope", "orders", "orders_v", "orders_mv", "orders_remote")); len(diags) != 0 {
		t.Errorf("unexpected diagnostics: %+v", diags)
	}
}

// The name is compared with the dialect's "may" key: a name that some
// server configuration matches to a table is not reported.
func TestUnknownDesignations_UsesTheDialectsNameComparison(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile dialect.LexerProfile
		table   string
		unknown bool
	}{
		// MySQL: equal under lower_case_table_names=1.
		{"mysql case variant", mysql.Profile{}, "Orders", false},
		{"sqlite case variant", sqlite.Profile{}, "ORDERS", false},
		// PostgreSQL: "Orders" is another relation than orders.
		{"postgres quoted mixed case", postgres.Profile{}, "Orders", true},
		{"postgres exact", postgres.Profile{}, "orders", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := unknownDesignations(tc.profile, designationCatalog(tc.table), designating("tenant_scope", "orders"))
			if got := len(diags) == 1 && diags[0].Code == diagnostics.CodePolicyUnknownTable; got != tc.unknown {
				t.Errorf("reported = %t, want %t: %+v", got, tc.unknown, diags)
			}
		})
	}
}

// Without a catalog nothing is judged, and without policies the
// snapshot's relations are not read.
func TestUnknownDesignations_SkippedWithoutCatalogOrPolicies(t *testing.T) {
	if diags := UnknownDesignations([]Policy{designating("tenant_scope", "nope")}, nil, noQueries, "sqletch.yaml"); len(diags) != 0 {
		t.Errorf("no catalog: unexpected diagnostics %+v", diags)
	}
	rel := NewCatalogRelations(postgres.Profile{}, designationCatalog("orders"))
	if diags := UnknownDesignations(nil, rel, noQueries, "sqletch.yaml"); len(diags) != 0 {
		t.Errorf("no policies: unexpected diagnostics %+v", diags)
	}
	if rel.Computed() {
		t.Error("no policy is declared, but the relations were read")
	}
}

// Policy declaration order, then the order of `tables:`; a name listed
// twice is reported once; near matches are sorted and capped.
func TestUnknownDesignations_Deterministic(t *testing.T) {
	cat := designationCatalog("item_d", "item_c", "item_b", "item_a", "orders")
	pols := []Policy{
		designating("b_scope", "itemz", "orders", "itemz"),
		designating("a_scope", "missing_entirely"),
	}
	var first []diagnostics.Diagnostic
	for range 5 {
		diags := unknownDesignations(postgres.Profile{}, cat, pols...)
		if len(diags) != 2 {
			t.Fatalf("want two diagnostics, got %+v", diags)
		}
		if first == nil {
			first = diags
			continue
		}
		for i := range diags {
			if diags[i] != first[i] {
				t.Fatalf("output differs between runs:\n%+v\n%+v", first[i], diags[i])
			}
		}
	}
	if !strings.Contains(first[0].Message, "b_scope") || !strings.Contains(first[1].Message, "a_scope") {
		t.Errorf("diagnostics are not in declaration order: %+v", first)
	}
	if !strings.Contains(first[0].Hint, `"item_a", "item_b", "item_c"`) || strings.Contains(first[0].Hint, "item_d") {
		t.Errorf("near matches must be sorted and capped at three: %q", first[0].Hint)
	}
	if strings.Contains(first[1].Hint, "did you mean") {
		t.Errorf("no near match exists, the hint must not suggest one: %q", first[1].Hint)
	}
}

// The hint suggests only names `tables:` accepts and that designate
// the relation: a candidate is spelled in lower case where the dialect
// matches it that way, and left out where no valid spelling names it
// (a PostgreSQL quoted mixed-case table, a name that needs quoting).
func TestUnknownDesignations_HintSuggestsOnlyValidDesignations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile dialect.LexerProfile
		tables  []string
		want    []string
		not     []string
	}{
		{"postgres mixed case", postgres.Profile{}, []string{"Orders", "orderz"}, []string{`"orderz"`}, []string{"Orders", `"orders"`}},
		{"postgres only mixed case", postgres.Profile{}, []string{"Orders"}, nil, []string{"did you mean"}},
		{"mysql mixed case", mysql.Profile{}, []string{"Orderz"}, []string{`"orderz"`}, []string{"Orderz"}},
		{"sqlite mixed case", sqlite.Profile{}, []string{"ORDERZ"}, []string{`"orderz"`}, []string{"ORDERZ"}},
		{"sqlite case variants are one suggestion", sqlite.Profile{}, []string{"Orderz", "orderz"}, []string{`did you mean "orderz"?`}, []string{"Orderz"}},
		{"needs quoting", sqlite.Profile{}, []string{"order s", "order$", "1rders"}, nil, []string{"did you mean"}},
		{"non-ASCII", mysql.Profile{}, []string{"ordérs"}, nil, []string{"did you mean"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := unknownDesignations(tc.profile, designationCatalog(tc.tables...), designating("tenant_scope", "orders"))
			if len(diags) != 1 {
				t.Fatalf("want one SQLETCH136, got %+v", diags)
			}
			hint := diags[0].Hint
			for _, w := range tc.want {
				if !strings.Contains(hint, w) {
					t.Errorf("hint lacks %s: %q", w, hint)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(hint, n) {
					t.Errorf("hint holds %s: %q", n, hint)
				}
			}
			// Every suggestion passes validation and designates a relation.
			if i := strings.Index(hint, "did you mean "); i >= 0 {
				for _, q := range strings.Split(strings.TrimSuffix(hint[i+len("did you mean "):], "?"), ", ") {
					name := strings.Trim(q, `"`)
					p := designating("tenant_scope", name)
					if !lowerIdentRe.MatchString(name) {
						t.Errorf("suggestion %q is not a valid designation", name)
					}
					if d := unknownDesignations(tc.profile, designationCatalog(tc.tables...), p); len(d) != 0 {
						t.Errorf("suggestion %q designates nothing: %+v", name, d)
					}
				}
			}
		})
	}
}
