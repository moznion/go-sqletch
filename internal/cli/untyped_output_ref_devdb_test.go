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

// The facade reads ORDER BY and GROUP BY items the way it believes the
// server does. Here the server is the judge: for every item of a small
// grammar, in every position of it, the statement
//
//	SELECT <list> FROM su AS u <ORDER BY|GROUP BY> <item> LIMIT $1::bigint
//
// prepares only if the item gave $1 its type, because without such an
// item LIMIT decides first and the select list disagrees (42P08). An
// item that types the parameter and is not reported is a hole in
// SQLETCH135; a reported item that does not type it is a needless
// rejection, allowed only where the facade says it over-reports.
// A form the server accepts in these clauses belongs in this grammar
// before it is handled in the facade.
func TestUntypedOutputRefs_AgreeWithServer(t *testing.T) {
	e := newShapeEngine(t)
	su := "su" + e.sfx
	type wrap struct {
		order, group bool
		of           func(x string) string
	}
	both := func(format string) wrap {
		return wrap{true, true, func(x string) string { return strings.ReplaceAll(format, "X", x) }}
	}
	only := func(group bool, format string) wrap {
		w := both(format)
		w.order, w.group = !group, group
		return w
	}
	atoms := []string{"v", `"?column?"`, "1", "2", "u.id", "u.name", "name", "w", "'x'", "1.5", "NULL", "u.v"}
	wraps := []wrap{
		both("(X)"), both("(X, u.id)"), both("(u.id, X)"), both("ROW(X, u.id)"), both("ROW(X)"),
		both("X, u.id"), both("u.id, X"), both("lower(X)"), both("X || 'x'"), both("X::text"),
		both(`X COLLATE "C"`), both("+X"), both("(X) IS NULL"),
		only(true, "ROLLUP (X)"), only(true, "ROLLUP (X, u.id)"), only(true, "CUBE (u.id, X)"),
		only(true, "GROUPING SETS (X)"), only(true, "GROUPING SETS ((X), (u.id))"), only(true, "GROUPING SETS ((), X)"),
		only(false, "X DESC"), only(false, "X NULLS FIRST"), only(false, "X USING <"),
	}
	// The facade may report an item that does not type $1 in two cases
	// only, each tied to the atom that is ambiguous. Every other item
	// under the same select list is held to the server's reading: a
	// qualified name behind a star, for one, is never a position.
	positions := func(atom string) bool { return atom == "1" || atom == "2" }
	lists := []struct {
		sql       string
		overOrder func(atom string) bool
		overGroup func(atom string) bool
	}{
		{sql: "$1 AS v"},
		{sql: "$1"},
		{sql: "$1 AS v, u.name AS w"},
		{sql: "u.id, $1 AS v"},
		{sql: "$1 AS name", overGroup: func(atom string) bool { return atom == "name" }}, // GROUP BY name reads the FROM clause's column
		{sql: "u.*, $1 AS v", overOrder: positions, overGroup: positions},                // positions behind a star
	}

	typed, untyped, reported := 0, 0, 0
	var holes, needless []string
	check := func(list string, over bool, clause, item string) {
		sql := "SELECT " + list + " FROM " + su + " AS u " + clause + " " + item + " LIMIT $1::bigint"
		_, err := e.oracle.Describe(e.ctx, sql)
		oe, refused := errors.AsType[*dialect.OracleError](err)
		if err != nil && !refused {
			t.Fatal(err)
		}
		reports := false
		if tree, perr := e.drv.frontend.Parse(sql); perr == nil {
			reports = len(tree.(dialect.UntypedOutputReader).UntypedOutputRefs()) > 0
		} else if err == nil {
			t.Fatalf("the server accepts what the frontend does not parse: %v\n%s", perr, sql)
		}
		if reports {
			reported++
		}
		switch {
		case err == nil:
			typed++
			if !reports {
				holes = append(holes, sql)
			}
		case oe.SQLState == "42P08":
			untyped++
			if reports && !over {
				needless = append(needless, sql)
			}
		}
	}
	for _, l := range lists {
		for _, group := range []bool{false, true} {
			clause, overAtom := "ORDER BY", l.overOrder
			if group {
				clause, overAtom = "GROUP BY", l.overGroup
			}
			var usable []wrap
			for _, w := range wraps {
				if group && w.group || !group && w.order {
					usable = append(usable, w)
				}
			}
			for _, a := range atoms {
				over := overAtom != nil && overAtom(a)
				check(l.sql, over, clause, a)
				for _, w1 := range usable {
					check(l.sql, over, clause, w1.of(a))
					for _, w2 := range usable {
						check(l.sql, over, clause, w2.of(w1.of(a)))
					}
				}
			}
		}
	}
	t.Logf("%d items type the parameter, %d leave it to LIMIT, %d reported", typed, untyped, reported)
	if typed < 500 || untyped < 500 {
		t.Errorf("too few statements reach the comparison")
	}
	report := func(what string, sqls []string) {
		if len(sqls) > 0 {
			t.Errorf("%d items %s, the first:\n%s", len(sqls), what, strings.Join(sqls[:min(len(sqls), 15)], "\n"))
		}
	}
	report("type the parameter and are not reported", holes)
	report("are reported and do not type the parameter", needless)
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

// The readings that the review of the first version found missing: the
// implicit name of a parameter without an alias, and rows without ROW in
// GROUP BY. Each must be SQLETCH135 at the item, and the hinted rewrite
// must leave no broken shape on the server.
func TestUntypedOutputRef_ReviewedForms(t *testing.T) {
	e := newShapeEngine(t)
	su := "su" + e.sfx
	tests := []struct {
		name  string
		src   string
		items []string // the text of every reported span
		fix   [2]string
	}{
		{
			name:  "implicit name",
			src:   "-- name: Q :many\nSELECT :q FROM " + su + " AS u\n@order-by(sort)\n@key(a)\nu.name\n@key(b)\n\"?column?\"\n@end\nLIMIT :q::bigint;\n",
			items: []string{`"?column?"`},
			fix:   [2]string{"SELECT :q FROM", `SELECT :q::text AS "?column?" FROM`},
		},
		{
			name:  "rows in GROUP BY cases",
			src:   "-- name: Q :many\nSELECT :q AS v FROM " + su + " AS u\n@choose(grp)\n@case(a)\nGROUP BY (v, u.id)\n@case(b)\nGROUP BY (1, u.id)\n@end\nLIMIT :q::bigint;\n",
			items: []string{"v", "1"},
			fix:   [2]string{":q AS v", ":q::text AS v"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			file, diags := template.NewScanner(e.drv.profile).ScanFile("q.sql", []byte(tc.src))
			if len(diags) != 0 {
				t.Fatalf("scan: %+v", diags)
			}
			_, _, diags, err := scanChecks(e.drv, nil, file.Queries[0], 4096, false)
			if err != nil {
				t.Fatal(err)
			}
			var items []string
			for _, d := range diags {
				if d.Code != diagnostics.CodeUntypedOutputRef {
					t.Errorf("unexpected %+v", d)
					continue
				}
				items = append(items, tc.src[d.Span.Start:d.Span.End])
			}
			if strings.Join(items, "|") != strings.Join(tc.items, "|") {
				t.Fatalf("SQLETCH135 at %q, want %q", items, tc.items)
			}

			fixed := strings.Replace(tc.src, tc.fix[0], tc.fix[1], 1)
			q, rs, ok := e.accepted(fixed, everyRendering)
			if !ok {
				t.Fatalf("the rewrite is rejected:\n%s", fixed)
			}
			if broken := e.unsound(t, q, rs); len(broken) != 0 {
				t.Errorf("the rewrite has broken shapes: %+v", broken)
			}
		})
	}
}

// A parameter may be named like a reserved word. The rewrite the hint
// shows is applied as written, the keys stay as they are, and every sort
// selection must then work on the server: an alias made from the
// parameter's name (`AS limit`) would be a syntax error in ORDER BY.
func TestUntypedOutputRef_HintWorksForAReservedParameterName(t *testing.T) {
	e := newShapeEngine(t)
	for _, tc := range [][2]string{
		{"limit", `"?column?"`}, {"order", `"?column?"`}, {"q", `"?column?"`},
		// The same name, spelled as Unicode-escaped identifiers.
		{"limit", `U&"?column?"`}, {"limit", `U&"\003Fcolumn\003F"`},
	} {
		param, item := tc[0], tc[1]
		t.Run(param+" "+item, func(t *testing.T) {
			src := "-- name: Q :many\nSELECT :" + param + " FROM su" + e.sfx + " AS u\n" +
				"@order-by(sort)\n@key(a)\nu.name\n@key(b)\n" + item + "\n@end\nLIMIT :" + param + "::bigint;\n"
			file, diags := template.NewScanner(e.drv.profile).ScanFile("q.sql", []byte(src))
			if len(diags) != 0 {
				t.Fatalf("scan: %+v", diags)
			}
			_, _, diags, err := scanChecks(e.drv, nil, file.Queries[0], 4096, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(diags) != 1 || diags[0].Code != diagnostics.CodeUntypedOutputRef {
				t.Fatalf("diagnostics = %+v, want one SQLETCH135", diags)
			}
			// The rewrite is the first text between backquotes in the
			// hint; the second shows the cast another occurrence may
			// need, which this template already has.
			parts := strings.Split(diags[0].Hint, "`")
			if len(parts) < 3 {
				t.Fatalf("the hint shows no rewrite: %q", diags[0].Hint)
			}
			rewrite := parts[1]
			fixed := strings.Replace(src, "SELECT :"+param+" FROM", "SELECT "+rewrite+" FROM", 1)
			if fixed == src {
				t.Fatalf("the rewrite %q was not applied", rewrite)
			}
			q, rs, ok := e.accepted(fixed, everyRendering)
			if !ok {
				t.Fatalf("the hinted rewrite is rejected:\n%s", fixed)
			}
			if broken := e.unsound(t, q, rs); len(broken) != 0 {
				t.Errorf("the hinted rewrite has broken shapes: %+v\n%s", broken, fixed)
			}
		})
	}
}
