//go:build devdb

package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// SQLETCH135 rests on how PostgreSQL types a result column that is a
// parameter without a cast. This pins the claims against the server: an
// ORDER BY or GROUP BY item that reads the column by name or position
// makes the parameter text before LIMIT is analyzed, any other item does
// not read the column at all, and a cast in the select list makes the
// type the same with and without the item.
func TestUntypedOutputRef_EngineClaims(t *testing.T) {
	e := newShapeEngine(t)
	su, sm := "su"+e.sfx, "sm"+e.sfx
	const inconsistent, noColumn = "42P08", "42703"
	sel := "SELECT $1 AS v FROM " + su + " AS u "
	ins := "INSERT INTO " + sm + " (id, uid, i, name, status, d, ts, num) " +
		"SELECT u.id, u.uid, u.i, $1 AS v, u.status, u.d, u.ts, u.num FROM " + su + " AS u "
	tests := []struct {
		name string
		sql  string
		want string // the type of $1, or the SQLSTATE of the refusal
	}{
		// Without an item that reads the column, LIMIT decides first.
		{"no item", sel + "LIMIT $1::bigint", inconsistent},
		{"no item, offset", sel + "OFFSET $1::bigint", inconsistent},
		{"no item, insert", ins + "LIMIT $1::bigint", inconsistent},
		// What the facade reports: the item makes the parameter text.
		{"order by name", sel + "ORDER BY v LIMIT $1::bigint", "text"},
		{"order by name in parentheses", sel + "ORDER BY (v) LIMIT $1::bigint", "text"},
		{"order by position", sel + "ORDER BY 1 LIMIT $1::bigint", "text"},
		{"order by position in parentheses", sel + "ORDER BY (1) LIMIT $1::bigint", "text"},
		{"second sort item", sel + "ORDER BY u.name, v LIMIT $1::bigint", "text"},
		{"group by name", sel + "GROUP BY v LIMIT $1::bigint", "text"},
		{"group by position", sel + "GROUP BY 1 LIMIT $1::bigint", "text"},
		{"rollup", sel + "GROUP BY ROLLUP (v) LIMIT $1::bigint", "text"},
		{"insert, order by name", ins + "ORDER BY v LIMIT $1::bigint", "text"},
		{"insert, order by position", ins + "ORDER BY 4 LIMIT $1::bigint", "text"},
		// What it does not report reads the FROM clause, or nothing.
		{"expression over the name", sel + "ORDER BY lower(v) LIMIT $1::bigint", noColumn},
		{"window order by", "SELECT $1 AS v, row_number() OVER (ORDER BY v) FROM " + su + " LIMIT $1::bigint", noColumn},
		{"another column", sel + "ORDER BY u.name LIMIT $1::bigint", inconsistent},
		// A set operation types its columns before ORDER BY and LIMIT.
		{"set operation", "SELECT $1 AS v FROM " + su + " UNION ALL SELECT name FROM " + su + " LIMIT $1::bigint", "text"},
		{"set operation, order by name", "SELECT $1 AS v FROM " + su + " UNION ALL SELECT name FROM " + su + " ORDER BY v LIMIT $1::bigint", "text"},
		// The fix in the hint: one type, with and without the item.
		{"cast, no item", "SELECT $1::text AS v FROM " + su + " AS u LIMIT $1::bigint", "text"},
		{"cast, order by name", "SELECT $1::text AS v FROM " + su + " AS u ORDER BY v LIMIT $1::bigint", "text"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			desc, err := e.oracle.Describe(e.ctx, tc.sql)
			got := ""
			if oe, ok := errors.AsType[*dialect.OracleError](err); ok {
				got = oe.SQLState
			} else if err != nil {
				t.Fatal(err)
			} else {
				got = desc.Params[0].Name
			}
			if got != tc.want {
				t.Errorf("%s: got %s, want %s", tc.sql, got, tc.want)
			}
		})
	}
}

// The template of the nightly FuzzShapesSound_Postgres finding
// (2026-12-27, testdata/fuzz/FuzzShapesSound_Postgres/d57adbc634690d8c):
// check must refuse it with SQLETCH135, the hinted cast must make it
// pass, and then every shape must work on the server.
func TestUntypedOutputRef_FindingAndItsFix(t *testing.T) {
	e := newShapeEngine(t)
	src := "-- name: Q :many\nSELECT :q AS v\nFROM su" + e.sfx + " AS u\nWHERE TRUE\n  AND :p > 5\n" +
		"@order-by(sort)\n@key(a)\nu.name\n@key(b)\nv\n@end\nLIMIT :q::bigint\n;\n"

	file, diags := template.NewScanner(e.drv.profile).ScanFile("q.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	_, _, diags, err := scanChecks(e.drv, nil, file.Queries[0], 4096, false)
	if err != nil {
		t.Fatal(err)
	}
	at := strings.Index(src, "@key(b)\nv") + len("@key(b)\n")
	if len(diags) != 1 || diags[0].Code != diagnostics.CodeUntypedOutputRef || diags[0].Span.Start != at || diags[0].Span.End != at+1 {
		t.Fatalf("diagnostics = %+v, want one SQLETCH135 at %d..%d", diags, at, at+1)
	}

	fixed := strings.Replace(src, ":q AS v", ":q::text AS v", 1)
	q, rs, ok := e.accepted(fixed, everyRendering)
	if !ok {
		t.Fatalf("the hinted rewrite is rejected:\n%s", fixed)
	}
	if broken := e.unsound(t, q, rs); len(broken) != 0 {
		t.Errorf("the hinted rewrite has broken shapes: %+v", broken)
	}
}
