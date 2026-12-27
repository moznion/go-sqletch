package cli

import (
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// dmlReadCases write acc from what they read in orders. Under a policy
// that covers only `select` (design 14 §D6) tenant 2's orders must not
// decide which acc rows are written: the read is woven or refused.
var dmlReadCases = []struct {
	name     string
	dialects []string
	src      string
	del      bool
	refused  bool
}{
	{name: "UPDATE, subquery", dialects: []string{"postgres", "mysql", "sqlite"}, refused: true,
		src: "UPDATE acc SET g = 9 WHERE id IN (SELECT o.acc_id FROM orders AS o)"},
	{name: "DELETE, subquery", dialects: []string{"postgres", "mysql", "sqlite"}, refused: true, del: true,
		src: "DELETE FROM acc WHERE id IN (SELECT o.acc_id FROM orders AS o)"},
	{name: "UPDATE FROM", dialects: []string{"postgres", "sqlite"},
		src: "UPDATE acc AS a SET g = 9 FROM orders AS o WHERE o.acc_id = a.id"},
	{name: "DELETE USING", dialects: []string{"postgres"}, del: true,
		src: "DELETE FROM acc AS a USING orders AS o WHERE o.acc_id = a.id"},
	{name: "UPDATE JOIN", dialects: []string{"mysql"},
		src: "UPDATE acc AS a JOIN orders AS o ON o.acc_id = a.id SET a.g = 9"},
	{name: "UPDATE LEFT JOIN", dialects: []string{"mysql"},
		src: "UPDATE acc AS a LEFT JOIN orders AS o ON o.acc_id = a.id SET a.g = 9 WHERE o.id IS NOT NULL"},
	{name: "DELETE JOIN", dialects: []string{"mysql"}, del: true,
		src: "DELETE a FROM acc AS a JOIN orders AS o ON o.acc_id = a.id"},
	// orders is written too, and its rows decide which acc rows are.
	{name: "UPDATE of both tables", dialects: []string{"mysql"},
		src: "UPDATE acc AS a JOIN orders AS o ON o.acc_id = a.id SET a.g = 9, o.v = 5"},
}

func checkDMLReads(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: d.name})
	pols := leakPolicies(d, 0)
	pols[0].Kinds = []dialect.StmtKind{dialect.StmtSelect}
	for _, tc := range dmlReadCases {
		if !slices.Contains(tc.dialects, d.name) {
			continue
		}
		t.Run(d.name+"/"+tc.name, func(t *testing.T) {
			// written returns the acc ids the statement writes when tenant
			// 1's orders name acc 1 and 2 and tenant 2's name acc 3.
			written := func(sql string, args []any) string {
				var rows [][]string
				perturbed(t, eng, d.rename("UPDATE orders SET acc_id = 3 WHERE tenant_id = 2"), func() {
					if err := eng.exec(sql, args); err != nil {
						t.Fatalf("%v\n%s", err, sql)
					}
					look := "SELECT id FROM acc WHERE g = 9 ORDER BY id"
					if tc.del {
						look = "SELECT x.id FROM (SELECT 1 AS id UNION ALL SELECT 2 UNION ALL SELECT 3) AS x WHERE x.id NOT IN (SELECT id FROM acc) ORDER BY x.id"
					}
					var err error
					if _, rows, err = eng.query(d.rename(look), nil); err != nil {
						t.Fatal(err)
					}
				})
				out := ""
				for _, r := range rows {
					out += r[0]
				}
				return out
			}
			src := d.rename(tc.src)
			if got := written(src, nil); got != "123" {
				t.Fatalf("counterexample is dead: the unwoven statement writes acc %q, want 123", got)
			}
			fl, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :exec\n"+src+"\n"))
			if diagnostics.HasErrors(diags) || len(fl.Queries) != 1 {
				t.Fatalf("scan: %+v", diags)
			}
			_, rs, diags, err := scanChecks(drv, pols, fl.Queries[0], 0, false)
			if err != nil {
				t.Fatal(err)
			}
			if tc.refused {
				if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnweavable {
					t.Errorf("want one SQLETCH125, got %+v", diags)
				}
				return
			}
			if len(diags) != 0 || len(rs) == 0 {
				t.Fatalf("want a woven statement, got %+v", diags)
			}
			if got := written(rs[0].SQL, leakArgs(rs[0].ParamsSeq)); got != "12" {
				t.Errorf("the woven statement writes acc %q, want 12\n%s", got, rs[0].SQL)
			}
		})
	}
}

func TestPolicyWeaveNoLeak_DMLReads_SQLite(t *testing.T) {
	checkDMLReads(t, sqliteLeakDialect, newSQLiteLeakEngine(t))
}
