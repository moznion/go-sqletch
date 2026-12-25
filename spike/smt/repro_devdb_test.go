//go:build smtspike && devdb

package smt

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/rules"
)

// Shapes the solver reported against the CURRENT weaver, restated over a
// readable schema and run on the real server. The assertions state the
// correct behavior, so every subtest fails while the finding is open.
var findings = []struct {
	name, from string
	mysql      bool
}{
	{"leak: CROSS JOIN nested under a FULL JOIN without parentheses",
		"acc AS a FULL JOIN orders AS o CROSS JOIN plans AS p ON a.acc_id = o.acc_id", false},
	{"leak: stacked ON, orders null-extended inside a preserved group",
		"acc AS a RIGHT JOIN plans AS p LEFT JOIN orders AS o ON o.plan_id = p.plan_id ON a.acc_id = p.owner_id", true},
	{"over-restriction: stacked ON under an INNER JOIN",
		"acc AS a JOIN plans AS p LEFT JOIN orders AS o ON o.plan_id = p.plan_id ON a.acc_id = p.owner_id", true},
	{"over-restriction: NATURAL LEFT JOIN followed by a JOIN with ON",
		"acc AS a NATURAL LEFT JOIN orders AS o JOIN plans AS p ON p.owner_id = a.acc_id", true},
}

const findingSchema = "CREATE TABLE acc (acc_id bigint NOT NULL);" +
	"CREATE TABLE plans (plan_id bigint NOT NULL, owner_id bigint NOT NULL);" +
	"CREATE TABLE orders (order_id bigint NOT NULL, acc_id bigint NOT NULL, plan_id bigint NOT NULL, tenant_id bigint NOT NULL);" +
	"INSERT INTO acc VALUES (1), (2);" +
	"INSERT INTO plans VALUES (10, 1), (20, 2);" +
	"INSERT INTO orders VALUES (100, 1, 10, 1), (200, 2, 20, 2);"

func reproduce(t *testing.T, p dialect.LexerProfile, fe dialect.Frontend, isMySQL bool,
	query func(sql string, args ...any) []string) {
	pols := []policy.Policy{{
		Name: "tenant_scope", Tables: []string{"orders"},
		Predicate: "{}.tenant_id = :tenant_id", ParamName: "tenant_id", ParamType: "bigint",
	}}
	for _, f := range findings {
		if isMySQL && !f.mysql {
			continue
		}
		t.Run(f.name, func(t *testing.T) {
			sql := "SELECT a.acc_id, p.plan_id, o.order_id FROM " + f.from
			q := scan(t, p, sql)
			res := policy.Weave(p, fe, pols, q)
			if len(res.Diags) != 0 {
				t.Logf("refused: %+v", res.Diags)
				return
			}
			rs, err := ast.Renderings(p, res.Query)
			if err != nil {
				t.Fatal(err)
			}
			if d := rules.CheckR1(p, fe, res.Query, rs); len(d) != 0 {
				t.Fatalf("R1: %+v", d)
			}
			tree, err := fe.Parse(rs[0].SQL)
			if err != nil {
				t.Fatal(err)
			}
			if d := policy.Enforce(p, fe, pols, res.Query, tree, rs[0]); len(d) != 0 {
				t.Logf("Enforce refuses it: %+v", d)
				return
			}
			woven := strings.TrimSpace(rs[0].SQL)
			both := query(woven, int64(1))
			query("DELETE FROM orders WHERE tenant_id <> 1")
			own, want := query(woven, int64(1)), query(sql)
			query("INSERT INTO orders VALUES (200, 2, 20, 2)")
			if !slices.Equal(both, own) {
				t.Errorf("LEAK, tenant 1 sees tenant 2's order 200\n%s\n with it:    %v\n without it: %v", woven, both, own)
			}
			if !slices.Equal(own, want) {
				t.Errorf("OVER-RESTRICTION, no other tenant's row exists\n%s\n woven:   %v\n unwoven: %v", woven, own, want)
			}
		})
	}
}

func TestFindingsPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{ServerVersion: "16", SchemaSQL: []string{findingSchema}})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	reproduce(t, postgres.Profile{}, postgres.Frontend{}, false, func(sql string, args ...any) []string {
		rows, err := conn.Query(ctx, sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			vs, err := rows.Values()
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(vs...))
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		slices.Sort(out)
		return out
	})
}

func TestFindingsMySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{ServerVersion: "8.4", SchemaSQL: []string{findingSchema}})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	reproduce(t, mysql.Profile{}, mysql.Frontend{}, true, func(sql string, args ...any) []string {
		r, err := conn.Execute(sql, args...)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		defer r.Close()
		if r.Resultset == nil {
			return nil
		}
		var out []string
		for _, row := range r.Values {
			vs := make([]any, len(row))
			for i := range row {
				vs[i] = row[i].Value()
			}
			out = append(out, fmt.Sprint(vs...))
		}
		slices.Sort(out)
		return out
	})
}
