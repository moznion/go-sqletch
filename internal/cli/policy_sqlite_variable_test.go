package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/template"
)

// SQLite counts its own variables among the bind indexes, so one that
// reaches it shifts the values behind it: the tenant column is compared
// with a value the caller chose. Each statement must be refused.
func TestPolicyWeaveNoLeak_EngineVariables_SQLite(t *testing.T) {
	d := sqliteLeakDialect
	eng := newSQLiteLeakEngine(t)
	tail := " AS n, h.secret AS s0 FROM orders AS h WHERE (h.v <> :f OR :f IS NULL)"
	for _, s := range []string{
		"SELECT h.k =@z" + tail,
		"SELECT h.k <>@z::y" + tail,
		"SELECT 1 -@1" + tail,
		"SELECT h.k ||@z(a)" + tail,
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
