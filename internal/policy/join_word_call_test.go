package policy

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// PostgreSQL accepts the join keywords as function names and SET as a
// column. After an operator the reader does not know as one (AT TIME
// ZONE, BETWEEN SYMMETRIC, OPERATOR(…)) such a word used to end the ON,
// so the OR behind it was not seen and a hand-written conjunct before it
// was credited: the join brought in other tenants' rows.
func TestJoinWordCall_DoesNotEndTheOn(t *testing.T) {
	const from = "SELECT o.id FROM acc a LEFT JOIN orders o ON "
	for _, on := range []string{
		"o.at AT TIME ZONE left(a.tz, 3) IS NULL",
		"o.at AT TIME ZONE right (a.tz, 3) IS NULL",
		"o.at AT TIME ZONE /* x */ left /* y */ (a.tz, 3) IS NULL",
		"o.at AT TIME ZONE full(a.tz) IS NULL",
		"o.at AT TIME ZONE cross(a.tz) IS NULL",
		"o.at AT TIME ZONE natural(a.tz) IS NULL",
		"o.at AT TIME ZONE set IS NULL",
		"o.s BETWEEN SYMMETRIC right(a.s, 1) AND 'x'",
		"o.s OPERATOR(pg_catalog.=) left(a.s, 1)",
		"o.s = left(a.s, 1)",
	} {
		for _, tail := range []string{"", " LEFT JOIN acc b ON b.id = a.id", " NATURAL LEFT /* x */ JOIN acc b", " CROSS JOIN acc b", " WHERE a.id > 0"} {
			expr := "o.tenant_id = :tenant_id AND " + on + " OR o.shared"
			src := "-- name: Q :many\n" + from + expr + tail + "\n"
			if ds := enforceOn(t, scanOne(t, src), tenantPolicy()); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
				t.Errorf("%s: unwoven: want exactly one SQLETCH124, got %+v", on+tail, ds)
			}
			res := weaveOne(t, src, tenantPolicy())
			noDiags(t, res)
			want := from + "(o.tenant_id = $1 AND " + on + " OR o.shared) AND (o.tenant_id = $1)" + tail
			if got := renderSQL(t, res.Query); got != want {
				t.Errorf("woven\n got: %s\nwant: %s", got, want)
			}
			if ds := enforceOn(t, res.Query, tenantPolicy()); len(ds) != 0 {
				t.Errorf("%s: enforcement rejects the woven output: %+v", on+tail, ds)
			}
		}
	}
}

// A column named within can stand before a GROUP BY after the same
// operators. Only a GROUP with a parenthesis behind it belongs to an
// aggregate, so the GROUP BY list is no part of the WHERE.
func TestJoinWordCall_GroupByAfterAColumnNamedWithin(t *testing.T) {
	src := "-- name: Q :many\nSELECT count(*) FROM orders o WHERE o.s OPERATOR(pg_catalog.=) within GROUP BY o.a AND o.tenant_id = :tenant_id AND o.b\n"
	want := "SELECT count(*) FROM orders o WHERE (o.tenant_id = $1) AND o.s OPERATOR(pg_catalog.=) within GROUP BY o.a AND o.tenant_id = $1 AND o.b"
	if ds := enforceOn(t, scanOne(t, src), tenantPolicy()); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
		t.Errorf("unwoven: want exactly one SQLETCH124, got %+v", ds)
	}
	res := weaveOne(t, src, tenantPolicy())
	noDiags(t, res)
	if got := renderSQL(t, res.Query); got != want {
		t.Errorf("woven\n got: %s\nwant: %s", got, want)
	}
}

// After a construct, a join word that is a call goes on with the ON.
func TestJoinWordCall_AfterAConstruct(t *testing.T) {
	cases := []struct {
		rest string
		ends bool
	}{
		{"left('x', 1) OR o.b", false},
		{"left", false},
		{"left JOIN acc b ON TRUE", true},
		{"FULL /* x */ OUTER JOIN acc b ON TRUE", true},
		{"JOIN acc b ON TRUE", true},
		{"WHERE o.b", true},
	}
	for _, tc := range cases {
		rest := []template.Item{&template.Skeleton{Text: " " + tc.rest}}
		if got := onEndsBefore(postgres.Profile{}, rest); got != tc.ends {
			t.Errorf("%q: ends=%v, want %v", tc.rest, got, tc.ends)
		}
	}
}

// SET ends the ON of a multi-table UPDATE, which only MySQL has.
func TestJoinWordCall_SetEndsAnOnWhereItIsReserved(t *testing.T) {
	for _, tc := range []struct {
		p    dialect.LexerProfile
		want bool
	}{{mysql.Profile{}, true}, {sqlite.Profile{}, true}, {postgres.Profile{}, false}} {
		for _, expectOperand := range []bool{true, false} {
			if got := endsClause(tc.p, "SET", expectOperand); got != tc.want {
				t.Errorf("%T: endsClause(SET, %v) = %v, want %v", tc.p, expectOperand, got, tc.want)
			}
		}
	}
}
