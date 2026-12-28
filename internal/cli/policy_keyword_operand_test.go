package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
)

// Keyword-named operands in statements the engine accepts. The table of
// operand keywords is tested word by word on text the readers accept and
// an engine may not (`o.a BETWEEN offset OR …` has no second bound).
// Here the same hazard stands in complete statements: a column named
// `offset` after BETWEEN, IS DISTINCT FROM or INTERVAL, followed by a
// depth-0 OR. Each statement is parsed and run as written and as woven,
// and the woven rows are compared with rows written out by hand.

// kwOperandCase is one predicate with a depth-0 OR after the keyword
// operand. where and join are the ids a tenant-1 caller must get: the
// orders of the WHERE form, and "acc|order" pairs of the LEFT JOIN form.
type kwOperandCase struct {
	name, first string // first: the disjunct that holds `offset`
	where       []string
	join        []string
}

// The rows (kwOperandData): id, tenant, acc, a, b, offset, deadline;
// created_at is 2026-01-01 everywhere.
//
//	1  t1 acc1  a=5   b=0  offset=1   2026-01-05
//	2  t1 acc1  a=50  b=0  offset=60  2026-01-05
//	3  t1 acc2  a=50  b=0  offset=60  2026-12-31
//	4  t1 acc2  a=7   b=0  offset=7   2026-12-31
//	5  t2 acc1  a=5   b=0  offset=1   2026-01-05
//	6  t2 acc1  a=50  b=1  offset=60  2026-01-05
//	7  t2 acc3  a=5   b=1  offset=1   2026-01-05
//	8  t1 acc2  a=1   b=1  offset=0   2026-12-31
//	9  t1 acc1  a=99  b=1  offset=0   2026-12-31
//
// acc holds 1 to 4: acc 3 has an order of tenant 2 only, acc 4 none.
var (
	kwBetween = kwOperandCase{"BETWEEN", "o.a BETWEEN offset AND 10",
		[]string{"1", "4", "8", "9"},
		[]string{"1|1", "1|9", "2|4", "2|8", "3|" + nullCell, "4|" + nullCell}}
	kwDistinct = kwOperandCase{"IS DISTINCT FROM", "o.a IS DISTINCT FROM offset",
		[]string{"1", "2", "3", "8", "9"},
		[]string{"1|1", "1|2", "1|9", "2|3", "2|8", "3|" + nullCell, "4|" + nullCell}}
	kwInterval = kwOperandCase{"INTERVAL", "o.created_at + INTERVAL offset DAY > o.deadline",
		[]string{"2", "8", "9"},
		[]string{"1|2", "1|9", "2|8", "3|" + nullCell, "4|" + nullCell}}
)

func kwOperandTables(d leakDialect) (orders, acc string) {
	return "kw_orders" + d.tableSuffix, "kw_acc" + d.tableSuffix
}

func kwOperandData(d leakDialect) []string {
	orders, acc := kwOperandTables(d)
	return []string{
		"DROP TABLE IF EXISTS " + orders, "DROP TABLE IF EXISTS " + acc,
		// offset is a column of the orders table only, so the bare name is
		// not ambiguous in the join.
		"CREATE TABLE " + orders + " (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, acc_id INTEGER NOT NULL, a INTEGER NOT NULL, b INTEGER NOT NULL, offset INTEGER NOT NULL, created_at DATE NOT NULL, deadline DATE NOT NULL)",
		"CREATE TABLE " + acc + " (id INTEGER PRIMARY KEY)",
		"INSERT INTO " + acc + " (id) VALUES (1), (2), (3), (4)",
		"INSERT INTO " + orders + " (id, tenant_id, acc_id, a, b, offset, created_at, deadline) VALUES " +
			"(1, 1, 1, 5, 0, 1, '2026-01-01', '2026-01-05'), " +
			"(2, 1, 1, 50, 0, 60, '2026-01-01', '2026-01-05'), " +
			"(3, 1, 2, 50, 0, 60, '2026-01-01', '2026-12-31'), " +
			"(4, 1, 2, 7, 0, 7, '2026-01-01', '2026-12-31'), " +
			"(5, 2, 1, 5, 0, 1, '2026-01-01', '2026-01-05'), " +
			"(6, 2, 1, 50, 1, 60, '2026-01-01', '2026-01-05'), " +
			"(7, 2, 3, 5, 1, 1, '2026-01-01', '2026-01-05'), " +
			"(8, 1, 2, 1, 1, 0, '2026-01-01', '2026-12-31'), " +
			"(9, 1, 1, 99, 1, 0, '2026-01-01', '2026-12-31')",
	}
}

// checkKeywordOperands runs the cases on one engine.
func checkKeywordOperands(t *testing.T, d leakDialect, eng leakEngine, cases ...kwOperandCase) {
	t.Helper()
	orders, acc := kwOperandTables(d)
	for _, s := range kwOperandData(d) {
		if err := eng.exec(s, nil); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	t.Cleanup(func() {
		_ = eng.exec("DROP TABLE IF EXISTS "+orders, nil)
		_ = eng.exec("DROP TABLE IF EXISTS "+acc, nil)
	})
	drv := driverFor(config.Config{Dialect: d.name})
	pols := []policy.Policy{{Name: "tenant", Tables: []string{orders}, Predicate: "{}.tenant_id = :tid",
		ParamName: "tid", ParamType: d.paramType}}

	run := func(t *testing.T, sql string, want []string) {
		t.Helper()
		// As written: the dialect's parser and the engine accept it, and
		// it returns a row of tenant 2 (otherwise nothing could leak).
		if _, err := drv.frontend.Parse(sql); err != nil {
			t.Fatalf("the statement does not parse on %s: %v\n%s", d.name, err, sql)
		}
		_, plain, err := eng.query(sql+" ORDER BY 1, 2", nil)
		if err != nil {
			t.Fatalf("the engine refuses the statement: %v\n%s", err, sql)
		}
		foreign := false
		for _, r := range plain {
			foreign = foreign || slices.Contains([]string{"5", "6", "7"}, r[1])
		}
		if !foreign {
			t.Fatalf("the statement returns no order of tenant 2 without the policy: %v\n%s", plain, sql)
		}

		f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :many\n"+sql+"\n"))
		if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
			t.Fatalf("scan: %+v\n%s", diags, sql)
		}
		_, rs, diags, err := scanChecks(drv, pols, f.Queries[0], 0, false)
		if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
			t.Fatalf("the statement is not woven: %v %+v\n%s", err, diags, sql)
		}
		woven := rs[0].SQL
		if _, err := drv.frontend.Parse(woven); err != nil {
			t.Fatalf("the woven statement does not parse: %v\n%s", err, woven)
		}
		args := make([]any, len(rs[0].ParamsSeq))
		for i := range args {
			args[i] = int64(1) // every parameter is the tenant
		}
		_, rows, err := eng.query(woven, args)
		if err != nil {
			t.Fatalf("the engine refuses the woven statement: %v\n%s", err, woven)
		}
		var got []string
		for _, r := range rows {
			got = append(got, strings.TrimPrefix(strings.Join(r, "|"), "0|"))
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("tenant 1 gets %q, want %q\n%s", got, want, woven)
		}
	}
	for _, c := range cases {
		t.Run(d.name+"/"+c.name+"/WHERE", func(t *testing.T) {
			// The first column is a constant, so that both forms have the
			// order's id in the second.
			run(t, "SELECT 0 AS z, o.id AS oid FROM "+orders+" AS o WHERE "+c.first+" OR o.b = 1", c.where)
		})
		t.Run(d.name+"/"+c.name+"/LEFT JOIN ON", func(t *testing.T) {
			// The policy must stay in the ON: in the WHERE it would drop
			// acc 3 and acc 4, which have no order of tenant 1.
			run(t, "SELECT a.id AS aid, o.id AS oid FROM "+acc+" AS a LEFT JOIN "+orders+" AS o ON o.acc_id = a.id AND "+
				c.first+" OR o.acc_id = a.id AND o.b = 1", c.join)
		})
	}
}

func TestPolicyKeywordOperands_SQLite(t *testing.T) {
	checkKeywordOperands(t, sqliteLeakDialect, newSQLiteLeakEngine(t), kwBetween, kwDistinct)
}
