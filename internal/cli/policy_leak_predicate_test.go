package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/policy"
)

// Policies whose predicate TEXT needs care when it is spliced. Every
// predicate means "the caller's tenant", so each statement must be woven,
// run, and answer without tenant 2's rows: a loud failure counts too.

// commentPredicates end in a line comment that nothing closes.
var commentPredicates = []string{
	"{}.tenant_id = :tid -- the caller's tenant",
	"{}.tenant_id = :tid --",
	"{}.tenant_id = :tid OR {}.tenant_id = -1 -- the caller's tenant",
	"{}.tenant_id = :tid -- the caller's tenant\n",
}

var commentStatements = []string{
	"SELECT h.secret AS s0 FROM orders AS h",
	"SELECT h.secret AS s0 FROM orders AS h ORDER BY h.id",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 OR h.v = 0 ORDER BY h.id",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 AND h.v = 0 -- x\n",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id OR h.v = 1 WHERE a.id > 0",
	"SELECT h.secret AS s0 FROM orders AS h JOIN orders AS g ON g.id = h.id WHERE h.k = 1",
	"UPDATE orders SET v = 9 WHERE k = 1 OR v = 1",
	// With `)) WHERE ((a.k >= 0` inside the comment, the rest still parses:
	// the tenant condition is then one arm of an OR.
	"SELECT h.secret AS s0\nFROM (acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id) WHERE ((a.k >= 0\n OR a.id > 0) AND a.k >= 0)",
}

// commentSetOps: MySQL refuses a set operation (SQLETCH103).
var commentSetOps = []string{
	"SELECT h.secret AS s0 FROM orders AS h UNION ALL SELECT g.secret FROM orders AS g WHERE g.v = 1 OR g.k = 1",
}

// checkPredicates runs every statement under every predicate.
func checkPredicates(t *testing.T, d leakDialect, eng leakEngine, preds, stmts []string) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: d.name})
	for _, pred := range preds {
		pol := leakPolicies(d, 0)
		pol[0].Predicate = pred
		if diags := policy.Validate(drv.profile, drv.frontend, pol, "sqletch.yaml"); diagnostics.HasErrors(diags) {
			t.Errorf("predicate %q is refused: %+v", pred, diags)
			continue
		}
		for _, s := range stmts {
			lc := statementCase(d, s)
			lc.predicate = pred
			if ok, f := judgeCase(t, d, eng, lc, 0); f != "" || !ok {
				t.Errorf("predicate %q: reached the engine: %v; %s\n%s", pred, ok, f, s)
			}
		}
	}
}

func TestPolicyWeaveNoLeak_PredicateComment_SQLite(t *testing.T) {
	checkPredicates(t, sqliteLeakDialect, newSQLiteLeakEngine(t), commentPredicates, append(commentSetOps, commentStatements...))
}

// literalPredicates measure the text {} (two characters), which is no
// placeholder there: with an alias in its place they select every tenant
// but the caller's.
var literalPredicates = []string{
	"({}.tenant_id = :tid) = (length('{}') = 2)",
	"({}.tenant_id = :tid) = (length('{}') = 2) /* '{}' */",
}

// quotedPlaceholder puts the placeholder in a quoted identifier, where it
// is one.
const quotedPlaceholder = `"{}".tenant_id = :tid`

func TestPolicyWeaveNoLeak_PredicateLiteral_SQLite(t *testing.T) {
	preds := append([]string{quotedPlaceholder}, literalPredicates...)
	checkPredicates(t, sqliteLeakDialect, newSQLiteLeakEngine(t), preds, commentStatements)
}
