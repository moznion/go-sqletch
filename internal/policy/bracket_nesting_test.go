package policy

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
)

func bracketPolicy() Policy {
	return Policy{Name: "t", Tables: []string{"orders"}, Predicate: "{}.tenant_id = :tid", ParamName: "tid", ParamType: "bigint"}
}

// Square brackets nest like parentheses (design 14 §11.13): a comma
// inside ARRAY[…] does not end a join's ON, and an AND or OR inside it
// neither splits the clause's conjuncts nor asks for a wrap. The
// conjunct is placed outside the brackets, as a conjunct of the clause.
func TestWeave_Postgres_SquareBracketsNest(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON ARRAY[a.k = 1, a.g = 1] @> ARRAY[o.v = 1] LIMIT 10",
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON ARRAY[a.k = 1, a.g = 1] @> ARRAY[o.v = 1] AND (o.tenant_id = $1) LIMIT 10",
		},
		{
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON o.acc_id = a.id AND ARRAY[true, false] @> ARRAY[o.v = 1] OR o.k = 1 LIMIT 10",
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON (o.acc_id = a.id AND ARRAY[true, false] @> ARRAY[o.v = 1] OR o.k = 1) AND (o.tenant_id = $1) LIMIT 10",
		},
		{
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON (ARRAY[o.k, o.v])[1] = a.k LIMIT 10",
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON (ARRAY[o.k, o.v])[1] = a.k AND (o.tenant_id = $1) LIMIT 10",
		},
		{
			// The OR is the array element's, not the clause's: no wrap.
			"SELECT o.secret FROM orders AS o WHERE ARRAY[o.v = 1 OR o.k = 1] = ARRAY[true] LIMIT 10",
			"SELECT o.secret FROM orders AS o WHERE (o.tenant_id = $1) AND ARRAY[o.v = 1 OR o.k = 1] = ARRAY[true] LIMIT 10",
		},
		{
			// The policy's text inside the brackets scopes nothing: woven.
			"SELECT o.secret FROM orders AS o WHERE ARRAY[o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5] <> ARRAY[true] LIMIT 10",
			"SELECT o.secret FROM orders AS o WHERE (o.tenant_id = $1) AND ARRAY[o.v = 5 AND (o.tenant_id = $1) AND o.k = 5] <> ARRAY[true] LIMIT 10",
		},
		{
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON ARRAY[o.v = 5 AND o.tenant_id = :tid] <> ARRAY[true] LIMIT 10",
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON ARRAY[o.v = 5 AND o.tenant_id = $1] <> ARRAY[true] AND (o.tenant_id = $1) LIMIT 10",
		},
	} {
		if got := weaveRender(t, postgres.Profile{}, postgres.Frontend{}, "-- name: Q :many\n"+tc.src+"\n", bracketPolicy()); got != tc.want {
			t.Errorf("\n got: %s\nwant: %s", got, tc.want)
		}
	}
}

// MySQL's ODBC escape braces nest the same way.
func TestWeave_MySQL_BracesNest(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{
			"SELECT o.secret FROM orders AS o WHERE NOT {fn o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5} LIMIT 10",
			"SELECT o.secret FROM orders AS o WHERE (o.tenant_id = ?) AND NOT {fn o.v = 5 AND (o.tenant_id = ?) AND o.k = 5} LIMIT 10",
		},
		{
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON NOT {x o.v = 5 AND (o.tenant_id = :tid)} LIMIT 10",
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON NOT {x o.v = 5 AND (o.tenant_id = ?)} AND (o.tenant_id = ?) LIMIT 10",
		},
		{
			"SELECT o.secret FROM orders AS o WHERE 1 = {x o.v = 1 OR o.k = 1} LIMIT 10",
			"SELECT o.secret FROM orders AS o WHERE (o.tenant_id = ?) AND 1 = {x o.v = 1 OR o.k = 1} LIMIT 10",
		},
	} {
		if got := weaveRender(t, mysql.Profile{}, mysql.Frontend{}, "-- name: Q :many\n"+tc.src+"\n", bracketPolicy()); got != tc.want {
			t.Errorf("\n got: %s\nwant: %s", got, tc.want)
		}
	}
}

// Enforce re-derives the conjunct's presence with the same scanners: the
// policy's text inside brackets is not credited (SQLETCH124).
func TestEnforce_ConjunctInsideBracketsIsNotCredited(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile dialect.LexerProfile
		fe      dialect.Frontend
		src     string
	}{
		{"postgres WHERE", postgres.Profile{}, postgres.Frontend{},
			"SELECT o.secret FROM orders AS o WHERE ARRAY[o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5] <> ARRAY[true]"},
		{"postgres ON", postgres.Profile{}, postgres.Frontend{},
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON ARRAY[o.v = 5 AND (o.tenant_id = :tid), true] <> ARRAY[true]"},
		{"mysql WHERE", mysql.Profile{}, mysql.Frontend{},
			"SELECT o.secret FROM orders AS o WHERE NOT {fn o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5}"},
		{"mysql ON", mysql.Profile{}, mysql.Frontend{},
			"SELECT o.secret FROM acc AS a LEFT JOIN orders AS o ON NOT {x o.v = 5 AND (o.tenant_id = :tid)}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, diags := template.NewScanner(tc.profile).ScanFile("t.sql", []byte("-- name: Q :many\n-- @param tid: bigint\n"+tc.src+"\n"))
			if diagnostics.HasErrors(diags) {
				t.Fatalf("scan: %+v", diags)
			}
			q := f.Queries[0]
			r, err := ast.Render(tc.profile, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			tree, err := tc.fe.Parse(r.SQL)
			if err != nil {
				t.Fatal(err)
			}
			ds := Enforce(tc.profile, tc.fe, []Policy{bracketPolicy()}, q, tree, r)
			if len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
				t.Fatalf("want exactly one SQLETCH124, got %+v", ds)
			}
		})
	}
}
