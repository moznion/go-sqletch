package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Design 14 §D6, DML read refinement: a designated table that an
// UPDATE/DELETE only READS decides which rows are written, so a policy
// covering `select` governs that read whatever the statement's own kind.
// Keying on the statement's kind alone let an `applies_to: [select]`
// policy pass such a read unscoped without a diagnostic.

var (
	selectOnly = []dialect.StmtKind{dialect.StmtSelect}
	updateOnly = []dialect.StmtKind{dialect.StmtUpdate}
	deleteOnly = []dialect.StmtKind{dialect.StmtDelete}
)

var allKits = map[string]dialectKit{"postgres": pgKit, "mysql": mysqlKit, "sqlite": sqliteKit}

const (
	updHidden = "UPDATE invoices SET flag = 1 WHERE cid IN (SELECT cid FROM orders)"
	delHidden = "DELETE FROM invoices WHERE cid IN (SELECT cid FROM orders)"
)

func TestDMLRead_HiddenReadRefused(t *testing.T) {
	for name, k := range allKits {
		for _, tc := range []struct {
			name, body string
			kinds      []dialect.StmtKind
		}{
			{"update/select", updHidden, selectOnly},
			{"delete/select", delHidden, selectOnly},
			// The target itself is outside a select-only policy; the second
			// read of the same table is not.
			{"self read/select", "DELETE FROM orders WHERE id IN (SELECT id FROM orders WHERE v = 1)", selectOnly},
			{"SET value/select", "UPDATE invoices SET flag = (SELECT max(v) FROM orders)", selectOnly},
			// Must stay refused: coverage of the statement's own kind is
			// enough, too.
			{"update/update", updHidden, updateOnly},
			{"delete/delete", delHidden, deleteOnly},
			{"update/default", updHidden, nil},
			{"delete/default", delHidden, nil},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				q := k.scan(t, tc.body)
				res := Weave(k.profile, k.fe, []Policy{kindsTenant(tc.kinds...)}, q)
				if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
					t.Fatalf("want exactly one SQLETCH125, got %+v", res.Diags)
				}
				if res.Diags[0].Span != q.HeaderSpan {
					t.Errorf("span = %+v, want the query header %+v", res.Diags[0].Span, q.HeaderSpan)
				}
				if len(res.Woven) != 0 || res.Query != q {
					t.Errorf("a refused query must not be woven")
				}
			})
		}
	}
}

// PostgreSQL CTE bodies under an UPDATE/DELETE, data-modifying ones
// included, are refused under select coverage like under an outer SELECT.
func TestDMLRead_CTEBodyRefused(t *testing.T) {
	for _, body := range []string{
		"WITH c AS (SELECT cid FROM orders) UPDATE invoices i SET flag = 1 FROM c WHERE i.cid = c.cid",
		"WITH d AS (DELETE FROM orders WHERE id = 1 RETURNING cid) UPDATE invoices i SET flag = 1 FROM d WHERE i.cid = d.cid",
	} {
		res := Weave(pgKit.profile, pgKit.fe, []Policy{kindsTenant(selectOnly...)}, pgKit.scan(t, body))
		if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
			t.Errorf("want exactly one SQLETCH125, got %+v: %s", res.Diags, body)
		}
	}
}

// A kind that is neither the statement's own nor select governs nothing.
func TestDMLRead_UncoveredKindUntouched(t *testing.T) {
	for name, k := range allKits {
		for _, tc := range []struct {
			name, body string
			kinds      []dialect.StmtKind
		}{
			{"update/delete only", updHidden, deleteOnly},
			{"delete/update only", delHidden, updateOnly},
			{"update target/select only", "UPDATE orders SET v = 1 WHERE id = 1", selectOnly},
			{"delete target/select only", "DELETE FROM orders WHERE id = 1", selectOnly},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				q := k.scan(t, tc.body)
				pol := kindsTenant(tc.kinds...)
				res := Weave(k.profile, k.fe, []Policy{pol}, q)
				noDiags(t, res)
				if len(res.Woven) != 0 || res.Query != q {
					t.Errorf("query altered: %+v", res.Woven)
				}
				if ds := k.enforce(t, q, pol); len(ds) != 0 {
					t.Errorf("enforcement flagged: %+v", ds)
				}
			})
		}
	}
}

// A top-level FROM/USING/join read is woven under a select-only policy,
// and the statement's target is not. Enforce re-derives the same split.
func TestDMLRead_TopLevelReadWoven(t *testing.T) {
	const (
		o = "(o.tenant_id = 1)"
		w = "(w.tenant_id = 1)"
	)
	for _, tc := range []struct {
		name string
		kit  dialectKit
		body string
		want []string // exactly these conjuncts
		n    int      // occurrences of "tenant_id"
	}{
		{"pg update from", pgKit, "UPDATE invoices i SET flag = 1 FROM orders o WHERE i.cid = o.cid", []string{o}, 1},
		{"pg delete using", pgKit, "DELETE FROM invoices i USING orders o WHERE i.cid = o.cid", []string{o}, 1},
		{"pg nullable side", pgKit, "UPDATE invoices i SET flag = 1 FROM acc a LEFT JOIN orders o ON a.id = o.aid WHERE i.cid = a.id", []string{"ON a.id = o.aid AND " + o}, 1},
		{"pg self join", pgKit, "UPDATE orders w SET v = o.v FROM orders o WHERE w.id = o.pid", []string{o}, 1},
		{"sqlite update from", sqliteKit, "UPDATE invoices AS i SET flag = 1 FROM orders AS o WHERE i.cid = o.cid", []string{o}, 1},
		{"sqlite self join", sqliteKit, "UPDATE orders AS w SET v = o.v FROM orders AS o WHERE w.id = o.pid", []string{o}, 1},
		{"mysql update join", mysqlKit, "UPDATE invoices i JOIN orders o ON i.cid = o.cid SET i.flag = 1", []string{o}, 1},
		{"mysql update comma", mysqlKit, "UPDATE invoices i, orders o SET i.flag = 1 WHERE i.cid = o.cid", []string{o}, 1},
		{"mysql update, target second", mysqlKit, "UPDATE orders o JOIN orders w ON w.pid = o.id SET w.v = o.v", []string{o}, 1},
		{"mysql delete join", mysqlKit, "DELETE i FROM invoices i JOIN orders o ON i.cid = o.cid", []string{o}, 1},
		{"mysql delete using", mysqlKit, "DELETE FROM i USING invoices i JOIN orders o ON i.cid = o.cid", []string{o}, 1},
		{"mysql update nullable side", mysqlKit, "UPDATE invoices i LEFT JOIN orders o ON i.cid = o.cid SET i.flag = 1", []string{"ON i.cid = o.cid AND " + o}, 1},
		// With more than one target, or one that cannot be told offline,
		// a target's rows may decide what happens to another table's, so
		// each counts as read.
		{"mysql update two targets", mysqlKit, "UPDATE invoices i JOIN orders o ON i.cid = o.cid SET i.flag = o.v, o.v = 0", []string{o}, 1},
		{"mysql delete two targets", mysqlKit, "DELETE i, o FROM invoices i JOIN orders o ON i.cid = o.cid", []string{o}, 1},
		{"mysql second target guarded", mysqlKit, "UPDATE invoices i JOIN orders o ON i.cid = o.cid SET o.v = 1\n@if-present(f)\n, i.flag = :f\n@endif\nWHERE i.id = 1", []string{o}, 1},
		{"mysql unqualified SET", mysqlKit, "UPDATE orders w JOIN orders o ON w.pid = o.id SET v = 1", []string{o, w}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pol := kindsTenant(selectOnly...)
			q := tc.kit.scan(t, tc.body)
			if ds := tc.kit.enforce(t, q, pol); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
				t.Errorf("unwoven: want one SQLETCH124, got %+v", ds)
			}
			res := Weave(tc.kit.profile, tc.kit.fe, []Policy{pol}, q)
			noDiags(t, res)
			got, _ := tc.kit.render(t, res.Query)
			for _, c := range tc.want {
				if !strings.Contains(got, c) {
					t.Errorf("missing %q:\n%s", c, got)
				}
			}
			if n := strings.Count(got, "tenant_id"); n != tc.n {
				t.Errorf("%d scoping conjuncts, want %d:\n%s", n, tc.n, got)
			}
			if ds := tc.kit.enforce(t, res.Query, pol); len(ds) != 0 {
				t.Errorf("enforcement rejects the woven output: %+v", ds)
			}
		})
	}
}

// A single-target MySQL join statement leaves its target alone.
func TestDMLRead_MySQLJoinTargetUntouched(t *testing.T) {
	for _, body := range []string{
		"UPDATE orders o JOIN invoices i ON i.cid = o.cid SET o.v = i.flag",
		"DELETE o FROM orders o JOIN invoices i ON i.cid = o.cid",
	} {
		q := mysqlKit.scan(t, body)
		pol := kindsTenant(selectOnly...)
		res := Weave(mysqlKit.profile, mysqlKit.fe, []Policy{pol}, q)
		noDiags(t, res)
		if res.Query != q || len(res.Woven) != 0 {
			t.Errorf("woven although orders is only the target: %s", body)
		}
		if ds := mysqlKit.enforce(t, q, pol); len(ds) != 0 {
			t.Errorf("enforcement flagged %s: %+v", body, ds)
		}
	}
}

// Must-stay: a policy covering the statement's own kind scopes every
// top-level occurrence, target and read alike.
func TestDMLRead_OwnKindStillScopesEveryOccurrence(t *testing.T) {
	for _, kinds := range [][]dialect.StmtKind{nil, updateOnly} {
		res := Weave(pgKit.profile, pgKit.fe, []Policy{kindsTenant(kinds...)},
			pgKit.scan(t, "UPDATE orders w SET v = o.v FROM orders o WHERE w.id = o.pid"))
		noDiags(t, res)
		if got, _ := pgKit.render(t, res.Query); strings.Count(got, "tenant_id") != 2 {
			t.Errorf("kinds %v: want both occurrences scoped:\n%s", kinds, got)
		}
	}
}

// A read that lives only in a rendering the weaver does not see is
// refused under select coverage as well.
func TestDMLRead_NonMaximalReadRefused(t *testing.T) {
	const body = "DELETE FROM invoices\n@choose(s)\n@case(a)\nORDER BY id\n@case(b)\nORDER BY (SELECT max(v) FROM orders)\n@end\nLIMIT 1"
	for _, tc := range []struct {
		kinds []dialect.StmtKind
		want  bool
	}{{selectOnly, true}, {deleteOnly, true}, {updateOnly, false}} {
		q := mysqlKit.scan(t, body)
		pol := kindsTenant(tc.kinds...)
		res := Weave(mysqlKit.profile, mysqlKit.fe, []Policy{pol}, q)
		if got := len(res.Diags) == 1 && res.Diags[0].Code == diagnostics.CodePolicyUnweavable; got != tc.want {
			t.Errorf("kinds %v: refused = %v, want %v: %+v", tc.kinds, got, tc.want, res.Diags)
		}
		ds := mysqlKit.enforce(t, q, pol)
		if got := len(ds) == 1 && ds[0].Code == diagnostics.CodePolicyUnscoped; got != tc.want {
			t.Errorf("kinds %v: flagged = %v, want %v: %+v", tc.kinds, got, tc.want, ds)
		}
	}
}

// The policy applies to such a statement, so its opt-out is honored and
// not reported as stale (SQLETCH126), and require_annotation asks for one.
func TestDMLRead_OptOutAndAnnotation(t *testing.T) {
	pol := tenantPolicy()
	pol.Kinds = selectOnly
	src := "-- name: Q :exec\n-- @policy-optout: tenant_scope (admin job)\n" + updHidden + "\n"
	noDiags(t, weaveOne(t, src, pol))
	if ds := enforceOn(t, scanOne(t, src), pol); len(ds) != 0 {
		t.Errorf("opt-out flagged: %+v", ds)
	}
	pol.RequireAnnotation = true
	res := weaveOne(t, "-- name: Q :exec\nUPDATE invoices i SET flag = 1 FROM orders o WHERE i.cid = o.cid\n", pol)
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnannotated {
		t.Errorf("want one SQLETCH127, got %+v", res.Diags)
	}
}
