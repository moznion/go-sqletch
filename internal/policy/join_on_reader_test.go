package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// The join-ON reader must reach a depth-0 OR that follows text which
// looks like the end of the ON but is not: a reserved word after a
// qualifier dot is a column (also with a space or a comment after the
// dot), and ON / JOIN / WHERE inside parentheses belong to a subquery.
// An ON read as ending early hides the OR, and the conjunct is woven
// beside it without parentheses.
func TestJoinOn_ReachesOrPastLookalikeEnds(t *testing.T) {
	profiles := []struct {
		name string
		prof dialect.LexerProfile
	}{{"postgres", postgres.Profile{}}, {"mysql", mysql.Profile{}}, {"sqlite", sqlite.Profile{}}}
	ons := []string{
		"o.join = 1 OR o.b = 1",
		"o.where = 1 OR o.b = 1",
		"o.on = 1 OR o.b = 1",
		"o.using = 1 OR o.b = 1",
		"o. group = 1 OR o.b = 1",
		"o./* c */group = 1 OR o.b = 1",
		"o. join = 1 OR o.b = 1",
		"o.a IN (SELECT t.i FROM t JOIN u ON t.i = u.i WHERE t.x = 1) OR o.b = 1",
		"(o.a = 1 AND EXISTS (SELECT 1 FROM t LEFT JOIN u USING (i) WHERE u.x = 1 GROUP BY t.i)) OR o.b = 1",
	}
	for _, p := range profiles {
		for _, on := range ons {
			t.Run(p.name+"/"+on, func(t *testing.T) {
				src := "-- name: Q :many\nSELECT a.id FROM acc a LEFT JOIN orders o ON " + on + " WHERE a.id > 0\n"
				f, diags := template.NewScanner(p.prof).ScanFile("t.sql", []byte(src))
				if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
					t.Fatalf("scan: %+v", diags)
				}
				res := joinOn(p.prof, f.Queries[0], strings.Index(src, "orders o ON"), dialect.JoinLeft)
				if !res.found || !res.cs.lexOK || !res.cs.hasOR {
					t.Fatalf("the OR is not seen (found=%v lexOK=%v hasOR=%v)", res.found, res.cs.lexOK, res.cs.hasOR)
				}
				if want := strings.Index(src, " WHERE a.id"); res.cs.end != want {
					t.Errorf("the ON ends at offset %d, want %d (before the statement's WHERE)", res.cs.end, want)
				}
			})
		}
	}
}

// An ON arm that equals the policy conjunct does not scope the join: the
// other arm lets every row through. The weaver must not take it for a
// conjunct that is already there.
func TestWeave_ConjunctAsOrArmOfOnIsWovenAgain(t *testing.T) {
	src := "-- name: Q :many\nSELECT a.id FROM acc a LEFT JOIN orders o ON o.tenant_id = :tenant_id OR o.acc_id = a.id\n"
	res := weaveOne(t, src, tenantPolicy())
	noDiags(t, res)
	got := renderSQL(t, res.Query)
	want := "SELECT a.id FROM acc a LEFT JOIN orders o ON (o.tenant_id = $1 OR o.acc_id = a.id) AND (o.tenant_id = $1)"
	if got != want {
		t.Errorf("woven:\n got: %s\nwant: %s", got, want)
	}
}

// A predicate without `{}` is one WHERE conjunct for all occurrences,
// those on an outer join's null-extended side included. The WHERE must
// be readable for every one of them: a construct inside a CASE arm
// leaves its conjunct boundaries unknown.
func TestWeave_PlaceholderlessPredicateNeedsReadableWhereForOuterJoinSide(t *testing.T) {
	pol := Policy{Name: "live", Tables: []string{"orders"}, Predicate: "current_setting('app.on') = '1'"}
	src := "-- name: Q :many\nSELECT a.id FROM acc a LEFT JOIN orders o ON o.acc_id = a.id WHERE CASE WHEN a.g THEN a.h\n" +
		"@if-present(x)\nAND a.x = :x\n@endif\nELSE a.c END\n"
	res := Weave(postgres.Profile{}, postgres.Frontend{}, []Policy{pol}, scanTailRefused(t, postgres.Profile{}, src))
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
		t.Fatalf("want exactly one SQLETCH125, got %+v", res.Diags)
	}
}

// A predicate without `{}` is woven once per set-operation branch. Two
// occurrences in the first branch must not end the pass before the
// second branch gets its conjunct.
func TestWeave_PlaceholderlessPredicateReachesEveryBranch(t *testing.T) {
	pol := Policy{Name: "live", Tables: []string{"orders"}, Predicate: "current_setting('app.on') = '1'"}
	src := "-- name: Q :many\nSELECT a.id FROM orders a JOIN orders b ON b.id = a.id\nUNION ALL\nSELECT c.id FROM orders c\n"
	res := weaveOne(t, src, pol)
	noDiags(t, res)
	got := renderSQL(t, res.Query)
	want := "SELECT a.id FROM orders a JOIN orders b ON b.id = a.id WHERE (current_setting('app.on') = '1')\n" +
		"UNION ALL\nSELECT c.id FROM orders c WHERE (current_setting('app.on') = '1')"
	if got != want {
		t.Errorf("woven:\n got: %s\nwant: %s", got, want)
	}
}
