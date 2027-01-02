package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/template"
)

// A construct word that does not end the body it stands in reaches
// SQLite as a bind variable and shifts the bind indexes behind it: the
// tenant column is compared with a value the caller chose. Each
// statement must be refused.
func TestPolicyWeaveNoLeak_ConstructWordInBody_SQLite(t *testing.T) {
	d := sqliteLeakDialect
	eng := newSQLiteLeakEngine(t)
	for _, s := range []string{
		"SELECT\n@choose(m)\n@case(a) h.k IS @key\n@case(b) 0\n@end AS n, h.secret AS s0 FROM orders AS h WHERE (h.v <> :f OR :f IS NULL)",
		"SELECT\n@choose(m)\n@case(a) h.k IS @predicate\n@case(b) 0\n@end AS n, h.secret AS s0 FROM orders AS h WHERE (h.v <> :f OR :f IS NULL)",
	} {
		lc := statementCase(d, s)
		for v := range 2 {
			if _, f := judgeCase(t, d, eng, lc, v); f != "" {
				t.Errorf("%s", f)
			}
		}
		_, diags := template.NewScanner(driverFor(config.Config{Dialect: d.name}).profile).ScanFile("q.sql", []byte(lc.src))
		if !diagnostics.HasErrors(diags) {
			t.Errorf("accepted:\n%s", s)
		}
	}
}
